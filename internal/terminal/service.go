package terminal

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminaltitle"
)

type OpenRequest struct {
	OwnerID, SessionID, OperationID string
	ID, Purpose, TargetGeneration   string
	Title, WorkingDir               string
	Argv, Environment               []string
	Columns, Rows                   uint
	LaunchKind                      string
	RecapEnabled                    *bool
	frozenRecapEnabled              *bool
}

// RuntimeTarget is the narrow terminal-engine view of a process host.  Login
// targets are resolved by the integrations lifecycle owner; workspace targets
// continue to be resolved by session.Service.
type RuntimeTarget struct {
	Sandbox                                      appRuntime.Sandbox
	Protocol                                     string
	Reachable                                    bool
	ProcessProfile                               *appRuntime.ProcessProfile
	AgentVersion, AgentAdapter, MetadataProvider string
}

type LoginTargetResolver interface {
	ResolveLoginTerminalTarget(context.Context, string, string) (RuntimeTarget, error)
}

var ErrUnsupportedRuntime = errors.New("sandbox runtime contract does not support terminal creation")

type Service struct {
	closePolicy     ClosePreferences
	streamMu        sync.Mutex
	streamWG        sync.WaitGroup
	streams         map[string]*sandboxMonitor
	streamStopping  bool
	mutationCtx     context.Context
	repository      Repository
	sessions        *session.Service
	runtime         appRuntime.AgentRuntime
	logger          *slog.Logger
	audit           *observability.Recorder
	now             func() time.Time
	mu              sync.Mutex
	monitors        map[string]context.CancelFunc
	closeLocks      map[string]*sync.Mutex
	openGateMu      sync.Mutex
	openGates       map[string]*openOperationGate
	localOpenStarts sync.Map // workspace terminal IDs inserted by this Manager
	stopping        bool
	terminalLimit   int
	agentReadiness  appRuntime.AgentLaunchReadiness
	loginTargets    LoginTargetResolver
	changeMu        sync.RWMutex
	onChange        func(string)
	onAgentFailure  func(owner, sessionID, kind string)
	onSessionChange func(string, string)
	observationMu   sync.Mutex
	observations    map[string]agentObservation
	// observingSince starts the recovery budget of statuses this Manager has
	// not confirmed yet, such as those saved before a restart.
	observingSince time.Time
	// closeConversations stops a sandbox's open conversation before its
	// close goes on; nil: a sandbox close stays stopping.
	closeConversations CloseConversations
}

func (s *Service) SetLoginTargetResolver(resolver LoginTargetResolver) {
	s.loginTargets = resolver
}

func (s *Service) SetAgentLaunchReadiness(readiness appRuntime.AgentLaunchReadiness) {
	s.agentReadiness = readiness
}

// openOperationGate keeps every attempt for one logical Open operation behind
// the same process-local owner until the durable terminal uniqueness boundary
// has been reached. Manager fencing remains the cross-process boundary: a
// superseded service cannot insert after its mutation context is canceled.
type openOperationGate struct {
	token chan struct{}
	refs  int
}

// SetAuditRecorder installs the process-wide metadata-only audit sink before
// the service starts accepting work.
func (s *Service) SetAuditRecorder(recorder *observability.Recorder) { s.audit = recorder }

// SetAgentFailureNotifier is configured before accepting or recovering work.
func (s *Service) SetAgentFailureNotifier(notify func(owner, sessionID, kind string)) {
	s.onAgentFailure = notify
}

// SetChangeNotifier installs an advisory read-model invalidator.
// Terminal persistence remains authoritative; workspace coalesces notifications.
func (s *Service) SetChangeNotifier(notify func(string)) {
	s.changeMu.Lock()
	s.onChange = notify
	s.changeMu.Unlock()
}

func (s *Service) notifyChange(ownerID string) {
	s.changeMu.RLock()
	notify := s.onChange
	s.changeMu.RUnlock()
	if notify != nil && ownerID != "" {
		notify(ownerID)
	}
}

type Option func(*Service)

func NewService(mutationCtx context.Context, repository Repository, sessions *session.Service, runtime appRuntime.AgentRuntime, logger *slog.Logger, options ...Option) (*Service, error) {
	if mutationCtx == nil || repository == nil || sessions == nil || runtime == nil || logger == nil {
		return nil, errors.New("terminal dependencies are required")
	}
	service := &Service{mutationCtx: mutationCtx, repository: repository, sessions: sessions, runtime: runtime, logger: logger, audit: observability.NewRecorder(logger, ""), now: time.Now, monitors: map[string]context.CancelFunc{}, closeLocks: map[string]*sync.Mutex{}, openGates: map[string]*openOperationGate{}, terminalLimit: 8}
	for _, option := range options {
		option(service)
	}
	return service, nil
}

func (s *Service) acquireOpenOperation(ctx context.Context, ownerID, sessionID, operationID string) (func(), error) {
	return s.acquireOperationGate(ctx, "open\x00"+ownerID+"\x00"+sessionID+"\x00"+operationID)
}

func (s *Service) acquireWorkspaceOperation(ctx context.Context, ownerID, sessionID string) (func(), error) {
	return s.acquireOperationGate(ctx, "workspace\x00"+ownerID+"\x00"+sessionID)
}

func (s *Service) acquireOperationGate(ctx context.Context, key string) (func(), error) {
	s.openGateMu.Lock()
	gate := s.openGates[key]
	if gate == nil {
		gate = &openOperationGate{token: make(chan struct{}, 1)}
		gate.token <- struct{}{}
		s.openGates[key] = gate
	}
	gate.refs++
	s.openGateMu.Unlock()

	select {
	case <-ctx.Done():
		s.releaseOpenOperationRef(key, gate)
		return nil, ctx.Err()
	case <-gate.token:
		return func() {
			gate.token <- struct{}{}
			s.releaseOpenOperationRef(key, gate)
		}, nil
	}
}

func (s *Service) releaseOpenOperationRef(key string, gate *openOperationGate) {
	s.openGateMu.Lock()
	defer s.openGateMu.Unlock()
	gate.refs--
	if gate.refs == 0 && s.openGates[key] == gate {
		delete(s.openGates, key)
	}
}

func (s *Service) SetTerminalLimit(limit int) {
	if limit > 0 {
		s.terminalLimit = limit
	}
}

func (s *Service) guardMutation(ctx context.Context) (context.Context, func()) {
	guarded, cancel := context.WithCancel(ctx)
	if s.mutationCtx.Err() != nil {
		cancel()
	}
	stop := context.AfterFunc(s.mutationCtx, cancel)
	return guarded, func() { stop(); cancel() }
}

func (s *Service) checkMutation() error {
	if err := s.mutationCtx.Err(); err != nil {
		return fmt.Errorf("terminal mutation is fenced: %w", err)
	}
	return nil
}

func (s *Service) insert(ctx context.Context, record Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if record.State != StateStarting || record.EffectivePurpose() != PurposeWorkspace {
		return s.repository.InsertTerminal(ctx, record)
	}
	// Register before the row can be seen by reconciliation. On an ambiguous
	// insert error, the row may already be durable and still belongs to us.
	s.localOpenStarts.Store(record.ID, struct{}{})
	inserted, err := s.repository.InsertTerminal(ctx, record)
	if !inserted && err == nil {
		s.localOpenStarts.Delete(record.ID)
	}
	return inserted, err
}

func (s *Service) update(ctx context.Context, id string, state State, fields map[string]any) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	return s.repository.UpdateTerminal(ctx, id, state, fields)
}

func (s *Service) updateAgent(ctx context.Context, id string, state State, generation int64, runtimeIncarnation string, metadata AgentMetadata) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	return s.repository.UpdateTerminalAgent(ctx, id, state, generation, runtimeIncarnation, metadata)
}

func (s *Service) transition(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	updated, err := s.repository.TransitionTerminal(ctx, id, from, to, fields)
	if updated && from == StateStarting && to != StateStarting {
		s.localOpenStarts.Delete(id)
	}
	return updated, err
}

func (s *Service) List(ctx context.Context, ownerID, sessionID string) ([]Record, error) {
	if _, err := s.sessions.Get(ctx, ownerID, sessionID); err != nil {
		return nil, ErrNotFound
	}
	records, err := s.repository.ListTerminals(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	result := records[:0]
	for _, record := range records {
		if record.OwnerID == ownerID && !record.RejectedBeforeAcceptance() {
			result = append(result, record)
		}
	}
	return result, nil
}

func (s *Service) ListPage(ctx context.Context, ownerID, sessionID, cursor string, limit int, includeClosed bool) ([]Record, string, error) {
	if _, err := s.sessions.Get(ctx, ownerID, sessionID); err != nil {
		return nil, "", ErrNotFound
	}
	if paged, ok := s.repository.(PageRepository); ok {
		return paged.ListTerminalsPage(ctx, ownerID, sessionID, cursor, limit, includeClosed)
	}
	records, err := s.List(ctx, ownerID, sessionID)
	if err != nil {
		return nil, "", err
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].ID < records[j].ID
		}
		return records[i].CreatedAt.Before(records[j].CreatedAt)
	})
	visible := records[:0]
	for _, record := range records {
		if includeClosed || record.ClosedAt == nil {
			visible = append(visible, record)
		}
	}
	active := make([]Record, 0, len(visible))
	ended := make([]Record, 0, len(visible))
	for _, record := range visible {
		if record.State == StateEnded && (record.CloseOperationID == "" || record.ClosedAt != nil) {
			ended = append(ended, record)
		} else {
			active = append(active, record)
		}
	}
	start := 0
	if cursor != "" {
		start = -1
		for index := range ended {
			if ended[index].ID == cursor {
				start = index + 1
				break
			}
		}
		if start < 0 {
			return nil, "", ErrConflict
		}
	}
	ended = ended[start:]
	next := ""
	if len(ended) > limit {
		next = ended[limit-1].ID
		ended = ended[:limit]
	}
	if cursor == "" {
		return append(active, ended...), next, nil
	}
	return ended, next, nil
}

func (s *Service) Limit(ctx context.Context, ownerID, sessionID string) (int, error) {
	sandbox, err := s.sessions.Get(ctx, ownerID, sessionID)
	if err != nil {
		return 0, ErrNotFound
	}
	for _, entry := range sandbox.Lifecycle.Provision.Spec.AgentEnvironment {
		name, raw, ok := strings.Cut(entry, "=")
		if name != "PANDBOX_RUNTIME_MAX_TERMINALS" || !ok {
			continue
		}
		limit, parseErr := strconv.Atoi(raw)
		if parseErr == nil && limit > 0 && limit <= 1024 {
			return limit, nil
		}
		return 0, fmt.Errorf("saved terminal limit is invalid: %q", raw)
	}
	return s.terminalLimit, nil
}

func (s *Service) Rename(ctx context.Context, ownerID, id, title string) (Record, error) {
	var valid bool
	title, valid = terminaltitle.Normalize(title)
	if !valid {
		return Record{}, ErrConflict
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return Record{}, err
	}
	if record.EffectivePurpose() != PurposeWorkspace {
		return Record{}, ErrNotFound
	}
	now := s.now().UTC()
	result, updated, err := s.repository.RenameTerminal(ctx, record, title, now)
	if err != nil || !updated {
		return Record{}, errors.Join(ErrConflict, err)
	}
	return result, nil
}

func (s *Service) Get(ctx context.Context, ownerID, id string) (Record, error) {
	record, err := s.repository.TerminalByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("load terminal: %w", err)
	}
	if record.OwnerID != ownerID {
		return Record{}, ErrNotFound
	}
	return record, nil
}

// AuthorizeTarget verifies that the terminal still belongs to a live target.
// HTTP attachment/read paths use this for non-workspace terminals so a stale
// durable record cannot outlive the lifecycle generation that authorized it.
func (s *Service) AuthorizeTarget(ctx context.Context, ownerID, id string) (Record, error) {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return Record{}, err
	}
	if _, err := s.resolveTarget(ctx, record); err != nil {
		return Record{}, ErrNotFound
	}
	return record, nil
}

func (s *Service) resolveTarget(ctx context.Context, record Record) (RuntimeTarget, error) {
	if record.EffectivePurpose() == PurposeCodexLogin {
		if s.loginTargets == nil || record.TargetGeneration == "" {
			return RuntimeTarget{}, ErrNotFound
		}
		target, err := s.loginTargets.ResolveLoginTerminalTarget(ctx, record.OwnerID, record.TargetGeneration)
		if err != nil || target.Sandbox.SessionID != record.SessionID || target.Sandbox.RuntimeIncarnation != record.RuntimeIncarnation {
			return RuntimeTarget{}, ErrNotFound
		}
		return target, nil
	}
	sandbox, err := s.sessions.Get(ctx, record.OwnerID, record.SessionID)
	if err != nil {
		return RuntimeTarget{}, ErrNotFound
	}
	if sandbox.Status == session.StateIncompatible {
		return RuntimeTarget{}, ErrUnsupportedRuntime
	}
	return workspaceRuntimeTarget(sandbox), nil
}

func workspaceRuntimeTarget(sandbox session.Record) RuntimeTarget {
	target := RuntimeTarget{Sandbox: sandbox.RuntimeIdentity(), Protocol: sandbox.RuntimeProtocol, Reachable: sandbox.RuntimeReachable, ProcessProfile: sandbox.RuntimeProfile}
	for _, tool := range sandbox.Tools {
		if tool.Name == agents.Codex {
			target.AgentVersion, target.AgentAdapter, target.MetadataProvider = tool.Version, tool.AdapterContract, tool.MetadataProvider
			break
		}
	}
	return target
}

func (s *Service) Open(ctx context.Context, request OpenRequest) (Record, error) {
	release, err := s.acquireWorkspaceOperation(ctx, request.OwnerID, request.SessionID)
	if err != nil {
		return Record{}, err
	}
	defer release()
	if repo, ok := s.repository.(PendingCloseRepository); ok {
		pending, err := repo.PendingTabCloses(ctx, CloseFilter{OwnerID: request.OwnerID, SessionID: request.SessionID})
		if err != nil {
			return Record{}, err
		}
		for _, op := range pending {
			if op.SessionID == request.SessionID && op.OwnerID == request.OwnerID && (op.State == CloseDeleting || op.Last) {
				return Record{}, ErrConflict
			}
		}
	}
	return s.open(ctx, request, true, nil)
}

// EnsureCommand opens exactly one finite command in a non-workspace runtime.
// The caller supplies a stable resource and operation identity before any
// external effect, so recovery can idempotently ensure the same PTY.
func (s *Service) EnsureCommand(ctx context.Context, request OpenRequest, target RuntimeTarget) (Record, error) {
	if request.Purpose != PurposeCodexLogin || request.TargetGeneration == "" || request.ID == "" {
		return Record{}, ErrConflict
	}
	return s.openTarget(ctx, request, target)
}

// CommandFingerprint returns the exact process request identity used by
// EnsureCommand. Lifecycle owners persist it before allowing terminal.open so
// a restart can only re-ensure the same command specification.
func CommandFingerprint(request OpenRequest) (string, error) {
	environment, err := normalizeTerminalEnvironment(request.Environment)
	if err != nil {
		return "", err
	}
	request.Environment = environment
	request.Title = strings.TrimSpace(request.Title)
	if request.Title == "" {
		request.Title = "Connect Codex"
	}
	if request.Columns == 0 {
		request.Columns = 120
	}
	if request.Rows == 0 {
		request.Rows = 32
	}
	request.LaunchKind = "terminal"
	return openFingerprint(request)
}

func (s *Service) openTarget(ctx context.Context, request OpenRequest, target RuntimeTarget) (Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if request.OwnerID == "" || request.SessionID == "" || request.OperationID == "" || len(request.OperationID) > 256 ||
		request.ID == "" || len(request.ID) > 64 || request.WorkingDir != "/home/sandbox" || len(request.Argv) == 0 || len(request.Argv) > 128 ||
		target.Sandbox.ContainerID == "" || target.Sandbox.SessionID != request.SessionID || target.Sandbox.Role != appRuntime.RoleLogin ||
		target.Sandbox.RuntimeIncarnation == "" || target.Protocol != appRuntime.AgentProtocolV1 || !target.Reachable {
		return Record{}, ErrConflict
	}
	for _, arg := range request.Argv {
		if len(arg) > 16<<10 || strings.ContainsRune(arg, 0) {
			return Record{}, ErrConflict
		}
	}
	environment, err := normalizeTerminalEnvironment(request.Environment)
	if err != nil {
		return Record{}, ErrConflict
	}
	request.Environment = environment
	request.Title = strings.TrimSpace(request.Title)
	if request.Title == "" {
		request.Title = "Connect Codex"
	}
	if _, valid := terminaltitle.Normalize(request.Title); !valid {
		return Record{}, ErrConflict
	}
	if request.Columns == 0 {
		request.Columns = 120
	}
	if request.Rows == 0 {
		request.Rows = 32
	}
	if request.Columns < 2 || request.Columns > 500 || request.Rows < 2 || request.Rows > 200 {
		return Record{}, ErrConflict
	}
	request.LaunchKind = "terminal"
	fingerprint, err := CommandFingerprint(request)
	if err != nil {
		return Record{}, ErrConflict
	}
	if existing, loadErr := s.repository.TerminalByOperation(ctx, request.SessionID, request.OperationID); loadErr == nil {
		if existing.ID != request.ID || existing.EffectivePurpose() != PurposeCodexLogin || existing.TargetGeneration != request.TargetGeneration || existing.RequestFingerprint != fingerprint {
			return Record{}, ErrConflict
		}
		if existing.State != StateEnded {
			s.startMonitorTarget(target, existing, true)
		}
		return existing, nil
	} else if !errors.Is(loadErr, ErrNotFound) {
		return Record{}, loadErr
	}
	identity, err := appRuntime.ProcessIdentity(ctx, s.runtime, target.Sandbox)
	if err != nil {
		return Record{}, err
	}
	if target.ProcessProfile == nil || !identity.MatchesProcessProfile(target.ProcessProfile) {
		return Record{}, ErrUnsupportedRuntime
	}
	now := s.now().UTC()
	record := Record{ID: request.ID, OwnerID: request.OwnerID, SessionID: request.SessionID, Purpose: PurposeCodexLogin, TargetGeneration: request.TargetGeneration, Generation: 1, OperationID: request.OperationID, RequestFingerprint: fingerprint, Title: request.Title, LaunchKind: "terminal", Argv: append([]string(nil), request.Argv...), WorkingDir: request.WorkingDir, Environment: append([]string(nil), request.Environment...), Columns: request.Columns, Rows: request.Rows, RuntimeIncarnation: target.Sandbox.RuntimeIncarnation, ProcessProfileID: identity.ProcessProfile.ID, ProcessProfileDigest: identity.ProcessProfile.Digest, State: StateStarting, DisplayState: DisplayRestoring, CreatedAt: now}
	inserted, err := s.insert(ctx, record)
	if err != nil {
		return Record{}, err
	}
	if !inserted {
		existing, loadErr := s.repository.TerminalByID(ctx, request.ID)
		if loadErr == nil && existing.RequestFingerprint == fingerprint && existing.TargetGeneration == request.TargetGeneration {
			if existing.State != StateEnded {
				s.startMonitorTarget(target, existing, true)
			}
			return existing, nil
		}
		return Record{}, ErrConflict
	}
	projected, err := s.resumeOpenTarget(ctx, target, record)
	if err != nil {
		var agentErr *appRuntime.AgentError
		if errors.As(err, &agentErr) && terminalPreAcceptanceRejection(agentErr) {
			now := s.now().UTC()
			updated, updateErr := s.transition(ctx, record.ID, StateStarting, StateEnded, map[string]any{"end_reason": EndStartFailed, "ended_at": now})
			if updateErr != nil || !updated {
				if updateErr != nil {
					return Record{}, fmt.Errorf("persist command-terminal rejection: %w", updateErr)
				}
				return Record{}, errors.New("persist command-terminal rejection: terminal projection changed concurrently")
			}
			failed, loadErr := s.repository.TerminalByID(ctx, record.ID)
			return failed, errors.Join(err, loadErr)
		}
		s.logger.Warn("command-terminal open acknowledgement was lost; lifecycle owner will retry the exact operation", "terminal_id", record.ID, "error", err)
		s.startMonitorTarget(target, record, true)
		return record, nil
	}
	s.startMonitorTarget(target, projected, true)
	return projected, nil
}

func (s *Service) open(ctx context.Context, request OpenRequest, requireRecovered bool, recoveredSandbox *session.Record) (Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if request.OwnerID == "" || request.SessionID == "" || request.OperationID == "" || len(request.OperationID) > 256 {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	request.Title = strings.TrimSpace(request.Title)
	if request.Title == "" {
		request.Title = "Terminal"
	}
	if _, valid := terminaltitle.Normalize(request.Title); !valid {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	if len(request.Argv) == 0 {
		request.Argv = []string{"/bin/bash", "--noprofile", "--norc", "-i"}
	}
	if request.WorkingDir == "" {
		request.WorkingDir = "/workspace/repo"
	}
	if len(request.Argv) > 128 || !workspacePath(request.WorkingDir) {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	for _, arg := range request.Argv {
		if len(arg) > 16<<10 || strings.ContainsRune(arg, 0) {
			return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
		}
	}
	normalizedEnvironment, err := normalizeTerminalEnvironment(request.Environment)
	if err != nil {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	request.Environment = normalizedEnvironment
	if request.Columns == 0 {
		request.Columns = 120
	}
	if request.Rows == 0 {
		request.Rows = 32
	}
	if request.Columns < 2 || request.Columns > 500 || request.Rows < 2 || request.Rows > 200 {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	if request.LaunchKind == "" {
		request.LaunchKind = "terminal"
	}
	if request.LaunchKind != "terminal" && !agents.IsAgent(request.LaunchKind) {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	fingerprint, err := openFingerprint(request)
	if err != nil {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	releaseOperation, err := s.acquireOpenOperation(ctx, request.OwnerID, request.SessionID, request.OperationID)
	if err != nil {
		return Record{}, err
	}
	defer releaseOperation()
	var sandbox session.Record
	if recoveredSandbox != nil {
		sandbox = *recoveredSandbox
		if sandbox.ID != request.SessionID || sandbox.OwnerID != request.OwnerID {
			return Record{}, ErrNotFound
		}
	} else {
		sandbox, err = s.sessions.Get(ctx, request.OwnerID, request.SessionID)
		if err != nil {
			if errors.Is(err, session.ErrNotFound) {
				return Record{}, ErrNotFound
			}
			return Record{}, fmt.Errorf("load terminal sandbox: %w", err)
		}
	}
	if sandbox.IsHeadless() {
		return Record{}, ErrHeadlessSandbox
	}
	existing, existingErr := s.repository.TerminalByOperation(ctx, request.SessionID, request.OperationID)
	if existingErr == nil {
		return resolvePersistedOpen(existing, fingerprint)
	}
	if !errors.Is(existingErr, ErrNotFound) {
		return Record{}, existingErr
	}
	isAgent := agents.IsAgent(request.LaunchKind)
	if request.RecapEnabled != nil && !isAgent {
		return Record{}, rejectOpenBeforeAcceptance(ErrConflict)
	}
	var recapEnabled *bool
	if isAgent {
		if recoveredSandbox != nil {
			recapEnabled = request.frozenRecapEnabled
		} else {
			recapEnabled, err = recap.Resolve(ctx, s.repository, request.OwnerID, request.RecapEnabled)
			if err != nil {
				return Record{}, fmt.Errorf("load default recap preference: %w", err)
			}
		}
	}
	if !sandbox.IsReadyForWork() {
		return s.persistOpenRejection(ctx, request, sandbox, fingerprint, ErrConflict)
	}
	if agent, ok := agents.Lookup(request.LaunchKind); ok {
		found := false
		for _, tool := range sandbox.Tools {
			if tool.Name == agent.ToolID {
				found = true
			}
		}
		if !found {
			return Record{}, ErrConflict
		}
		if s.agentReadiness != nil {
			if err := s.agentReadiness.CheckLaunch(ctx, request.OwnerID, agent.Kind); err != nil {
				var readiness *appRuntime.AgentLaunchError
				if errors.As(err, &readiness) && !readiness.Temporary() {
					return s.persistOpenRejection(ctx, request, sandbox, fingerprint, err)
				}
				return Record{}, err
			}
		}
	}
	if sandbox.Status != session.StateReady || sandbox.RuntimeProtocol != appRuntime.AgentProtocolV1 || !sandbox.RuntimeReachable {
		return s.persistOpenRejection(ctx, request, sandbox, fingerprint, ErrConflict)
	}
	if sandbox.Lifecycle.PendingDelete != nil || sandbox.Lifecycle.Delete != nil {
		return s.persistOpenRejection(ctx, request, sandbox, fingerprint, ErrConflict)
	}
	if requireRecovered && sandbox.Lifecycle.ResourcesRecoveredGeneration != sandbox.Lifecycle.OwnerGeneration {
		return s.persistOpenRejection(ctx, request, sandbox, fingerprint, ErrConflict)
	}
	identity, err := appRuntime.ProcessIdentity(ctx, s.runtime, expectedSandbox(sandbox))
	if err != nil {
		if errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) || errors.Is(err, appRuntime.ErrUnsupportedRuntime) || errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
			return s.persistOpenRejection(ctx, request, sandbox, fingerprint, ErrUnsupportedRuntime)
		}
		return Record{}, err
	}
	if !identity.MatchesProcessProfile(sandbox.RuntimeProfile) {
		return s.persistOpenRejection(ctx, request, sandbox, fingerprint, ErrUnsupportedRuntime)
	}
	id, err := terminalID()
	if err != nil {
		return Record{}, err
	}
	now := s.now().UTC()
	record := Record{ID: id, OwnerID: request.OwnerID, SessionID: request.SessionID, Generation: 1, OperationID: request.OperationID, RequestFingerprint: fingerprint, Title: request.Title, LaunchKind: request.LaunchKind, Argv: append([]string(nil), request.Argv...), WorkingDir: request.WorkingDir, Environment: append([]string{}, request.Environment...), Columns: request.Columns, Rows: request.Rows, RuntimeIncarnation: sandbox.RuntimeIncarnation, ProcessProfileID: identity.ProcessProfile.ID, ProcessProfileDigest: identity.ProcessProfile.Digest, State: StateStarting, DisplayState: DisplayRestoring, CreatedAt: now}
	record.RecapEnabled = recapEnabled
	inserted, err := s.insert(ctx, record)
	if err != nil {
		return Record{}, err
	}
	if !inserted {
		return s.resolveOpenAfterDuplicate(ctx, request, fingerprint)
	}
	projected, err := s.resumeOpen(ctx, sandbox, record)
	if err != nil {
		var agentErr *appRuntime.AgentError
		if errors.As(err, &agentErr) && terminalPreAcceptanceRejection(agentErr) {
			now := s.now().UTC()
			code, message, reason := openRejectionDetails(err)
			updated, updateErr := s.transition(ctx, record.ID, StateStarting, StateEnded, map[string]any{"end_reason": EndStartFailed, "ended_at": now, "closed_at": now, "open_outcome": OpenOutcomeRejectedBeforeAcceptance, "open_error_code": code, "open_error_message": message, "open_error_reason": reason})
			if updateErr != nil || !updated {
				// A runtime attempt was rejected, but the logical Open operation is
				// not definitively rejected until that outcome is durable. Do not
				// retain AgentError in this error chain: the HTTP layer must publish
				// an unknown/retryable result, allowing the same operation ID to be
				// reconciled without contradicting a client-visible 409.
				if updateErr != nil {
					return Record{}, fmt.Errorf("persist terminal rejection: %w", updateErr)
				}
				return Record{}, errors.New("persist terminal rejection: terminal projection changed concurrently")
			}
			failed := record
			failed.State, failed.EndReason, failed.OpenOutcome = StateEnded, EndStartFailed, OpenOutcomeRejectedBeforeAcceptance
			failed.EndedAt, failed.ClosedAt = &now, &now
			failed.OpenErrorCode, failed.OpenErrorMessage, failed.OpenErrorReason = code, message, reason
			loaded, loadErr := s.repository.TerminalByID(ctx, record.ID)
			if loadErr == nil {
				failed = loaded
			}
			return failed, rejectOpenBeforeAcceptance(errors.Join(err, loadErr))
		}
		s.logger.Warn("terminal open acknowledgement was lost; reconciliation will retry the exact operation", "terminal_id", record.ID, "error", err)
		s.startMonitor(sandbox, record)
		return record, nil
	}
	s.startMonitor(sandbox, projected)
	return projected, nil
}

// persistOpenRejection commits a negative receipt through the exact unique
// boundary used by accepted terminals. An earlier insert whose response was
// lost either wins this race and is returned, or loses to this receipt and can
// no longer materialize later. Consequently a caller may discard its
// idempotency key only after this method returns the typed rejection.
func (s *Service) persistOpenRejection(ctx context.Context, request OpenRequest, sandbox session.Record, fingerprint string, cause error) (Record, error) {
	profile := sandbox.RuntimeProfile
	if sandbox.RuntimeIncarnation == "" || profile == nil || profile.ID == "" || profile.Digest == "" {
		// Without a schema-valid durable receipt, the outcome remains ambiguous.
		return Record{}, cause
	}
	id, err := terminalID()
	if err != nil {
		return Record{}, err
	}
	now := s.now().UTC()
	code, message, reason := openRejectionDetails(cause)
	receipt := Record{
		ID: id, OwnerID: request.OwnerID, SessionID: request.SessionID,
		Generation: 1, OperationID: request.OperationID, RequestFingerprint: fingerprint,
		OpenOutcome: OpenOutcomeRejectedBeforeAcceptance, OpenErrorCode: code, OpenErrorMessage: message, OpenErrorReason: reason,
		Title: request.Title, LaunchKind: request.LaunchKind,
		Argv: append([]string(nil), request.Argv...), WorkingDir: request.WorkingDir,
		Environment: append([]string{}, request.Environment...), Columns: request.Columns, Rows: request.Rows,
		RuntimeIncarnation: sandbox.RuntimeIncarnation, ProcessProfileID: profile.ID, ProcessProfileDigest: profile.Digest,
		State: StateEnded, DisplayState: DisplayRestoring, EndReason: EndStartFailed,
		CreatedAt: now, EndedAt: &now, ClosedAt: &now,
	}
	inserted, err := s.insert(ctx, receipt)
	if err != nil {
		return Record{}, err
	}
	if inserted {
		return receipt, rejectOpenBeforeAcceptance(cause)
	}
	return s.resolveOpenAfterDuplicate(ctx, request, fingerprint)
}

var errOpenOutcomeUnavailable = errors.New("terminal open outcome is not yet observable")

func (s *Service) resolveOpenAfterDuplicate(ctx context.Context, request OpenRequest, fingerprint string) (Record, error) {
	existing, err := s.repository.TerminalByOperation(ctx, request.SessionID, request.OperationID)
	if err != nil {
		// InsertTerminal already proved that another outcome owns the unique
		// boundary. A failed read-back cannot prove either acceptance or
		// rejection, including when a lagging view reports ErrNotFound.
		return Record{}, fmt.Errorf("%w: %v", errOpenOutcomeUnavailable, err)
	}
	return resolvePersistedOpen(existing, fingerprint)
}

// resolvePersistedOpen is the sole interpreter of an immutable Open outcome.
// Callers use it both before attempting an insert and after losing the unique
// (session_id, operation_id) boundary, so a durable rejection can never be
// exposed as a successfully created terminal merely because it was observed
// through a duplicate-insert read-back.
func resolvePersistedOpen(existing Record, fingerprint string) (Record, error) {
	if existing.RequestFingerprint != fingerprint {
		return Record{}, ErrConflict
	}
	if existing.RejectedBeforeAcceptance() {
		return existing, rejectOpenBeforeAcceptance(ErrConflict)
	}
	return existing, nil
}

func openRejectionDetails(cause error) (code, message, reason string) {
	var readiness *appRuntime.AgentLaunchError
	if errors.As(cause, &readiness) {
		return readiness.ErrorCode(), readiness.Message(), readiness.Reason
	}
	var agentErr *appRuntime.AgentError
	if errors.As(cause, &agentErr) {
		code, message := agentErr.Code, agentErr.Message
		if code == "" {
			code = "terminal_conflict"
		}
		if message == "" {
			message = code
		}
		return code, message, ""
	}
	if errors.Is(cause, ErrUnsupportedRuntime) {
		return "runtime_contract_mismatch", "The sandbox runtime does not match the current terminal contract", ""
	}
	return "terminal_conflict", "Terminal cannot be opened in its current state", ""
}

func terminalPreAcceptanceRejection(err *appRuntime.AgentError) bool {
	return err.Code != "admission_closed" && err.Acceptance == appRuntime.AgentAcceptanceRejectedBeforeAcceptance
}

func openFingerprint(request OpenRequest) (string, error) {
	encoded, err := json.Marshal(struct {
		Title        string   `json:"title"`
		Argv         []string `json:"argv"`
		WorkingDir   string   `json:"working_dir"`
		Environment  []string `json:"environment"`
		Columns      uint     `json:"columns"`
		Rows         uint     `json:"rows"`
		LaunchKind   string   `json:"launch_kind"`
		RecapEnabled *bool    `json:"recap_enabled,omitempty"`
	}{request.Title, request.Argv, request.WorkingDir, request.Environment, request.Columns, request.Rows, request.LaunchKind, request.RecapEnabled})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func inferredLaunchKind(record Record) string {
	if record.LaunchKind != "" {
		return record.LaunchKind
	}
	return "terminal"
}

func (s *Service) resumeOpen(ctx context.Context, sandbox session.Record, record Record) (Record, error) {
	return s.resumeOpenTarget(ctx, workspaceRuntimeTarget(sandbox), record)
}

func (s *Service) resumeOpenTarget(ctx context.Context, target RuntimeTarget, record Record) (Record, error) {
	message := map[string]any{"type": "terminal.open", "request_id": appRuntime.NewRequestID("terminal-open"), "runtime_incarnation": target.Sandbox.RuntimeIncarnation, "terminal_id": record.ID, "generation": record.Generation, "operation_id": record.OperationID, "spec_fingerprint": record.RequestFingerprint, "launch_kind": record.LaunchKind, "argv": record.Argv, "working_dir": record.WorkingDir, "environment": environmentMap(record.Environment), "cols": record.Columns, "rows": record.Rows}
	if record.LaunchKind == agents.Codex {
		message["agent_version"] = target.AgentVersion
		if target.AgentAdapter != "" {
			message["agent_adapter"] = target.AgentAdapter
		}
		if target.MetadataProvider != "" {
			message["metadata_provider"] = target.MetadataProvider
		}
	}
	var response terminalResponse
	if err := appRuntime.CallAgent(ctx, s.runtime, target.Sandbox, message, &response); err != nil {
		return Record{}, fmt.Errorf("open runtime terminal: %w", err)
	}
	return s.apply(ctx, record, response.Terminal)
}

func environmentMap(values []string) map[string]string {
	result := make(map[string]string, len(values))
	for _, value := range values {
		if name, entry, ok := strings.Cut(value, "="); ok {
			result[name] = entry
		}
	}
	return result
}

func workspacePath(value string) bool {
	return value == "/workspace" || strings.HasPrefix(value, "/workspace/")
}

func normalizeTerminalEnvironment(values []string) ([]string, error) {
	normalized, ok := appRuntime.NormalizeUserEnvironment(values)
	if !ok {
		return nil, ErrConflict
	}
	return normalized, nil
}

func (s *Service) resumeOpenTargetIfSupported(ctx context.Context, target RuntimeTarget, record Record) (Record, error) {
	identity, err := appRuntime.ProcessIdentity(ctx, s.runtime, target.Sandbox)
	if err != nil {
		if errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) || errors.Is(err, appRuntime.ErrUnsupportedRuntime) || errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
			return Record{}, ErrUnsupportedRuntime
		}
		return Record{}, err
	}
	if target.ProcessProfile == nil || !identity.MatchesProcessProfile(target.ProcessProfile) || record.ProcessProfileID != identity.ProcessProfile.ID || record.ProcessProfileDigest != identity.ProcessProfile.Digest {
		return Record{}, ErrUnsupportedRuntime
	}
	return s.resumeOpenTarget(ctx, target, record)
}

type runtimeTerminal struct {
	OperationID          string         `json:"operation_id"`
	SpecFingerprint      string         `json:"spec_fingerprint"`
	ID                   string         `json:"id"`
	Generation           int64          `json:"generation"`
	Status               State          `json:"status"`
	RuntimeIncarnation   string         `json:"runtime_incarnation"`
	ProcessProfileID     string         `json:"process_profile_id"`
	ProcessProfileDigest string         `json:"process_profile_digest"`
	ProcessSpecDigest    string         `json:"process_spec_digest"`
	SupervisorPID        int            `json:"supervisor_pid"`
	PayloadPID           int            `json:"payload_pid"`
	ControllerID         string         `json:"controller_id"`
	ControllerEpoch      int64          `json:"controller_epoch"`
	EarliestCursor       uint64         `json:"earliest_cursor"`
	LatestCursor         uint64         `json:"latest_cursor"`
	OutputTruncated      bool           `json:"output_truncated"`
	DisplayState         DisplayState   `json:"display_state"`
	DisplayReason        string         `json:"display_reason"`
	DisplayCursor        uint64         `json:"display_cursor"`
	ExitCode             *int           `json:"exit_code"`
	EndReason            EndReason      `json:"end_reason"`
	StartFailureStage    string         `json:"start_failure_stage,omitempty"`
	StartedAt            *time.Time     `json:"started_at"`
	StopRequestedAt      *time.Time     `json:"stop_requested_at"`
	EndedAt              *time.Time     `json:"ended_at"`
	DetectedAt           *time.Time     `json:"detected_at"`
	Closed               bool           `json:"closed"`
	CleanupStatus        string         `json:"cleanup_status"`
	CleanupReason        string         `json:"cleanup_reason"`
	LaunchKind           string         `json:"launch_kind"`
	Agent                *AgentMetadata `json:"agent"`
}
type terminalResponse struct {
	appRuntime.AgentMessage
	Terminal runtimeTerminal `json:"terminal"`
}

func (r *terminalResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

func (s *Service) apply(ctx context.Context, current Record, remote runtimeTerminal) (Record, error) {
	if remote.ID != current.ID || remote.Generation != current.Generation {
		return Record{}, errors.New("runtime returned a different terminal identity")
	}
	// A supervisor exit with unconfirmed descendants is not terminal cleanup.
	if remote.Status == StateEnded && remote.EndReason == EndTerminationUnconfirmed && current.State != StateEnded {
		remote.Status = StateStopping
	}
	fields := map[string]any{"runtime_incarnation": remote.RuntimeIncarnation, "controller_epoch": remote.ControllerEpoch, "earliest_cursor": remote.EarliestCursor, "latest_cursor": remote.LatestCursor, "output_truncated": remote.OutputTruncated, "display_state": remote.DisplayState, "display_reason": remote.DisplayReason, "display_cursor": remote.DisplayCursor}
	fields["cleanup_status"] = optionalNonEmptyString(remote.CleanupStatus)
	fields["cleanup_reason"] = optionalNonEmptyString(remote.CleanupReason)
	launchKind := inferredLaunchKind(current)
	if current.LaunchKind == "" {
		fields["launch_kind"] = launchKind
	}
	if remote.LaunchKind != "" {
		if remote.LaunchKind != launchKind {
			return Record{}, errors.New("runtime returned a different terminal launch kind")
		}
		fields["launch_kind"] = remote.LaunchKind
	}
	var agent *AgentMetadata
	if remote.Agent != nil {
		normalizeAgentMetadata(remote.Agent)
		if !agents.IsAgent(launchKind) || remote.Agent.Kind != launchKind || !validAgentActivity(remote.Agent.Activity) || !validAgentBindingState(remote.Agent.BindingState) || !validAgentObserverState(remote.Agent.ObserverState) || !validAgentFieldState(remote.Agent.ModelState) || !validAgentFieldState(remote.Agent.EffortState) || !validAgentFieldState(remote.Agent.RepositoryState) || remote.Agent.Revision < 0 || remote.Agent.PendingInputCount < 0 {
			return Record{}, errors.New("runtime returned invalid agent metadata")
		}
		agent = remote.Agent
	}
	// Optional runtime ownership fields are absent, rather than invalid empty
	// values, when no process or controller currently owns the terminal.
	fields["supervisor_pid"] = optionalPositiveInt(remote.SupervisorPID)
	fields["payload_pid"] = optionalPositiveInt(remote.PayloadPID)
	fields["controller_id"] = optionalNonEmptyString(remote.ControllerID)
	if current.ProcessProfileID != "" || current.ProcessProfileDigest != "" {
		if remote.ProcessProfileID != current.ProcessProfileID || remote.ProcessProfileDigest != current.ProcessProfileDigest || (!remote.Closed && remote.ProcessSpecDigest == "") {
			return Record{}, errors.New("runtime returned a missing or different terminal process profile")
		}
	}
	if remote.ProcessProfileID != "" {
		fields["process_profile_id"] = remote.ProcessProfileID
	}
	if remote.ProcessProfileDigest != "" {
		fields["process_profile_digest"] = remote.ProcessProfileDigest
	}
	if remote.ProcessSpecDigest != "" {
		fields["process_spec_digest"] = remote.ProcessSpecDigest
	}
	if remote.EndReason == EndStartFailed && (remote.StartFailureStage == "process_spec" || remote.StartFailureStage == "acceptance" || remote.StartFailureStage == "observer") {
		fields["start_failure_stage"] = remote.StartFailureStage
		s.logger.WarnContext(ctx, "terminal start failed", "event", "terminal_start_failed", "terminal_id", current.ID, "operation_id", current.OperationID, "stage", remote.StartFailureStage, "payload_started", remote.PayloadPID > 0, "exit_code", remote.ExitCode)
	}
	if remote.EndReason.Valid() {
		fields["end_reason"] = remote.EndReason
	}
	if remote.ExitCode != nil {
		fields["exit_code"] = *remote.ExitCode
	}
	if remote.StartedAt != nil {
		fields["started_at"] = *remote.StartedAt
	}
	if remote.StopRequestedAt != nil && current.StopRequestedAt == nil {
		fields["stop_requested_at"] = *remote.StopRequestedAt
	}
	if remote.EndedAt != nil {
		fields["ended_at"] = *remote.EndedAt
	}
	if remote.DetectedAt != nil {
		fields["detected_at"] = *remote.DetectedAt
	}
	if remote.Status == StateEnded && current.CloseOperationID != "" && current.ClosedAt == nil {
		fields["closed_at"] = s.now().UTC()
	}
	var updated bool
	var err error
	if current.State == remote.Status {
		updated, err = s.update(ctx, current.ID, current.State, fields)
	} else {
		updated, err = s.transition(ctx, current.ID, current.State, remote.Status, fields)
	}
	if err != nil || !updated {
		// A subscribed metadata event may have persisted the same completed
		// lifecycle before the command reply arrives. Preserve close fields
		// from the reply, without rewinding a concurrent stop or completion.
		if err == nil {
			latest, loadErr := s.repository.TerminalByID(ctx, current.ID)
			if loadErr == nil && latest.Generation == remote.Generation && latest.RuntimeIncarnation == remote.RuntimeIncarnation {
				if (latest.State == StateEnded && remote.Status != StateEnded) || (latest.State == StateStopping && remote.Status == StateRunning) {
					return latest, nil
				}
				if latest.State == remote.Status {
					updated, err = s.update(ctx, current.ID, latest.State, fields)
				}
			}
		}
	}
	if err != nil || !updated {
		return Record{}, errors.Join(errors.New("persist terminal projection"), err)
	}
	if agent != nil {
		accepted, err := s.updateAgent(ctx, current.ID, remote.Status, remote.Generation, remote.RuntimeIncarnation, *agent)
		if err != nil {
			return Record{}, errors.Join(errors.New("persist terminal agent projection"), err)
		}
		before := current.Agent
		if accepted && agent.AuthError != "" && (before == nil || before.AuthError != agent.AuthError || before.Revision != agent.Revision) && s.onAgentFailure != nil {
			s.onAgentFailure(current.OwnerID, current.SessionID, agent.Kind)
		}
		if before == nil || before.Activity != agent.Activity || before.PendingInputCount != agent.PendingInputCount || before.ObserverState != agent.ObserverState || before.BindingState != agent.BindingState || before.Binding != agent.Binding || before.ModelState != agent.ModelState || before.EffortState != agent.EffortState || before.StatusReasonCode != agent.StatusReasonCode || before.Model != agent.Model || before.Effort != agent.Effort {
			outcome := "accepted"
			if !accepted {
				outcome = "stale_rejected"
			}
			s.logger.Info("Agent metadata projection", "event", "agent_metadata_projection", "component", "agent_observer", "agent_kind", agent.Kind, "outcome", outcome, "sandbox_id", current.SessionID, "terminal_id", current.ID, "runtime_incarnation", remote.RuntimeIncarnation, "agent_revision", agent.Revision, "activity", diagnostics.ID(agent.Activity), "pending_input_count", agent.PendingInputCount, "projection_generation", current.Generation, "observer_state", diagnostics.ID(agent.ObserverState), "binding_state", diagnostics.ID(agent.BindingState), "model_state", diagnostics.ID(agent.ModelState), "effort_state", diagnostics.ID(agent.EffortState), "status_reason_code", diagnostics.ID(agent.StatusReasonCode), "model", diagnostics.ID(agent.Model), "effort", diagnostics.ID(agent.Effort), "thread_id", diagnostics.ID(agent.Binding))
		}
	}
	projected, err := s.repository.TerminalByID(ctx, current.ID)
	if err == nil {
		s.recordInitialAgentModel(ctx, projected, session.Record{})
		recovered := s.observeAgent(projected)
		if recovered || !sameVisibleTerminal(current, projected) {
			s.notifySession(projected)
		}
	}
	return projected, err
}

func (s *Service) recordInitialAgentModel(ctx context.Context, terminal Record, sandbox session.Record) {
	if terminal.EffectivePurpose() != PurposeWorkspace || terminal.FirstAgentBoundAt == nil || terminal.InitialModelRecorded || len(terminal.Argv) != 8 {
		return
	}
	store, ok := s.repository.(interface {
		RecordRecentAgentModel(context.Context, string, session.RecentAgentModel) error
	})
	if !ok {
		return
	}
	if sandbox.ID == "" {
		var err error
		sandbox, err = s.sessions.Get(ctx, terminal.OwnerID, terminal.SessionID)
		if err != nil {
			s.logger.WarnContext(ctx, "initial terminal model could not be read", "terminal_id", terminal.ID, "error", err)
			return
		}
	}
	initial := sandbox.InitialTerminal
	if sandbox.ID != terminal.SessionID || sandbox.OwnerID != terminal.OwnerID || initial == nil ||
		initial.OperationID != terminal.OperationID || !slices.Equal(initial.Argv, terminal.Argv) {
		return
	}
	selection, ok := initialAgentSelection(terminal.LaunchKind, terminal.Argv)
	if !ok {
		return
	}
	if err := store.RecordRecentAgentModel(ctx, terminal.OwnerID, session.RecentAgentModel{
		AgentSelection: selection, SucceededAt: *terminal.FirstAgentBoundAt, SourceID: terminal.ID,
	}); err != nil {
		s.logger.WarnContext(ctx, "initial terminal model could not be recorded", "terminal_id", terminal.ID, "error", err)
		return
	}
	// The history write is idempotent and the first binding survives closure.
	if _, err := s.update(ctx, terminal.ID, terminal.State, map[string]any{"initial_model_recorded": true}); err != nil {
		s.logger.WarnContext(ctx, "initial terminal model receipt could not be recorded", "terminal_id", terminal.ID, "error", err)
	}
}

// Recover the create settings from the frozen positional launcher. Later
// edits to session agent settings do not change what the initial tab ran.
func initialAgentSelection(kind string, argv []string) (session.AgentSelection, bool) {
	tool, ok := agents.Lookup(kind)
	if !ok || len(argv) != 8 || !slices.Equal(argv[:5], []string{"/bin/bash", "-ic",
		tool.Launcher + ` "$@" || exit "$?"; exec /bin/bash -i`, tool.Launcher, "--model"}) {
		return session.AgentSelection{}, false
	}
	flag, effort := "--effort", argv[7]
	if kind == agents.Codex {
		quoted, prefixed := strings.CutPrefix(effort, "model_reasoning_effort=")
		value, err := strconv.Unquote(quoted)
		if !prefixed || err != nil || quoted != strconv.Quote(value) {
			return session.AgentSelection{}, false
		}
		flag, effort = "-c", value
	}
	selection := session.AgentSelection{Kind: kind, Model: argv[5], Effort: effort}
	return selection, argv[6] == flag && selection.Valid()
}

func normalizeAgentMetadata(metadata *AgentMetadata) {
	if metadata.BindingState == "" {
		if metadata.Binding == "" {
			metadata.BindingState = "unbound"
		} else {
			metadata.BindingState = "bound"
		}
	}
	if metadata.ObserverState == "" {
		if metadata.ObservedAt == nil {
			metadata.ObserverState = "initializing"
		} else if metadata.Activity == "error" {
			metadata.ObserverState = "degraded"
		} else {
			metadata.ObserverState = "available"
		}
	}
	if metadata.ModelState == "" {
		metadata.ModelState = fieldState(metadata.Model)
	}
	if metadata.EffortState == "" {
		metadata.EffortState = fieldState(metadata.Effort)
	}
	if metadata.RepositoryState == "" {
		metadata.RepositoryState = fieldState(metadata.Repository)
	}
}

func fieldState(value string) string {
	if value == "" {
		return "pending"
	}
	return "known"
}

func validAgentBindingState(value string) bool { return value == "unbound" || value == "bound" }
func validAgentObserverState(value string) bool {
	return value == "initializing" || value == "available" || value == "degraded" || value == "unsupported" || value == "unverified"
}
func validAgentFieldState(value string) bool {
	return value == "pending" || value == "known" || value == "stale" || value == "unavailable" || value == "not_applicable"
}

func validAgentActivity(activity string) bool {
	switch activity {
	case "idle", "working", "needs_input", "unknown", "error":
		return true
	default:
		return false
	}
}

func optionalPositiveInt(value int) any {
	if value > 0 {
		return value
	}
	return nil
}

func optionalNonEmptyString(value string) any {
	if value != "" {
		return value
	}
	return nil
}

func (s *Service) Attach(ctx context.Context, ownerID, id, attachmentID, clientID, intent string) (appRuntime.AgentBridge, Record, error) {
	return s.AttachWithIntent(ctx, ownerID, id, attachmentID, clientID, intent, "", "", 0)
}

func (s *Service) PrepareAttachment(ctx context.Context, ownerID, id, clientID, operationID, desired string, generation int64, incarnation string, expectedEpoch int64) (Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if clientID == "" || len(clientID) > 64 || operationID == "" || len(operationID) > 128 || (desired != "observe" && desired != "acquire_or_resume" && desired != "takeover") {
		return Record{}, ErrConflict
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return Record{}, err
	}
	if record.Generation != generation || record.RuntimeIncarnation != incarnation || record.State == StateEnded || expectedEpoch < 0 {
		return Record{}, ErrConflict
	}
	target, err := s.resolveTarget(ctx, record)
	if err != nil {
		return Record{}, ErrNotFound
	}
	bridge, err := s.runtime.OpenAgent(ctx, target.Sandbox)
	if err != nil {
		return Record{}, err
	}
	defer bridge.Close()
	requestID := appRuntime.NewRequestID("terminal-control-prepare")
	request := map[string]any{"type": "terminal.control.prepare", "request_id": requestID, "runtime_incarnation": record.RuntimeIncarnation, "terminal_id": record.ID, "generation": record.Generation, "operation_id": operationID, "client_id": clientID, "desired_access": desired, "expected_controller_epoch": expectedEpoch}
	if err = bridge.Send(ctx, request); err != nil {
		return Record{}, err
	}
	for {
		var reply appRuntime.AgentMessage
		if err = bridge.Receive(ctx, &reply); err != nil {
			return Record{}, err
		}
		if !appRuntime.IsAgentReply(requestID, reply) {
			continue
		}
		if reply.Type == "error" {
			return Record{}, &appRuntime.AgentError{Code: reply.Code, Message: reply.Message, Retryable: reply.Retryable, Acceptance: reply.Acceptance}
		}
		return record, nil
	}
}

func (s *Service) AttachWithIntent(ctx context.Context, ownerID, id, attachmentID, clientID, intent, operationID, desired string, expectedEpoch int64) (appRuntime.AgentBridge, Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if clientID == "" || len(clientID) > 64 || attachmentID == "" {
		return nil, Record{}, ErrConflict
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return nil, Record{}, err
	}
	target, err := s.resolveTarget(ctx, record)
	if err != nil {
		return nil, Record{}, ErrNotFound
	}
	bridge, err := s.runtime.OpenAgent(ctx, target.Sandbox)
	if err != nil {
		return nil, Record{}, err
	}
	message := map[string]any{"type": "terminal.attach", "request_id": appRuntime.NewRequestID("terminal-attach"), "runtime_incarnation": record.RuntimeIncarnation, "terminal_id": record.ID, "generation": record.Generation, "attachment_id": attachmentID, "client_id": clientID, "intent": intent}
	if operationID != "" {
		message["control_operation_id"], message["desired_access"], message["expected_controller_epoch"] = operationID, desired, expectedEpoch
	}
	if err := bridge.Send(ctx, message); err != nil {
		bridge.Close()
		return nil, Record{}, err
	}
	return bridge, record, nil
}

func (s *Service) Terminate(ctx context.Context, ownerID, id, operationID string) (Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	if operationID == "" || len(operationID) > 256 {
		return Record{}, ErrConflict
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return Record{}, err
	}
	if record.EffectivePurpose() != PurposeWorkspace {
		return Record{}, ErrNotFound
	}
	if record.State == StateEnded {
		return record, nil
	}
	target, err := s.resolveTarget(ctx, record)
	if err != nil {
		return Record{}, ErrNotFound
	}
	now := s.now().UTC()
	if record.State != StateStopping {
		updated, updateErr := s.transition(ctx, record.ID, record.State, StateStopping, map[string]any{"stop_requested_at": now})
		if updateErr != nil || !updated {
			return Record{}, errors.Join(ErrConflict, updateErr)
		}
		record.State = StateStopping
	}
	result, err := s.terminateRuntimeTarget(ctx, target, record, operationID, false)
	return result, err
}

func (s *Service) Close(ctx context.Context, ownerID, id, operationID string, force bool) (Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	s.mu.Lock()
	lock := s.closeLocks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		s.closeLocks[id] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	if operationID == "" || len(operationID) > 256 {
		return Record{}, ErrConflict
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return Record{}, err
	}
	if record.EffectivePurpose() != PurposeWorkspace {
		return Record{}, ErrNotFound
	}
	if record.ClosedAt != nil {
		return record, nil
	}
	if force && record.CloseOperationID != "" {
		operationID = record.CloseOperationID
	}
	if record.CloseOperationID != "" && record.CloseOperationID != operationID {
		return Record{}, ErrConflict
	}
	if sandbox, e := s.sessions.Get(ctx, ownerID, record.SessionID); e == nil && sandbox.Status == session.StateIncompatible {
		if !sandbox.RetainedWorkspaceStopped() {
			return Record{}, ErrConflict
		}
		if record.CloseOperationID == "" {
			ok, e := s.update(ctx, id, record.State, map[string]any{"close_operation_id": operationID})
			if e != nil || !ok {
				return Record{}, errors.Join(ErrConflict, e)
			}
			record.CloseOperationID = operationID
		}
		if e := s.finishStoppedRecord(ctx, record, EndRuntimeIncompatible); e != nil {
			return Record{}, e
		}
		return s.repository.TerminalByID(ctx, id)
	}
	if record.State == StateEnded {
		updated, updateErr := s.update(ctx, id, StateEnded, map[string]any{"close_operation_id": operationID})
		if updateErr != nil || !updated {
			return Record{}, errors.Join(ErrConflict, updateErr)
		}
		record.CloseOperationID = operationID
		closed, closeErr := s.terminateRuntime(ctx, session.Record{}, record, operationID, true)
		if closeErr == nil {
			return closed, nil
		}
		// The process is already durably ended, so a transient bridge failure
		// must not prevent the user from closing its UI tombstone. Session
		// recovery retries the runtime-side memory release independently.
		s.logger.Warn("closed terminal runtime release will be retried", "terminal_id", id, "error", closeErr)
		updated, updateErr = s.update(ctx, id, StateEnded, map[string]any{"closed_at": s.now().UTC()})
		if updateErr != nil || !updated {
			return Record{}, errors.Join(closeErr, updateErr)
		}
		return s.repository.TerminalByID(ctx, id)
	}
	var updated bool
	var updateErr error
	if force {
		if ok, err := s.update(ctx, id, record.State, map[string]any{"force_close_requested": true}); err != nil || !ok {
			return Record{}, errors.Join(ErrConflict, err)
		}
		record.ForceCloseRequested = true
	}
	if record.State == StateStarting || record.State == StateRunning {
		updated, updateErr = s.transition(ctx, id, record.State, StateStopping, map[string]any{"close_operation_id": operationID, "stop_requested_at": s.now().UTC()})
		if updateErr == nil && updated {
			record.State = StateStopping
		}
	} else {
		updated, updateErr = s.update(ctx, id, record.State, map[string]any{"close_operation_id": operationID})
	}
	if updateErr != nil || !updated {
		return Record{}, errors.Join(ErrConflict, updateErr)
	}
	record.CloseOperationID = operationID
	if record.StopRequestedAt == nil {
		now := s.now().UTC()
		if _, err := s.update(ctx, id, record.State, map[string]any{"stop_requested_at": now}); err != nil {
			return Record{}, err
		}
		record.StopRequestedAt = &now
	}
	target, err := s.resolveTarget(ctx, record)
	if err != nil {
		return Record{}, ErrNotFound
	}
	return s.terminateRuntimeTarget(ctx, target, record, operationID, true)
}

// ObserveCommand waits for a finite login command to finish. Canceling the
// observer never terminates the PTY; explicit lifecycle cancellation uses
// TerminateCommand.
func (s *Service) ObserveCommand(ctx context.Context, ownerID, id, generation string) (appRuntime.RunResult, error) {
	const (
		readTimeout = 2 * time.Second
		maxBackoff  = 2 * time.Second
	)
	backoff := 250 * time.Millisecond
	for {
		readCtx, cancelRead := context.WithTimeout(ctx, readTimeout)
		record, err := s.Get(readCtx, ownerID, id)
		cancelRead()
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return appRuntime.RunResult{}, err
			}
			// Repository availability is not evidence that the accepted command
			// stopped. Keep the same durable identity and retry until the login
			// deadline or explicit lifecycle cancellation owns the outcome.
			select {
			case <-ctx.Done():
				return appRuntime.RunResult{}, ctx.Err()
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = 250 * time.Millisecond
		if record.EffectivePurpose() != PurposeCodexLogin || record.TargetGeneration != generation {
			return appRuntime.RunResult{}, ErrNotFound
		}
		if record.State == StateEnded {
			exitCode := 1
			if record.ExitCode != nil {
				exitCode = *record.ExitCode
			}
			return appRuntime.RunResult{ExitCode: exitCode, Status: string(record.State), Reason: string(record.EndReason)}, nil
		}
		select {
		case <-ctx.Done():
			return appRuntime.RunResult{}, ctx.Err()
		case <-time.After(backoff):
		}
	}
}

func (s *Service) TerminateCommand(ctx context.Context, ownerID, id, generation, operationID string) error {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if record.EffectivePurpose() != PurposeCodexLogin || record.TargetGeneration != generation {
		return ErrNotFound
	}
	target, err := s.resolveTarget(ctx, record)
	if err != nil {
		return err
	}
	_, err = s.terminateRuntimeTarget(ctx, target, record, operationID, true)
	return err
}

func (s *Service) terminateRuntime(ctx context.Context, sandbox session.Record, record Record, operationID string, closeAfterEnd bool) (Record, error) {
	if sandbox.ID == "" {
		target, err := s.resolveTarget(ctx, record)
		if err != nil {
			return Record{}, ErrNotFound
		}
		return s.terminateRuntimeTarget(ctx, target, record, operationID, closeAfterEnd)
	}
	return s.terminateRuntimeTarget(ctx, workspaceRuntimeTarget(sandbox), record, operationID, closeAfterEnd)
}

func (s *Service) terminateRuntimeTarget(ctx context.Context, target RuntimeTarget, record Record, operationID string, closeAfterEnd bool) (Record, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	remote, err := s.requestTermination(ctx, target, record, operationID, closeAfterEnd)
	if err != nil {
		return Record{}, err
	}
	return s.apply(ctx, record, remote)
}

func (s *Service) requestTermination(ctx context.Context, target RuntimeTarget, record Record, operationID string, closeAfterEnd bool) (runtimeTerminal, error) {
	message := map[string]any{
		"type": "terminal.terminate", "request_id": appRuntime.NewRequestID("terminal-terminate"),
		"runtime_incarnation": record.RuntimeIncarnation, "terminal_id": record.ID, "generation": record.Generation,
		"operation_id": operationID, "close_after_end": closeAfterEnd, "force": record.ForceCloseRequested,
		// These immutable launch fields let a close accepted before a delayed
		// open create a durable runtime tombstone for the exact resource.
		"open_operation_id": record.OperationID, "spec_fingerprint": record.RequestFingerprint,
		"process_profile_id": record.ProcessProfileID, "process_profile_digest": record.ProcessProfileDigest,
		"process_spec_digest": record.ProcessSpecDigest, "cols": record.Columns, "rows": record.Rows,
	}
	var response terminalResponse
	if err := appRuntime.CallAgent(ctx, s.runtime, target.Sandbox, message, &response); err != nil {
		return runtimeTerminal{}, err
	}
	return response.Terminal, nil
}

func (s *Service) Reconcile(ctx context.Context) error {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	records, err := s.repository.ListIncompleteTerminals(ctx)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.EffectivePurpose() != PurposeWorkspace {
			// The integrations coordinator owns login recovery and resolves its
			// generation-fenced runtime before re-ensuring the same command PTY.
			continue
		}
		sandbox, loadErr := s.sessions.Get(ctx, record.OwnerID, record.SessionID)
		if loadErr != nil {
			s.logger.Warn("terminal sandbox unavailable during reconciliation", "terminal_id", record.ID, "session_id", record.SessionID, "error", loadErr)
			continue
		}
		if reconcileErr := s.reconcileRecord(ctx, record, sandbox); reconcileErr != nil {
			// A terminal is an isolated recoverable resource. One unavailable
			// sandbox must not prevent the backend from starting and recovering
			// every other session; the lifecycle controller keeps retrying it.
			s.logger.Warn("terminal runtime unavailable during reconciliation", "terminal_id", record.ID, "session_id", record.SessionID, "error", reconcileErr)
		}
	}
	return nil
}

// RecoverSession performs the same recovery algorithm for one controller-owned
// session. It does not scan or mutate any other sandbox.
func (s *Service) RecoverSession(ctx context.Context, sandbox session.Record) error {
	if sandbox.PendingWorkspaceCleanup() {
		return nil
	}
	defer s.notifyChange(sandbox.OwnerID)
	records, err := s.repository.ListTerminals(ctx, sandbox.ID)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.EffectivePurpose() != PurposeWorkspace {
			continue
		}
		s.recordInitialAgentModel(ctx, record, sandbox)
		if sandbox.Status == session.StateIncompatible || (sandbox.Status == session.StateDeleted && sandbox.Lifecycle.Incompatibility != nil) {
			if sandbox.RetainedWorkspaceStopped() || sandbox.Status == session.StateDeleted {
				if e := s.finishStoppedRecord(ctx, record, EndRuntimeIncompatible); e != nil {
					return e
				}
			}
			continue
		}
		if record.State == StateEnded {
			if record.CloseOperationID != "" {
				if _, releaseErr := s.terminateRuntime(ctx, sandbox, record, record.CloseOperationID, true); releaseErr != nil {
					s.logger.Warn("closed terminal runtime release remains pending", "terminal_id", record.ID, "session_id", sandbox.ID, "error", releaseErr)
					if record.ClosedAt == nil {
						now := s.now().UTC()
						if updated, updateErr := s.update(ctx, record.ID, StateEnded, map[string]any{"closed_at": now}); updateErr != nil || !updated {
							return errors.Join(releaseErr, updateErr)
						}
					}
				}
			}
			continue
		}
		if reconcileErr := s.reconcileRecord(ctx, record, sandbox); reconcileErr != nil {
			return reconcileErr
		}
	}
	if sandbox.IsReadyForWork() && sandbox.InitialTerminal != nil {
		initialValue := *sandbox.InitialTerminal
		initial := &initialValue
		_, openErr := s.open(ctx, OpenRequest{OwnerID: sandbox.OwnerID, SessionID: sandbox.ID, OperationID: initial.OperationID, Title: initial.Title, LaunchKind: initial.LaunchKind, Argv: initial.Argv, WorkingDir: initial.WorkingDir, Environment: initial.Environment, Columns: initial.Columns, Rows: initial.Rows, RecapEnabled: initial.RecapEnabled, frozenRecapEnabled: initial.FrozenRecapEnabled}, false, &sandbox)
		if openErr != nil {
			s.logger.Warn("initial tab could not be opened; sandbox remains available", "session_id", sandbox.ID, "error", openErr)
		}
	}
	return nil
}

func (s *Service) reconcileRecord(ctx context.Context, record Record, knownSandbox session.Record) error {
	sandbox := knownSandbox
	var loadErr error
	if sandbox.ID == "" {
		sandbox, loadErr = s.sessions.Get(ctx, record.OwnerID, record.SessionID)
	}
	if loadErr != nil {
		s.logger.Warn("terminal sandbox unavailable during reconciliation", "terminal_id", record.ID, "session_id", record.SessionID, "error", loadErr)
		return loadErr
	}
	if sandbox.Status == session.StateIncompatible || (sandbox.Status == session.StateDeleted && sandbox.Lifecycle.Incompatibility != nil) {
		if sandbox.RetainedWorkspaceStopped() || sandbox.Status == session.StateDeleted {
			return s.finishStoppedRecord(ctx, record, EndRuntimeIncompatible)
		}
		return nil
	}
	if sandbox.PendingWorkspaceCleanup() {
		return nil
	}
	if sandbox.Status == session.StateDeleted || (sandbox.Status == session.StateFailed && !sandbox.RuntimeReachable) {
		return s.markLost(ctx, record, EndContainerStopped)
	}
	if sandbox.RuntimeIncarnation != record.RuntimeIncarnation {
		return s.markLost(ctx, record, EndRuntimeLost)
	}
	target := workspaceRuntimeTarget(sandbox)
	if record.State == StateRunning && record.CloseOperationID == "" && s.sandboxStreamCurrent(target, record) {
		return nil
	}
	remote, inspectErr := s.inspectTerminalTarget(ctx, target, record.ID)
	if inspectErr != nil {
		// No monitor runs yet: bound a status this Manager never confirmed.
		s.expireAgent(record)
		return inspectErr
	}
	if remote.ID == "" && record.CloseOperationID != "" {
		// A negative inspection is only an observation. The ordered terminate
		// command installs the runtime-side tombstone that fences any delayed
		// open before ClosedAt can become durable.
		_, terminateErr := s.terminateRuntime(ctx, sandbox, record, record.CloseOperationID, true)
		return terminateErr
	}
	if record.State == StateStarting && record.CloseOperationID == "" && !s.canResumeWorkspaceOpen(sandbox, record) {
		if outcome, err := s.finishInterruptedOpen(ctx, target, record, remote); outcome != openOwnerObserved {
			return err
		}
	}
	if remote.ID == "" && record.State == StateStarting {
		projected, openErr := s.resumeOpenTargetIfSupported(ctx, target, record)
		var agentErr *appRuntime.AgentError
		if errors.Is(openErr, ErrUnsupportedRuntime) || (errors.As(openErr, &agentErr) && terminalPreAcceptanceRejection(agentErr)) {
			return s.markLost(ctx, record, EndStartFailed)
		}
		if openErr == nil {
			s.startMonitor(sandbox, projected)
		}
		return openErr
	}
	if remote.ID == record.ID {
		if (record.State == StateStopping || record.CloseOperationID != "") && remote.Status != StateEnded {
			projected, terminateErr := s.terminateRuntime(ctx, sandbox, record, "reconcile-terminate-"+record.ID, record.CloseOperationID != "")
			if terminateErr == nil && projected.State != StateEnded {
				s.startMonitor(sandbox, projected)
			}
			return terminateErr
		}
		projected, applyErr := s.apply(ctx, record, remote)
		if applyErr == nil && projected.State != StateEnded {
			s.startMonitor(sandbox, projected)
		}
		return applyErr
	}
	return s.markLost(ctx, record, EndRuntimeLost)
}

// The lifecycle/coordinator supplies positive Docker stop/removal proof. No
// guest RPC or invented exit code is used to release a retained process.
func (s *Service) finishStoppedRecord(ctx context.Context, record Record, reason EndReason) error {
	if record.State == StateEnded && (record.ClosedAt != nil || (record.CloseOperationID == "" && record.EndReason != "")) {
		return nil
	}
	now := s.now().UTC()
	fields := map[string]any{}
	if record.State != StateEnded || record.EndReason == "" || record.EndReason == EndTerminationUnconfirmed {
		fields["end_reason"] = reason
	}
	if record.DetectedAt == nil {
		fields["detected_at"] = now
	}
	if record.CloseOperationID != "" && record.ClosedAt == nil {
		fields["closed_at"] = now
	}
	var applied bool
	var err error
	if record.State == StateEnded {
		applied, err = s.update(ctx, record.ID, StateEnded, fields)
	} else {
		applied, err = s.transition(ctx, record.ID, record.State, StateEnded, fields)
	}
	if err != nil || !applied {
		return errors.Join(ErrConflict, err)
	}
	s.mu.Lock()
	if cancel := s.monitors[record.ID]; cancel != nil {
		cancel()
	}
	s.mu.Unlock()
	s.notifyChange(record.OwnerID)
	return nil
}

type StoppedLoginCommand struct {
	OwnerID     string
	ID          string
	Generation  string
	OperationID string
	Reason      EndReason
}

// FinishStoppedCommand is generation-scoped and called only by the existing
// Codex coordinator after exact owner stop or deletion has been confirmed by Docker.
func (s *Service) FinishStoppedCommand(ctx context.Context, command StoppedLoginCommand) error {
	record, err := s.Get(ctx, command.OwnerID, command.ID)
	if err != nil {
		return err
	}
	if record.EffectivePurpose() != PurposeCodexLogin || record.TargetGeneration != command.Generation {
		return ErrNotFound
	}
	if record.CloseOperationID == "" {
		ok, e := s.update(ctx, command.ID, record.State, map[string]any{"close_operation_id": command.OperationID})
		if e != nil || !ok {
			return errors.Join(ErrConflict, e)
		}
		record.CloseOperationID = command.OperationID
	}
	return s.finishStoppedRecord(ctx, record, command.Reason)
}

func (s *Service) markLost(ctx context.Context, record Record, reason EndReason) error {
	now := s.now().UTC()
	updated, err := s.transition(ctx, record.ID, record.State, StateEnded, map[string]any{"end_reason": reason, "detected_at": now})
	if err != nil {
		return err
	}
	if !updated {
		return errors.New("terminal loss projection changed concurrently")
	}
	s.audit.Record(observability.Event{
		Action: "terminal_ended", SandboxID: record.SessionID,
		ResourceType: "terminal", ResourceID: record.ID,
		RuntimeIncarnation: record.RuntimeIncarnation, OperationID: record.OperationID,
		OccurredAt: now, Reason: string(reason), Outcome: "lost",
	})
	s.notifyChange(record.OwnerID)
	return nil
}

type inspectResponse struct {
	appRuntime.AgentMessage
	Terminal runtimeTerminal `json:"terminal"`
}

func (r *inspectResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

func (s *Service) inspectTerminalTarget(ctx context.Context, target RuntimeTarget, terminalID string) (runtimeTerminal, error) {
	var response inspectResponse
	message := map[string]any{"type": "terminal.inspect", "request_id": appRuntime.NewRequestID("terminal-inspect"), "runtime_incarnation": target.Sandbox.RuntimeIncarnation, "terminal_id": terminalID}
	if err := appRuntime.CallAgent(ctx, s.runtime, target.Sandbox, message, &response); err != nil {
		if appRuntime.IsAgentError(err, "terminal_not_found") {
			return runtimeTerminal{}, nil
		}
		return runtimeTerminal{}, err
	}
	return response.Terminal, nil
}

func (s *Service) startMonitor(sandbox session.Record, record Record) {
	s.startMonitorTarget(workspaceRuntimeTarget(sandbox), record, s.canResumeWorkspaceOpen(sandbox, record))
}

func (s *Service) startMonitorTarget(target RuntimeTarget, record Record, canResumeOpen bool) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return
	}
	if _, ok := s.monitors[record.ID]; ok {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.monitors[record.ID] = cancel
	s.mu.Unlock()
	s.startSandboxMonitor(target, record)
	go func() {
		defer func() { s.mu.Lock(); delete(s.monitors, record.ID); s.mu.Unlock() }()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		current := record
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if s.sandboxStreamCurrent(target, current) {
					s.expireAgent(current)
					continue
				}
				latest, loadErr := s.repository.TerminalByID(ctx, current.ID)
				if loadErr != nil {
					continue
				}
				current = latest
				if current.CleanupStatus == "confirmed" ||
					(current.State == StateEnded && (current.CloseOperationID == "" || current.ClosedAt != nil)) {
					return
				}
				remote, err := s.inspectTerminalTarget(ctx, target, current.ID)
				if err != nil {
					s.expireAgent(current)
					continue
				}
				if current.State == StateStarting && current.CloseOperationID == "" && !canResumeOpen {
					outcome, _ := s.finishInterruptedOpen(ctx, target, current, remote)
					switch outcome {
					case interruptedOpenProjected:
						return
					case interruptedOpenRetry:
						continue
					}
				}
				if remote.ID != current.ID {
					if current.CloseOperationID != "" {
						if _, terminateErr := s.terminateRuntimeTarget(ctx, target, current, current.CloseOperationID, true); terminateErr == nil {
							return
						}
						continue
					}
					if current.State == StateStarting {
						next, openErr := s.resumeOpenTargetIfSupported(ctx, target, current)
						var agentErr *appRuntime.AgentError
						if errors.Is(openErr, ErrUnsupportedRuntime) || (errors.As(openErr, &agentErr) && terminalPreAcceptanceRejection(agentErr)) {
							_ = s.markLost(ctx, current, EndStartFailed)
							return
						}
						if openErr == nil {
							current = next
						}
						continue
					}
					return
				}
				next, err := s.apply(ctx, current, remote)
				s.expireAgent(current)
				if err == nil {
					current = next
				}
				if current.State == StateEnded {
					return
				}
			}
		}
	}()
}

func (s *Service) Shutdown() {
	s.mu.Lock()
	s.stopping = true
	for _, cancel := range s.monitors {
		cancel()
	}
	s.mu.Unlock()
	s.closeSandboxMonitors()
}
func expectedSandbox(record session.Record) appRuntime.Sandbox {
	return record.RuntimeIdentity()
}
func terminalID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return hex.EncodeToString(value), nil
}
