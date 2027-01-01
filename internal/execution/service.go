package execution

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	ErrNotFound     = errors.New("execution not found")
	ErrInvalidInput = errors.New("invalid execution input")
	ErrNotRunning   = errors.New("execution is not running")
	ErrCapacity     = errors.New("execution capacity exhausted")
	// ErrSandboxNotReady and ErrSandboxDeleting are capacity refusals that
	// say why: the sandbox cannot take work now, or it is being
	// deleted and never will. Both stay ErrCapacity for HTTP clients.
	ErrSandboxNotReady = fmt.Errorf("%w: sandbox not ready for work", ErrCapacity)
	ErrSandboxDeleting = fmt.Errorf("%w: sandbox is being deleted", ErrCapacity)
	// ErrSandboxRecoveryRequired: automatic recovery of the sandbox stopped;
	// nothing will make it ready by itself. Its reason is in the sandbox's
	// recovery. It stays ErrCapacity (HTTP 429) for execution clients.
	ErrSandboxRecoveryRequired = fmt.Errorf("%w: sandbox recovery required", ErrCapacity)
	// ErrOutputNotAdmitted: the sandbox got no space for the output, before
	// anything of the execution was stored. Unlike ErrCapacity it is an error
	// for HTTP clients (503), and is logged.
	ErrOutputNotAdmitted  = errors.New("execution output is not admitted")
	ErrShuttingDown       = errors.New("execution service is shutting down")
	ErrUnsupportedRuntime = errors.New("sandbox runtime does not support durable executions")
	// ErrResourcesUnconfirmed: what a finished execution left running can be
	// neither stopped nor confirmed gone now (its runtime incarnation was
	// replaced inside a container that still runs).
	ErrResourcesUnconfirmed = errors.New("finished execution resources cannot be confirmed released")
)

const (
	completedRetention       = 10 * time.Minute
	outputCompletionInterval = 2 * time.Second
)

type CreateRequest struct {
	Agent                              *AgentAnnotation
	OwnerID, SessionID, IdempotencyKey string
	Argv, Environment                  []string
	WorkingDir                         string
	Timeout                            time.Duration
	AcceptedAt, DeadlineAt             *time.Time
	PolicyRevision                     string
	ExpectedIncarnation                string
	LiveInput                          bool
	PeerKey                            string
}

type OutputBudget interface {
	Ensure(context.Context, string, string) error
}

type Service struct {
	providerChanges      map[string]map[chan struct{}]struct{}
	providerCompletions  map[string]*providerCompletion
	providerHolds        map[string]providerHold
	providerWake         chan struct{}
	providerLocks        map[string]*providerLock
	onAgentFailure       func(owner, sessionID, kind string)
	outputBudget         OutputBudget
	recoveryNotify       func()
	mutationCtx          context.Context
	repository           Repository
	claudeWindows        ClaudeWindowSource
	sessions             *session.Service
	runtime              appRuntime.SandboxRuntime
	now                  func() time.Time
	mu                   sync.Mutex
	active               map[string]*activeExecution
	maxConcurrent        int
	maxOutstanding       int
	outstanding          int
	outstandingBySession map[string]int
	reservations         map[string]string
	readers              chan struct{}
	completed            []string
	maxRetained          int
	logger               *slog.Logger
	audit                *observability.Recorder
	stopping             bool
	// recovering closes admission while the first inventory of a process
	// runs; inventoried records that this inventory completed.
	recovering  bool
	inventoried bool
	reconcileMu sync.Mutex
	creating    sync.WaitGroup
}

// SetAuditRecorder installs the process-wide metadata-only audit sink before
// the service starts accepting work.
func (s *Service) SetOutputBudget(budget OutputBudget) { s.outputBudget = budget }
func (s *Service) SetRecoveryNotifier(notify func()) {
	s.mu.Lock()
	s.recoveryNotify = notify
	s.mu.Unlock()
}
func (s *Service) requestRecovery() {
	s.mu.Lock()
	notify := s.recoveryNotify
	s.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// SetAgentFailureNotifier is configured before accepting or recovering work.
func (s *Service) SetAgentFailureNotifier(notify func(owner, sessionID, kind string)) {
	s.onAgentFailure = notify
}

func (s *Service) SetAuditRecorder(recorder *observability.Recorder) { s.audit = recorder }

func (s *Service) recordLoss(record Record, reason string, detectedAt time.Time) {
	s.audit.Record(observability.Event{
		Action: "execution_ended", SandboxID: record.SessionID,
		ResourceType: "execution", ResourceID: record.ID,
		RuntimeIncarnation: record.RuntimeIncarnation,
		OccurredAt:         detectedAt, Reason: reason, Outcome: "lost",
	})
}

type activeExecution struct {
	fanout             *executionFanout
	cancel             context.CancelFunc
	done               chan struct{}
	doneOnce           sync.Once
	completedAt        time.Time
	foregroundComplete bool
}

// Preserve the existing Legacy work-admission relationship to execution slots.
const legacyOutstandingPerExecution = 2

// Memory/transport policies retain the established default envelope and vary
// independently of an operator's execution concurrency setting.
const streamReaderLimit = 400
const completedMetadataLimit = 800

func NewService(repository Repository, sessions *session.Service, runtime appRuntime.SandboxRuntime, maxConcurrent int, logger *slog.Logger) (*Service, error) {
	return NewServiceWithMutationContext(context.Background(), repository, sessions, runtime, maxConcurrent, logger)
}

func NewServiceWithMutationContext(mutationCtx context.Context, repository Repository, sessions *session.Service, runtime appRuntime.SandboxRuntime, maxConcurrent int, logger *slog.Logger) (*Service, error) {
	if mutationCtx == nil {
		return nil, errors.New("mutation context is required")
	}
	if repository == nil || sessions == nil || runtime == nil || logger == nil {
		return nil, errors.New("execution dependencies are required")
	}
	if maxConcurrent <= 0 {
		return nil, errors.New("maximum concurrent executions must be positive")
	}
	claudeWindows, _ := repository.(ClaudeWindowSource)
	return &Service{
		mutationCtx:   mutationCtx,
		claudeWindows: claudeWindows,
		repository:    repository, sessions: sessions, runtime: runtime, now: time.Now,
		active: map[string]*activeExecution{}, maxConcurrent: maxConcurrent,
		maxOutstanding: maxConcurrent * legacyOutstandingPerExecution, outstandingBySession: map[string]int{}, reservations: map[string]string{},
		readers: make(chan struct{}, streamReaderLimit), maxRetained: completedMetadataLimit,
		logger: logger, audit: observability.NewRecorder(logger, ""),
	}, nil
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
		return fmt.Errorf("execution mutation is fenced: %w", err)
	}
	return nil
}

// beginOperation registers a complete service operation under the same lock
// that closes admission during Shutdown. Capacity reservations have a
// different lifetime and must never manipulate this WaitGroup.
func (s *Service) beginOperation() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return ErrShuttingDown
	}
	s.creating.Add(1)
	return nil
}

func (s *Service) insertExecution(ctx context.Context, record Record) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	return s.repository.InsertExecution(ctx, record)
}

func (s *Service) updateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	return s.updateExecutionWithConfirmation(ctx, id, from, to, fields, nil)
}

func (s *Service) updateExecutionWithConfirmation(ctx context.Context, id string, from, to State, fields map[string]any, confirmed func()) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if from.Terminal() && from != to {
		return false, errors.New("terminal execution result is immutable")
	}
	updated, err := s.repository.UpdateExecution(ctx, id, from, to, fields)
	if err == nil && updated {
		if confirmed != nil {
			confirmed()
		}
		s.notifyProviderChange(id)
	}
	if err == nil && updated && to == StateFailed && !from.Terminal() && s.onAgentFailure != nil {
		record, readErr := s.repository.ExecutionByID(ctx, id)
		if readErr == nil && record.Agent != nil {
			s.onAgentFailure(record.OwnerID, record.SessionID, record.Agent.Kind)
		}
	}
	return updated, err
}

// Only confirmed source loss seals output without a runtime barrier. A root
// outcome alone, or a transport error, cannot establish this boundary.
func lostSourceFields(reason, failure string, now time.Time) map[string]any {
	fields := unavailableOutputFields(reason)
	fields["reason"], fields["failure"], fields["finished_at"] = reason, failure, now
	return fields
}

func unavailableOutputFields(reason string) map[string]any {
	return map[string]any{"output_complete": true, "output_incomplete": true,
		"output_unavailable": true, "output_failure": reason}
}

func (s *Service) persistUnavailableOutput(ctx context.Context, record Record, reason string) (Record, error) {
	if record.OutputComplete && record.OutputIncomplete && record.OutputUnavailable {
		return record, nil
	}
	if record.OutputFailure != "" {
		reason = record.OutputFailure
	}
	updated, err := s.updateExecution(ctx, record.ID, record.Status, record.Status, unavailableOutputFields(reason))
	if err != nil {
		return Record{}, err
	}
	if !updated {
		return Record{}, errors.New("execution output-loss projection changed concurrently")
	}
	return s.repository.ExecutionByID(ctx, record.ID)
}

func outputSourceLost(record Record, sandbox session.Record) bool {
	return (record.RuntimeIncarnation != "" && record.RuntimeIncarnation != sandbox.RuntimeIncarnation) ||
		sandbox.RetainedWorkspaceStopped() || sandbox.Status == session.StateDeleted ||
		(sandbox.Status == session.StateFailed && !sandbox.RuntimeReachable)
}

func outputNeverStarted(record Record) bool {
	return record.Status.Terminal() && record.OutputComplete && record.LatestCursor == 0 &&
		(record.RuntimeIncarnation == "" || record.Reason == "canceled_before_dispatch" || record.Reason == "start_rejected")
}

func (s *Service) Create(ctx context.Context, request CreateRequest) (Record, error) {
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	// Mongo stores millisecond UTC timestamps; canonicalize before fingerprinting
	// so the frozen request survives a repository round trip exactly.
	if request.AcceptedAt != nil {
		v := request.AcceptedAt.UTC().Truncate(time.Millisecond)
		request.AcceptedAt = &v
	}
	if request.DeadlineAt != nil {
		v := request.DeadlineAt.UTC().Truncate(time.Millisecond)
		request.DeadlineAt = &v
	}
	request.WorkingDir = strings.TrimSpace(request.WorkingDir)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if request.WorkingDir == "" {
		request.WorkingDir = "/workspace/repo"
	}
	var normalizeErr error
	if request.Agent != nil {
		a := *request.Agent
		if (a.Launcher != "" && a.Launcher != PairLauncher) || !agents.IsAgent(a.Kind) || a.SelectionRevision < 0 || len(a.Model) > 128 || len(a.Effort) > 64 || len(a.ConversationID) > 128 || strings.ContainsAny(a.Model+a.Effort+a.ConversationID, "\x00\r\n") {
			return Record{}, ErrInvalidInput
		}
		request.Agent = &a
	}
	request.Environment, normalizeErr = normalizeEnvironment(request.Environment)
	if normalizeErr != nil {
		return Record{}, normalizeErr
	}
	if err := validateRequest(request); err != nil {
		return Record{}, err
	}
	if (request.PeerKey != "" && (!request.LiveInput || !peerKeyPattern.MatchString(request.PeerKey))) || ((request.LiveInput || request.PeerKey != "") && (request.Agent == nil || request.Agent.Launcher != PairLauncher || request.Timeout > 0)) {
		return Record{}, ErrInvalidInput
	}
	if request.Agent != nil && request.Agent.Launcher == PairLauncher && !request.LiveInput {
		// Pair processes are created only by the pair service, always with live input.
		return Record{}, ErrInvalidInput
	}
	existing, lookupErr := s.repository.ExecutionByIdempotencyKey(ctx, request.SessionID, request.IdempotencyKey)
	if lookupErr == nil {
		if !sameRequest(existing, request) {
			return Record{}, ErrInvalidInput
		}
		return existing, nil
	}
	if !errors.Is(lookupErr, ErrNotFound) {
		return Record{}, lookupErr
	}
	if err := s.beginOperation(); err != nil {
		return Record{}, err
	}
	defer s.creating.Done()
	existing, lookupErr = s.repository.ExecutionByIdempotencyKey(ctx, request.SessionID, request.IdempotencyKey)
	if lookupErr == nil {
		if !sameRequest(existing, request) {
			return Record{}, ErrInvalidInput
		}
		return existing, nil
	}
	if !errors.Is(lookupErr, ErrNotFound) {
		return Record{}, lookupErr
	}
	if err := validateDeadline(request, s.now()); err != nil {
		return Record{}, err
	}
	sandboxRecord, err := s.sessions.Get(ctx, request.OwnerID, request.SessionID)
	if errors.Is(err, session.ErrNotFound) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		// Not an answer about the sandbox (a store error): nothing is refused.
		return Record{}, err
	}
	// A deleted sandbox is also not ready: deletion is checked first.
	if sandboxRecord.Status == session.StateDeleted || sandboxRecord.Status == session.StateDeleting || sandboxRecord.Lifecycle.PendingDelete != nil || sandboxRecord.Lifecycle.Delete != nil {
		return Record{}, ErrSandboxDeleting
	}
	if sandboxRecord.RecoveryRequired() {
		return Record{}, ErrSandboxRecoveryRequired
	}
	if request.ExpectedIncarnation != "" && sandboxRecord.RuntimeIncarnation != request.ExpectedIncarnation {
		return Record{}, ErrUnsupportedRuntime
	}
	if !sandboxRecord.IsReadyForWork() {
		return Record{}, ErrSandboxNotReady
	}
	if sandboxRecord.Lifecycle.SchemaVersion == session.LifecycleSchemaVersion && sandboxRecord.Lifecycle.ResourcesRecoveredGeneration != sandboxRecord.Lifecycle.OwnerGeneration {
		return Record{}, ErrSandboxNotReady
	}
	if sandboxRecord.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return Record{}, ErrUnsupportedRuntime
	}
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return Record{}, ErrUnsupportedRuntime
	}
	if s.outputBudget != nil {
		if err := s.outputBudget.Ensure(ctx, request.OwnerID, request.SessionID); err != nil {
			return Record{}, fmt.Errorf("%w: %w", ErrOutputNotAdmitted, err)
		}
	}
	identity, err := appRuntime.ProcessIdentity(ctx, agentRuntime, sandboxRecord.RuntimeIdentity())
	if err != nil {
		if errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) || errors.Is(err, appRuntime.ErrUnsupportedRuntime) || errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
			return Record{}, ErrUnsupportedRuntime
		}
		return Record{}, err
	}
	if !identity.MatchesProcessProfile(sandboxRecord.RuntimeProfile) {
		return Record{}, ErrUnsupportedRuntime
	}
	id, err := randomID()
	if err != nil {
		return Record{}, err
	}
	acquired, err := s.reserveForCreate(ctx, id, request.SessionID)
	if err != nil {
		return Record{}, err
	}
	if !acquired {
		return Record{}, errors.New("new execution identity already has a capacity reservation")
	}
	reserved := true
	defer func() {
		if reserved {
			s.releaseReservation(id)
		}
	}()
	fingerprint, err := executionFingerprint(request)
	if err != nil {
		return Record{}, fmt.Errorf("fingerprint execution: %w", err)
	}
	timeoutSeconds := int64(0)
	if request.Timeout > 0 {
		timeoutSeconds = int64((request.Timeout + time.Second - 1) / time.Second)
	}
	record := Record{Agent: request.Agent, ID: id, OwnerID: request.OwnerID, SessionID: request.SessionID, IdempotencyKey: request.IdempotencyKey, SpecFingerprint: fingerprint, Argv: append([]string{}, request.Argv...), WorkingDir: request.WorkingDir, Environment: append([]string{}, request.Environment...), TimeoutSeconds: timeoutSeconds, LiveInput: request.LiveInput, PeerKey: request.PeerKey, ExpectedIncarnation: request.ExpectedIncarnation, Status: StateQueued, ProcessProfileID: identity.ProcessProfile.ID, ProcessProfileDigest: identity.ProcessProfile.Digest, CreatedAt: s.now().UTC()}
	acceptedAt := s.now().UTC().Truncate(time.Millisecond)
	if request.AcceptedAt != nil {
		acceptedAt = request.AcceptedAt.UTC()
	}
	record.AcceptedAt, record.DeadlineAt, record.PolicyRevision = &acceptedAt, request.DeadlineAt, request.PolicyRevision
	if request.Timeout > 0 {
		deadline := acceptedAt.Add(time.Duration(timeoutSeconds) * time.Second)
		record.DeadlineAt = &deadline
	}
	record.Provider = initialProvider(record)
	inserted, err := s.insertExecution(ctx, record)
	if err != nil {
		return Record{}, fmt.Errorf("persist execution: %w", err)
	}
	if !inserted {
		existing, lookupErr := s.repository.ExecutionByIdempotencyKey(ctx, request.SessionID, request.IdempotencyKey)
		if lookupErr != nil {
			return Record{}, lookupErr
		}
		if !sameRequest(existing, request) {
			return Record{}, ErrInvalidInput
		}
		return existing, nil
	}
	s.audit.Record(observability.Event{Action: "execution_accepted", SandboxID: record.SessionID, ResourceType: "execution", ResourceID: record.ID, RuntimeIncarnation: sandboxRecord.RuntimeIncarnation, OperationID: record.IdempotencyKey, OccurredAt: acceptedAt, Outcome: "persisted", Liveness: &observability.LivenessEvidence{Authority: "execution_service", AcceptedAt: record.AcceptedAt, DeadlineAt: record.DeadlineAt, PolicyRevision: record.PolicyRevision}})
	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		now := s.now().UTC()
		_, _ = s.updateExecution(ctx, record.ID, StateQueued, StateCanceled, map[string]any{"failure": "execution service is shutting down", "finished_at": now, "output_complete": true})
		return Record{}, ErrShuttingDown
	}
	dispatched, dispatchErr := s.dispatchAgent(ctx, sandboxRecord, record, request.Timeout)
	if dispatchErr != nil {
		if dispatched.Status.Terminal() {
			return dispatched, nil
		}
		// The intent is already durable and the transport result is
		// ambiguous. Keep its capacity reservation and reconcile the exact
		// ID/fingerprint asynchronously instead of inviting a second spawn.
		dispatched = record
		dispatched.Status = StateDispatching
		s.logger.Warn("execution dispatch acknowledgement was lost", "execution_id", record.ID, "error", dispatchErr)
	}
	reserved = false // the monitor owns and releases this reservation
	s.startAgentMonitor(sandboxRecord, dispatched)
	_ = s.refreshAgentActivity(ctx, sandboxRecord)
	return dispatched, nil
}

type agentExecutionResponse struct {
	appRuntime.AgentMessage
	Execution agentExecution `json:"execution"`
}

func (r *agentExecutionResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

type agentExecution struct {
	ClaudeContext        *ClaudeContext `json:"claude_context,omitempty"`
	Observation          *Observation   `json:"observation,omitempty"`
	ID                   string         `json:"id"`
	Status               State          `json:"status"`
	RuntimeIncarnation   string         `json:"runtime_incarnation"`
	ProcessProfileID     string         `json:"process_profile_id"`
	ProcessProfileDigest string         `json:"process_profile_digest"`
	ProcessSpecDigest    string         `json:"process_spec_digest"`
	SupervisorPID        int            `json:"supervisor_pid"`
	PayloadPID           int            `json:"payload_pid"`
	EarliestCursor       uint64         `json:"earliest_cursor"`
	LatestCursor         uint64         `json:"latest_cursor"`
	OutputTruncated      bool           `json:"output_truncated"`
	OutputComplete       bool           `json:"output_complete"`
	OutputIncomplete     bool           `json:"output_incomplete"`
	OutputUnavailable    bool           `json:"output_unavailable"`
	OutputFailure        string         `json:"output_failure"`
	OutputPendingBytes   int64          `json:"output_pending_bytes"`
	ResourceState        string         `json:"resource_state"`
	ResourceEndedAt      *time.Time     `json:"resource_ended_at"`
	ExitCode             *int           `json:"exit_code"`
	ExitSignal           string         `json:"signal"`
	Failure              string         `json:"failure"`
	Reason               string         `json:"reason"`
	StartedAt            *time.Time     `json:"started_at"`
	CancelRequestedAt    *time.Time     `json:"cancel_requested_at"`
	FinishedAt           *time.Time     `json:"finished_at"`
	DetectedAt           *time.Time     `json:"detected_at"`
}

func (s *Service) dispatchAgent(ctx context.Context, sandboxRecord session.Record, record Record, timeout time.Duration) (Record, error) {
	if sandboxRecord.RuntimeIncarnation == "" {
		return Record{}, errors.New("runtime incarnation is required before dispatch")
	}
	dispatchedAt := s.now().UTC()
	if record.DeadlineAt != nil && !record.DeadlineAt.After(dispatchedAt) {
		_, err := s.updateExecution(ctx, record.ID, StateQueued, StateFailed, map[string]any{"reason": "deadline_exceeded", "finished_at": dispatchedAt, "output_complete": true, "resource_state": "drained"})
		if err != nil {
			return Record{}, err
		}
		return s.repository.ExecutionByID(ctx, record.ID)
	}
	updated, err := s.updateExecution(ctx, record.ID, StateQueued, StateDispatching, map[string]any{
		"dispatching_at": dispatchedAt, "runtime_incarnation": sandboxRecord.RuntimeIncarnation,
	})
	if err != nil || !updated {
		return Record{}, errors.Join(errors.New("persist execution dispatch"), err)
	}
	record.Status = StateDispatching
	record.RuntimeIncarnation = sandboxRecord.RuntimeIncarnation
	return s.submitAgentExecution(ctx, sandboxRecord, record, timeout)
}

func (s *Service) submitAgentExecution(ctx context.Context, sandboxRecord session.Record, record Record, timeout time.Duration) (Record, error) {
	if record.ExpectedIncarnation != "" && sandboxRecord.RuntimeIncarnation != record.ExpectedIncarnation {
		return Record{}, ErrUnsupportedRuntime
	}
	if record.Provider != nil {
		return s.submitProviderAttempt(ctx, sandboxRecord, record)
	}
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return Record{}, errors.New("sandbox runtime agent is unavailable")
	}
	request := map[string]any{
		"type": "execution.start", "request_id": appRuntime.NewRequestID("execution-start"),
		"runtime_incarnation": sandboxRecord.RuntimeIncarnation, "execution_id": record.ID,
		"spec_fingerprint": record.SpecFingerprint, "argv": record.Argv,
		"working_dir": record.WorkingDir, "environment": environmentMap(record.Environment),
	}
	if record.DeadlineAt != nil {
		request["deadline_at"], request["accepted_at"], request["policy_revision"] = record.DeadlineAt, record.AcceptedAt, record.PolicyRevision
	}
	if window := s.claudeWindow(ctx, record); window != nil {
		request["claude_window"] = window
	}
	if record.LiveInput {
		request["live_input"] = true
	}
	if record.PeerKey != "" {
		request["peer_channel"] = map[string]string{"key": record.PeerKey}
	}
	var response agentExecutionResponse
	expected := sandboxRecord.RuntimeIdentity()
	if err := appRuntime.CallAgent(ctx, agentRuntime, expected, request, &response); err != nil {
		var agentErr *appRuntime.AgentError
		if errors.As(err, &agentErr) && confirmedPreAcceptanceRejection(agentErr) {
			now := s.now().UTC()
			updated, updateErr := s.updateExecution(ctx, record.ID, record.Status, StateFailed, map[string]any{
				"reason": "start_rejected", "start_rejection_code": agentErr.Code, "failure": agentErr.Error(), "finished_at": now, "output_complete": true,
			})
			if updateErr != nil || !updated {
				return Record{}, errors.Join(fmt.Errorf("persist permanent execution rejection: %w", err), updateErr)
			}
			failed, loadErr := s.repository.ExecutionByID(ctx, record.ID)
			return failed, errors.Join(err, loadErr)
		}
		// Dispatch is intentionally left durable and uncertain. Reconcile retries
		// this exact ID/fingerprint against the same incarnation.
		return Record{}, fmt.Errorf("dispatch execution: %w", err)
	}
	if response.Execution.ID != record.ID {
		return Record{}, errors.New("runtime returned a different execution identity")
	}
	return s.applyAgentProjection(ctx, record, response.Execution)
}

func confirmedPreAcceptanceRejection(err *appRuntime.AgentError) bool {
	// Admission is a mutable gate around one delivery attempt. Even an older
	// agent that labels the attempt rejected cannot prove that another delivery
	// of the same durable operation was not accepted concurrently.
	if err.Code == "admission_closed" {
		return false
	}
	if err.Acceptance == appRuntime.AgentAcceptanceRejectedBeforeAcceptance {
		return true
	}
	if err.Acceptance != "" {
		return false
	}
	return false
}

func executionFingerprint(request CreateRequest) (string, error) {
	payload := struct {
		Argv           []string         `json:"argv"`
		WorkingDir     string           `json:"working_dir"`
		Environment    []string         `json:"environment"`
		TimeoutNS      int64            `json:"timeout_ns,omitempty"`
		AcceptedAt     *time.Time       `json:"accepted_at,omitempty"`
		DeadlineAt     *time.Time       `json:"deadline_at,omitempty"`
		PolicyRevision string           `json:"policy_revision,omitempty"`
		Agent          *AgentAnnotation `json:"agent,omitempty"`
		LiveInput      bool             `json:"live_input,omitempty"`
		PeerKey        string           `json:"peer_key,omitempty"`

		ExpectedIncarnation string `json:"expected_incarnation,omitempty"`
	}{request.Argv, request.WorkingDir, request.Environment, int64(request.Timeout), request.AcceptedAt, request.DeadlineAt, request.PolicyRevision, request.Agent, request.LiveInput, request.PeerKey, request.ExpectedIncarnation}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func environmentMap(values []string) map[string]string {
	result := make(map[string]string, len(values))
	for _, value := range values {
		key, entry, found := strings.Cut(value, "=")
		if found && key != "" {
			result[key] = entry
		}
	}
	return result
}

func (s *Service) applyAgentProjection(ctx context.Context, current Record, remote agentExecution) (Record, error) {
	if current.Status.Terminal() {
		// A terminal result is immutable. A delayed inspect/replay may still
		// carry newer output cursors, but it cannot reopen the execution.
		fields := map[string]any{}
		if remote.ClaudeContext != nil && remote.LatestCursor >= current.LatestCursor && !reflect.DeepEqual(remote.ClaudeContext, current.ClaudeContext) {
			fields["claude_context"] = remote.ClaudeContext
		}
		if remote.EarliestCursor > current.EarliestCursor {
			fields["earliest_cursor"] = remote.EarliestCursor
		}
		if remote.LatestCursor > current.LatestCursor {
			fields["latest_cursor"] = remote.LatestCursor
		}
		if remote.OutputTruncated && !current.OutputTruncated {
			fields["output_truncated"] = true
		}
		if remote.OutputComplete && !current.OutputComplete {
			fields["output_complete"] = true
		}
		if remote.OutputIncomplete && !current.OutputIncomplete {
			fields["output_incomplete"] = true
		}
		if remote.OutputUnavailable && !current.OutputUnavailable {
			fields["output_unavailable"] = true
		}
		if remote.OutputFailure != "" && current.OutputFailure != remote.OutputFailure {
			fields["output_failure"] = remote.OutputFailure
		}
		if remote.OutputPendingBytes != current.OutputPendingBytes {
			fields["output_pending_bytes"] = remote.OutputPendingBytes
		}
		if remote.ResourceState != "" && current.ResourceState != "drained" && current.ResourceState != remote.ResourceState {
			fields["resource_state"] = remote.ResourceState
		}
		if remote.ResourceEndedAt != nil && (current.ResourceEndedAt == nil || remote.ResourceEndedAt.After(*current.ResourceEndedAt)) {
			fields["resource_ended_at"] = *remote.ResourceEndedAt
		}
		if len(fields) == 0 {
			return current, nil
		}
		updated, err := s.updateExecution(ctx, current.ID, current.Status, current.Status, fields)
		if err != nil {
			return Record{}, err
		}
		if !updated {
			return Record{}, errors.New("execution output projection changed concurrently")
		}
		return s.repository.ExecutionByID(ctx, current.ID)
	}
	if current.Status == StateCanceling && !remote.Status.Terminal() {
		// A stale runtime observation must never roll back durable cancellation
		// intent. Reconciliation will keep submitting the exact cancel operation.
		return current, nil
	}
	fields := map[string]any{
		"runtime_incarnation": remote.RuntimeIncarnation, "earliest_cursor": remote.EarliestCursor,
		"latest_cursor": remote.LatestCursor, "output_truncated": remote.OutputTruncated,
		"output_complete": remote.OutputComplete, "output_incomplete": remote.OutputIncomplete,
		"output_unavailable": remote.OutputUnavailable, "output_failure": remote.OutputFailure,
		"output_pending_bytes": remote.OutputPendingBytes,
		"resource_state":       remote.ResourceState, "failure": remote.Failure, "reason": remote.Reason,
	}
	if remote.ClaudeContext != nil {
		fields["claude_context"] = remote.ClaudeContext
	}
	if remote.Observation != nil {
		fields["observation"] = remote.Observation
	}
	// A durable start can fail before either process exists. Preserve absent
	// identities instead of writing zero PIDs rejected by the storage contract.
	if remote.SupervisorPID > 0 {
		fields["supervisor_pid"] = remote.SupervisorPID
	}
	if remote.PayloadPID > 0 {
		fields["payload_pid"] = remote.PayloadPID
	}
	if current.ProcessProfileID != "" || current.ProcessProfileDigest != "" {
		if remote.ProcessProfileID != current.ProcessProfileID || remote.ProcessProfileDigest != current.ProcessProfileDigest || remote.ProcessSpecDigest == "" {
			return Record{}, errors.New("runtime returned a missing or different execution process profile")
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
	if remote.ExitCode != nil {
		fields["exit_code"] = *remote.ExitCode
	}
	if remote.ExitSignal != "" {
		fields["exit_signal"] = remote.ExitSignal
	}
	if remote.ResourceEndedAt != nil {
		fields["resource_ended_at"] = *remote.ResourceEndedAt
	}
	if remote.StartedAt != nil {
		fields["started_at"] = *remote.StartedAt
	}
	if remote.CancelRequestedAt != nil {
		fields["cancel_requested_at"] = *remote.CancelRequestedAt
	}
	if remote.FinishedAt != nil {
		fields["finished_at"] = *remote.FinishedAt
	}
	updated, err := s.updateExecution(ctx, current.ID, current.Status, remote.Status, fields)
	if err != nil {
		return Record{}, err
	}
	if !updated {
		latest, loadErr := s.repository.ExecutionByID(ctx, current.ID)
		if loadErr != nil {
			return Record{}, loadErr
		}
		if latest.Status == remote.Status || latest.Status.Terminal() {
			return latest, nil
		}
		return Record{}, errors.New("execution projection changed concurrently")
	}
	return s.repository.ExecutionByID(ctx, current.ID)
}

// applyAgentProjectionByID makes durable projection the completion boundary
// for monitor ownership. A runtime terminal event alone cannot release
// capacity when the repository read, CAS, or final read is unavailable.
func (s *Service) applyAgentProjectionByID(ctx context.Context, id string, remote agentExecution) (Record, error) {
	current, err := s.repository.ExecutionByID(ctx, id)
	if err != nil {
		return Record{}, err
	}
	projected, err := s.applyAgentProjection(ctx, current, remote)
	if err == nil && projected.Status.Terminal() {
		// The command no longer occupies foreground capacity once its root
		// outcome is durable. Keep the monitor alive to commit the output
		// boundary independently; storage backpressure cannot pin admission.
		s.mu.Lock()
		if active := s.active[id]; active != nil {
			active.foregroundComplete = true
		}
		s.releaseReservationLocked(id)
		s.mu.Unlock()
	}
	return projected, err
}

type agentOutputChunk struct {
	Cursor uint64 `json:"cursor"`
	Stream string `json:"stream"`
	Data   string `json:"data"`
}

type agentOutputRange struct {
	Chunks         []agentOutputChunk `json:"chunks"`
	NextCursor     uint64             `json:"next_cursor"`
	HasMore        bool               `json:"has_more"`
	Truncated      bool               `json:"truncated"`
	EarliestCursor uint64             `json:"earliest_cursor"`
	LatestCursor   uint64             `json:"latest_cursor"`
	Gap            bool               `json:"gap"`
}

type agentSubscriptionMessage struct {
	appRuntime.AgentMessage
	Execution          agentExecution   `json:"execution"`
	Output             agentOutputRange `json:"output"`
	ExecutionID        string           `json:"execution_id"`
	RuntimeIncarnation string           `json:"runtime_incarnation"`
	Cursor             uint64           `json:"cursor"`
	Stream             string           `json:"stream"`
	Data               string           `json:"data"`
	// SandboxOOMKills is the sandbox's own cgroup oom_kill counter, sent
	// by newer runtime agents with execution.keepalive.
	SandboxOOMKills *uint64 `json:"sandbox_oom_kills"`
}

func (m *agentSubscriptionMessage) AgentEnvelope() appRuntime.AgentMessage { return m.AgentMessage }

func (s *Service) startAgentMonitor(sandboxRecord session.Record, record Record) {
	monitorCtx, cancel := context.WithCancel(context.Background())
	active := &activeExecution{cancel: cancel, done: make(chan struct{}), fanout: newExecutionFanout()}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		cancel()
		s.releaseReservation(record.ID)
		return
	}
	if _, exists := s.active[record.ID]; exists && (record.Provider == nil || s.liveMonitorLocked(record.ID)) {
		s.mu.Unlock()
		cancel()
		return
	}
	if record.Provider != nil {
		s.forgetCompletedProviderMonitorLocked(record.ID)
	}
	s.active[record.ID] = active
	s.mu.Unlock()
	go s.monitorAgent(monitorCtx, sandboxRecord, record, active)
}

func (s *Service) monitorAgent(ctx context.Context, sandboxRecord session.Record, record Record, active *activeExecution) {
	if record.Provider != nil {
		s.monitorProvider(ctx, sandboxRecord, record, active)
		return
	}
	defer func() {
		// A canceled monitor has relinquished this runtime incarnation to a
		// lifecycle owner (runtime-loss recovery or shutdown). It must not query
		// the old agent and overwrite the owner's durable activity projection.
		// A monitor that observes normal completion remains responsible for the
		// final projection.
		if ctx.Err() == nil {
			activityCtx, activityCancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
			_ = s.refreshAgentActivity(activityCtx, sandboxRecord)
			activityCancel()
		}
		s.mu.Lock()
		s.completeAgentOwnershipLocked(record.ID, active)
		s.mu.Unlock()
	}()
	after := uint64(0)
	backoff := 250 * time.Millisecond
	inspectOnly := false
	for {
		var terminal bool
		var err error
		if inspectOnly {
			var observed Record
			observationCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			observed, err = s.reconcileAgentExecution(observationCtx, sandboxRecord, record)
			cancel()
			if err == nil {
				record = observed
				terminal = observed.Status.Terminal()
			}
		} else {
			terminal, err = s.monitorAgentConnection(ctx, sandboxRecord, record, &after)
			var permanent *StreamError
			if errors.As(err, &permanent) && !permanent.Retryable {
				inspectOnly = true
				s.logger.WarnContext(ctx, "execution_output_recovery_required", "execution_id", record.ID, "error_code", permanent.Code)
			}
		}
		if terminal || ctx.Err() != nil {
			return
		}
		if appRuntime.IsAgentError(err, "execution_not_found") {
			projectionCtx, projectionCancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
			current, loadErr := s.repository.ExecutionByID(projectionCtx, record.ID)
			if loadErr != nil {
				projectionCancel()
				s.logger.Warn("execution state unavailable after runtime not-found; retaining ownership", "execution_id", record.ID, "error", loadErr)
				// The runtime observation may be stale relative to an in-flight
				// delivery. Without the durable intent, absence is not proof that
				// the operation ended. Keep the reservation and retry below.
			} else if current.Status == StateQueued || current.Status == StateDispatching {
				var retried Record
				var retryErr error
				if current.Status == StateQueued {
					retried, retryErr = s.dispatchAgent(projectionCtx, sandboxRecord, current, time.Duration(current.TimeoutSeconds)*time.Second)
				} else {
					retried, retryErr = s.submitAgentExecution(projectionCtx, sandboxRecord, current, time.Duration(current.TimeoutSeconds)*time.Second)
				}
				projectionCancel()
				if retryErr == nil {
					record = retried
					continue
				}
				// submitAgentExecution persists a terminal state only for a proven
				// operation-level rejection. Accepted and unknown delivery errors
				// leave the durable intent non-terminal, so this monitor remains its
				// owner and retries inspection/subscription with normal backoff.
				confirmCtx, confirmCancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
				current, loadErr = s.repository.ExecutionByID(confirmCtx, record.ID)
				confirmCancel()
				if loadErr == nil {
					record = current
					if current.Status.Terminal() {
						return
					}
				}
				s.logger.Warn("execution redispatch outcome remains uncertain; retaining ownership", "execution_id", record.ID, "error", retryErr)
				// Fall through to the bounded reconnect backoff below.
			} else {
				if current.Status.Terminal() {
					projectionCancel()
					return
				}
				now := s.now().UTC()
				updated, updateErr := s.updateExecution(projectionCtx, current.ID, current.Status, StateLost, lostSourceFields("dispatch_not_accepted", "runtime did not accept the durable execution intent", now))
				if updateErr == nil && updated {
					projectionCancel()
					return
				}
				projectionCancel()
				s.logger.Warn("execution absence could not be projected durably; retaining ownership", "execution_id", record.ID, "error", updateErr, "updated", updated)
				// A failed/CAS-lost projection does not establish a terminal
				// result. The next subscription and repository read resolve the
				// concurrent state while this monitor remains the sole owner.
			}
		}
		s.logger.Warn("execution monitor detached; retrying durable subscription", "execution_id", record.ID, "after_cursor", after, "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 4*time.Second {
			backoff *= 2
		}
	}
}

type agentExecutionListResponse struct {
	appRuntime.AgentMessage
	Executions []agentExecution `json:"executions"`
}

func (r *agentExecutionListResponse) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }
func (s *Service) refreshAgentActivity(ctx context.Context, sandboxRecord session.Record) error {
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return nil
	}
	var response agentExecutionListResponse
	expected := sandboxRecord.RuntimeIdentity()
	if err := appRuntime.CallAgent(ctx, agentRuntime, expected, map[string]any{"type": "execution.list", "request_id": appRuntime.NewRequestID("execution-list"), "runtime_incarnation": sandboxRecord.RuntimeIncarnation}, &response); err != nil {
		return err
	}
	active := 0
	var observation *appRuntime.ExecutionObservation
	for _, execution := range response.Executions {
		if !execution.Status.Terminal() {
			active++
			if execution.Observation != nil && (observation == nil || execution.Observation.State == "no_recent_progress" || execution.Observation.State == "termination_unconfirmed") {
				copy := *execution.Observation
				copy.ExecutionID = execution.ID
				observation = &copy
			}
			if execution.Status == StateCanceling {
				observation = &appRuntime.ExecutionObservation{ExecutionID: execution.ID, State: "termination_unconfirmed"}
			}
		}
	}
	if observation != nil {
		logical, err := s.logicalExecutionID(ctx, sandboxRecord.ID, observation.ExecutionID)
		if err != nil {
			return err
		}
		observation.ExecutionID = logical
	}
	return s.sessions.SetRuntimeExecutionObservation(ctx, sandboxRecord, active, observation)
}

func (s *Service) monitorAgentConnection(ctx context.Context, sandboxRecord session.Record, record Record, after *uint64) (bool, error) {
	runtime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return false, ErrUnsupportedRuntime
	}
	bridge, err := runtime.OpenAgent(ctx, sandboxRecord.RuntimeIdentity())
	if err != nil {
		return false, err
	}
	defer bridge.Close()
	hub := s.fanout(record.ID)
	if hub != nil {
		defer func() {
			failure := err
			var permanent *StreamError
			if !errors.As(err, &permanent) || permanent.Retryable {
				failure = streamError("source_unavailable", record, true)
			}
			hub.disconnect(failure)
		}()
	}
	if record.RuntimeIncarnation == "" {
		record.RuntimeIncarnation = sandboxRecord.RuntimeIncarnation
	}
	terminal := false
	var previous *agentExecution
	err = readAgentStream(ctx, bridge, record, after, func(frame StreamFrame) error {
		if frame.State == nil || frame.Kind == "caught_up" {
			if hub != nil {
				hub.observe(frame, record.RuntimeIncarnation)
			}
			return nil
		}
		if frame.Kind == "state" && frame.remote.OutputPendingBytes == 0 && previous != nil && reflect.DeepEqual(*previous, *frame.remote) {
			if hub != nil {
				hub.observe(StreamFrame{Kind: "keepalive", Keepalive: &StreamKeepalive{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation}}, record.RuntimeIncarnation)
			}
			return nil
		}
		projectionCtx, cancel := context.WithTimeout(s.mutationCtx, 10*time.Second)
		defer cancel()
		remote := *frame.remote
		projected, err := s.applyAgentProjectionByID(projectionCtx, record.ID, remote)
		if err == nil {
			copyRemote := remote
			previous = &copyRemote
		}
		if err == nil && hub != nil {
			hub.observe(frame, record.RuntimeIncarnation)
		}
		if err == nil && s.outputBudget != nil && frame.Kind == "state" && !projected.OutputComplete && projected.OutputPendingBytes > 0 {
			if err := s.outputBudget.Ensure(ctx, sandboxRecord.OwnerID, sandboxRecord.ID); err != nil {
				s.logger.WarnContext(ctx, "execution_output_allocation_pending", "session_id", sandboxRecord.ID)
			}
		}
		terminal = err == nil && projected.Status.Terminal() && frame.Kind == "terminal"
		if terminal {
			s.logger.InfoContext(ctx, "execution_terminal_projected", "execution_id", record.ID, "runtime_incarnation", remote.RuntimeIncarnation, "status", projected.Status, "finished_at", projected.FinishedAt, "output_complete", projected.OutputComplete, "output_incomplete", projected.OutputIncomplete)
		}
		return err
	})
	return terminal, err
}

func (s *Service) reserve(executionID, sessionID string, agentBacked bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reserveLocked(executionID, sessionID, agentBacked)
}

// A full Create may check the outcomes being written by holders of its slots.
// Re-enter admission after those reads so neither a competing Create nor a
// retry of the same logical execution can be counted against stale limits.
func (s *Service) reserveForCreate(ctx context.Context, executionID, sessionID string) (bool, error) {
	s.mu.Lock()
	acquired, err := s.reserveLocked(executionID, sessionID, true)
	var completions []*providerCompletion
	if err == ErrCapacity && !s.recovering {
		sessionFull := s.outstandingBySession[sessionID] >= s.maxConcurrent
		// Reconstructed reservations can leave the Manager over its global
		// limit even after the request's own session frees a slot.
		globalOverLimit := s.outstanding > s.maxConcurrent
		for id, completion := range s.providerCompletions {
			if !sessionFull || globalOverLimit || s.reservations[id] == sessionID {
				completions = append(completions, completion)
			}
		}
	}
	s.mu.Unlock()
	if len(completions) == 0 {
		return acquired, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, providerCompletionCheckTimeout)
	defer cancel()
	for _, completion := range completions {
		if checkCtx.Err() != nil {
			break
		}
		s.checkProviderCompletion(checkCtx, completion)
		if err := ctx.Err(); err != nil {
			return false, err
		}
		s.mu.Lock()
		acquired, err = s.reserveLocked(executionID, sessionID, true)
		stillFull := err == ErrCapacity && !s.recovering
		s.mu.Unlock()
		if !stillFull {
			return acquired, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return acquired, err
}

func (s *Service) reserveLocked(executionID, sessionID string, agentBacked bool) (bool, error) {
	if s.reservations == nil {
		s.reservations = map[string]string{}
	}
	if _, exists := s.reservations[executionID]; exists {
		return false, nil
	}
	if s.stopping {
		return false, ErrShuttingDown
	}
	if s.recovering {
		return false, ErrCapacity
	}
	s.pruneCompletedLocked(s.currentTime())
	limit := s.maxOutstanding
	perSession := 1
	if agentBacked {
		limit = s.maxConcurrent
		perSession = s.maxConcurrent
	}
	if s.outstanding >= limit || s.outstandingBySession[sessionID] >= perSession {
		return false, ErrCapacity
	}
	s.outstanding++
	s.outstandingBySession[sessionID]++
	s.reservations[executionID] = sessionID
	return true, nil
}

func (s *Service) releaseReservation(executionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseReservationLocked(executionID)
}

func (s *Service) releaseReservationLocked(executionID string) {
	sessionID, exists := s.reservations[executionID]
	if !exists {
		return
	}
	delete(s.reservations, executionID)
	delete(s.providerCompletions, executionID)
	s.logger.Info("execution_foreground_capacity_released", "execution_id", executionID)
	if s.outstanding > 0 {
		s.outstanding--
	}
	if s.outstandingBySession[sessionID] <= 1 {
		delete(s.outstandingBySession, sessionID)
	} else {
		s.outstandingBySession[sessionID]--
	}
	s.wakeAdmissionHeldProvidersLocked()
}

// restoreReservation reconstructs actual runtime occupancy. It deliberately
// ignores the current admission limit: lowering a limit must not make already
// running work invisible or create capacity for additional jobs.
func (s *Service) restoreReservation(executionID, sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.restoreReservationLocked(executionID, sessionID)
}
func (s *Service) restoreReservationLocked(executionID, sessionID string) {
	if active := s.active[executionID]; active != nil && active.foregroundComplete {
		return
	}
	if !s.liveMonitorLocked(executionID) {
		if active := s.active[executionID]; active != nil {
			// A retained replay entry whose done channel is closed no longer owns
			// runtime capacity. A stale repository inventory must not resurrect it.
			return
		}
	}
	if s.reservations == nil {
		s.reservations = map[string]string{}
	}
	if _, exists := s.reservations[executionID]; exists {
		return
	}
	s.reservations[executionID] = sessionID
	s.outstanding++
	s.outstandingBySession[sessionID]++
}

func (s *Service) hasLiveMonitor(executionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveMonitorLocked(executionID)
}

func (s *Service) liveMonitorLocked(executionID string) bool {
	active := s.active[executionID]
	if active == nil {
		return false
	}
	select {
	case <-active.done:
		return false
	default:
		return true
	}
}

func sameRequest(record Record, request CreateRequest) bool {
	if (record.Agent == nil) != (request.Agent == nil) || (record.Agent != nil && *record.Agent != *request.Agent) {
		return false
	}
	if record.PolicyRevision != request.PolicyRevision || record.LiveInput != request.LiveInput || record.PeerKey != request.PeerKey || record.ExpectedIncarnation != request.ExpectedIncarnation {
		return false
	}
	if request.DeadlineAt != nil {
		if record.DeadlineAt == nil || !record.DeadlineAt.Equal(*request.DeadlineAt) {
			return false
		}
	} else if record.DeadlineAt != nil && record.TimeoutSeconds == 0 {
		return false
	}
	if request.AcceptedAt != nil && (record.AcceptedAt == nil || !record.AcceptedAt.Equal(*request.AcceptedAt)) {
		return false
	}
	timeoutSeconds := int64(0)
	if request.Timeout > 0 {
		timeoutSeconds = int64((request.Timeout + time.Second - 1) / time.Second)
	}
	if record.OwnerID != request.OwnerID || record.SessionID != request.SessionID || record.WorkingDir != request.WorkingDir || record.TimeoutSeconds != timeoutSeconds || len(record.Argv) != len(request.Argv) || len(record.Environment) != len(request.Environment) {
		return false
	}
	for index := range request.Argv {
		if record.Argv[index] != request.Argv[index] {
			return false
		}
	}
	if !equalStrings(record.Environment, request.Environment) {
		if record.ProcessProfileID == "" {
			return false
		}
		normalized, err := normalizeEnvironment(request.Environment)
		if err != nil || !equalStrings(record.Environment, normalized) {
			return false
		}
	}
	return true
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// Shutdown closes manager-side admission and detaches subscriptions. Agent
// processes keep running and are recovered by the next manager incarnation.
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
	createsDone := make(chan struct{})
	go func() {
		s.creating.Wait()
		close(createsDone)
	}()
	select {
	case <-createsDone:
	case <-ctx.Done():
		return fmt.Errorf("wait for execution creation: %w", ctx.Err())
	}
	s.mu.Lock()
	waits := make([]<-chan struct{}, 0, len(s.active))
	for _, active := range s.active {
		active.cancel()
		waits = append(waits, active.done)
	}
	s.mu.Unlock()
	for _, done := range waits {
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("wait for executions: %w", ctx.Err())
		}
	}
	return nil
}

func (s *Service) Reconcile(ctx context.Context) error {
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	if err := s.beginOperation(); err != nil {
		return err
	}
	defer s.creating.Done()
	ctx, releaseGuard := s.guardMutation(ctx)
	defer releaseGuard()
	// Until the first inventory of this process completes, the reservations
	// of work the previous process dispatched are not in memory, so admission
	// stays closed. A later pass only adds reservations that are missing and
	// does not close admission: a request that fits the capacity known in
	// memory is not refused because a pass happens to run.
	s.mu.Lock()
	s.recovering = !s.inventoried
	s.mu.Unlock()
	recoveryInventoryComplete := false
	defer func() {
		if !recoveryInventoryComplete {
			s.mu.Lock()
			s.recovering = false
			s.mu.Unlock()
		}
	}()
	records, err := s.repository.ListIncompleteExecutions(ctx)
	if err != nil {
		return fmt.Errorf("list incomplete executions: %w", err)
	}
	// Reconstruct every already-dispatched reservation before admitting queued
	// work. Repository ordering is deliberately not part of the capacity model.
	for _, record := range records {
		if record.Provider != nil {
			if err := s.inventoryProviderReservation(ctx, record.ID); err != nil {
				return err
			}
			continue
		}
		sandboxRecord, sessionErr := s.sessions.Get(ctx, record.OwnerID, record.SessionID)
		if record.Status != StateRetryWaiting && record.Status != StateQueued && sessionErr == nil && sandboxRecord.RuntimeProtocol == appRuntime.AgentProtocolV1 {
			s.restoreReservation(record.ID, record.SessionID)
		}
	}
	s.mu.Lock()
	s.recovering = false
	s.inventoried = true
	recoveryInventoryComplete = true
	s.mu.Unlock()
	var result error
	for _, record := range records {
		sandboxRecord, sessionErr := s.sessions.Get(ctx, record.OwnerID, record.SessionID)
		if record.Provider != nil {
			if sessionErr != nil {
				result = errors.Join(result, sessionErr)
			} else {
				result = errors.Join(result, s.reconcileProvider(ctx, sandboxRecord, record))
			}
			continue
		}
		if sessionErr == nil && sandboxRecord.PendingWorkspaceCleanup() {
			continue
		}
		if sessionErr == nil && genericExecutionRuntimeLost(sandboxRecord) {
			_, updateErr := s.persistGenericRuntimeLoss(ctx, record)
			result = errors.Join(result, updateErr)
			continue
		}
		if sessionErr == nil && sandboxRecord.Status == session.StateIncompatible {
			continue
		}
		if sessionErr == nil && sandboxRecord.RuntimeProtocol == appRuntime.AgentProtocolV1 {
			alreadyMonitored := s.hasLiveMonitor(record.ID)
			if alreadyMonitored && record.Status == StateRunning && record.RuntimeIncarnation == sandboxRecord.RuntimeIncarnation && s.monitorCurrent(record.ID, record.RuntimeIncarnation) {
				continue
			}
			reservedQueued := false
			if record.Status == StateQueued && !alreadyMonitored {
				acquired, reserveErr := s.reserve(record.ID, record.SessionID, true)
				if reserveErr != nil {
					continue
				}
				if !acquired {
					// Create or another recovery operation already owns this queued
					// intent. It alone may dispatch it and transfer the reservation
					// to a monitor.
					continue
				}
				reservedQueued = acquired
			}
			reconciled, reconcileErr := s.reconcileAgentExecution(ctx, sandboxRecord, record)
			if reconcileErr != nil {
				if record.Status == StateCanceling {
					result = errors.Join(result, reconcileErr)
				}
				s.logger.Warn("execution runtime unavailable during reconciliation", "execution_id", record.ID, "session_id", record.SessionID, "error", reconcileErr)
				if reservedQueued {
					s.releaseReservation(record.ID)
				} else if !alreadyMonitored && record.Status != StateQueued {
					s.startAgentMonitor(sandboxRecord, record)
				}
				continue
			}
			if !reconciled.Status.Terminal() && !alreadyMonitored {
				if !reservedQueued {
					s.restoreReservation(record.ID, record.SessionID)
				}
				s.startAgentMonitor(sandboxRecord, reconciled)
			} else if reconciled.Status.Terminal() {
				s.finishRecoveredAgentOwnership(record.ID, reconciled.Status == StateLost)
			}
			_ = s.refreshAgentActivity(ctx, sandboxRecord)
			continue
		}
		now := s.now().UTC()
		updated, updateErr := s.updateExecution(ctx, record.ID, record.Status, StateFailed, map[string]any{"failure": "manager restarted during execution", "finished_at": now, "exit_code": -1})
		if !updated && updateErr == nil {
			updateErr = errors.New("execution recovery was not persisted")
		}
		result = errors.Join(result, updateErr)
	}
	return result
}

func genericExecutionRuntimeLost(sandboxRecord session.Record) bool {
	return sandboxRecord.RetainedWorkspaceStopped() || sandboxRecord.Status == session.StateDeleted || (sandboxRecord.Status == session.StateFailed && !sandboxRecord.RuntimeReachable)
}

func (s *Service) persistGenericRuntimeLoss(ctx context.Context, record Record) (bool, error) {
	now := s.now().UTC()
	updated, updateErr := s.updateExecution(ctx, record.ID, record.Status, StateLost, lostSourceFields("container_stopped", "sandbox container is no longer running", now))
	if !updated && updateErr == nil {
		updateErr = errors.New("execution container-loss recovery was not persisted")
	}
	if updated {
		s.recordLoss(record, "container_stopped", now)
	}
	if updateErr == nil {
		s.finishAgentOwnership(record.ID)
	}
	return updated, updateErr
}

// RecoverSession restores durable execution ownership for one exact sandbox.
// Startup Reconcile establishes the global capacity barrier first; subsequent
// lifecycle observations use this scoped path and never scan other sessions.
func (s *Service) RecoverSession(ctx context.Context, sandboxRecord session.Record) error {
	if err := s.beginOperation(); err != nil {
		return err
	}
	defer s.creating.Done()
	if sandboxRecord.PendingWorkspaceCleanup() || (sandboxRecord.Status == session.StateIncompatible && !sandboxRecord.RetainedWorkspaceStopped()) {
		return nil
	}
	var records []Record
	var before time.Time
	var beforeID string
	for {
		page, err := s.repository.ListSessionExecutions(ctx, sandboxRecord.OwnerID, sandboxRecord.ID, before, beforeID, 200)
		if err != nil {
			return err
		}
		records = append(records, page...)
		if len(page) < 200 {
			break
		}
		last := page[len(page)-1]
		if last.CreatedAt.Equal(before) && last.ID == beforeID {
			return errors.New("execution recovery cursor did not advance")
		}
		before, beforeID = last.CreatedAt, last.ID
	}
	runtimeLost := genericExecutionRuntimeLost(sandboxRecord)
	// Positive proof that no process of the sandbox runs: what finished
	// executions left running is gone too. A recovery of the sandbox settles
	// it while this proof holds, so that no later runtime incarnation has to
	// release what it never ran.
	stopped := sandboxRecord.ProcessesStopped()
	var result error
	for _, record := range records {
		if record.Status.Terminal() {
			if stopped && record.ResourceState != "" && record.ResourceState != "drained" {
				result = errors.Join(result, s.drainStopped(ctx, record))
			}
			continue
		}
		if record.Provider != nil {
			providerErr := s.reconcileProvider(ctx, sandboxRecord, record)
			if providerErr == nil && stopped {
				if current, readErr := s.repository.ExecutionByID(ctx, record.ID); readErr != nil {
					providerErr = readErr
				} else if current.Status.Terminal() && current.ResourceState != "" && current.ResourceState != "drained" {
					providerErr = s.drainStopped(ctx, current)
				}
			}
			result = errors.Join(result, providerErr)
			continue
		}
		if sandboxRecord.Status == session.StateIncompatible && !runtimeLost {
			continue
		}
		if runtimeLost {
			updated, updateErr := s.persistGenericRuntimeLoss(ctx, record)
			result = errors.Join(result, updateErr)
			if updated && stopped {
				// What it left is released with the stop proof; a failure here
				// is repeated by the next recovery (a terminal record) and
				// keeps the sandbox's recovery from starting.
				result = errors.Join(result, s.drainLost(ctx, record.ID))
			}
			continue
		}
		alreadyMonitored := s.hasLiveMonitor(record.ID)
		if alreadyMonitored {
			// The live monitor is the sole owner of replay cursor advancement and
			// completion. A periodic lifecycle observation must not replace it or
			// cancel it based on a stale point-in-time inspection.
			continue
		}
		reservedQueued := false
		if record.Status == StateQueued && !alreadyMonitored {
			acquired, reserveErr := s.reserve(record.ID, record.SessionID, true)
			if reserveErr != nil {
				result = errors.Join(result, reserveErr)
				continue
			}
			if !acquired {
				continue
			}
			reservedQueued = true
		} else if !alreadyMonitored {
			s.restoreReservation(record.ID, record.SessionID)
		}
		reconciled, reconcileErr := s.reconcileAgentExecution(ctx, sandboxRecord, record)
		if reconcileErr != nil {
			if reservedQueued {
				s.releaseReservation(record.ID)
			} else if !alreadyMonitored {
				s.startAgentMonitor(sandboxRecord, record)
			}
			result = errors.Join(result, reconcileErr)
			continue
		}
		if reconciled.Status.Terminal() {
			s.finishRecoveredAgentOwnership(record.ID, reconciled.Status == StateLost)
		} else if !alreadyMonitored {
			s.startAgentMonitor(sandboxRecord, reconciled)
		}
	}
	if runtimeLost {
		// The controller has already durably established that this exact runtime
		// incarnation is gone. Agent state can no longer be an authoritative
		// source, so finish the activity projection from the durable execution
		// records instead of trying to contact the lost runtime. Preserve any
		// persistence error above so the controller retries before acknowledging
		// resource recovery.
		if result != nil || sandboxRecord.Status == session.StateDeleted {
			return result
		}
		return s.sessions.SetActiveExecutions(ctx, sandboxRecord.ID, 0)
	}
	if err := s.refreshAgentActivity(ctx, sandboxRecord); err != nil {
		result = errors.Join(result, err)
	}
	return result
}

// finishAgentOwnership separates durable output retention from ownership of
// runtime capacity. Completion and reservation release are one state change so
// recovery cannot restore capacity ownership between them.
func (s *Service) finishAgentOwnership(executionID string) {
	s.mu.Lock()
	active := s.active[executionID]
	if active != nil {
		active.cancel()
	}
	s.completeAgentOwnershipLocked(executionID, active)
	s.mu.Unlock()
}

// finishRecoveredAgentOwnership completes capacity reconstructed by recovery
// only when no live monitor acquired ownership while the runtime inspection
// was in flight. A monitor is the sole owner of replay delivery and closes its
// own done channel after the final page. Proven runtime loss is different: no
// further replay can arrive, so recovery must fence and finish that owner.
func (s *Service) finishRecoveredAgentOwnership(executionID string, runtimeLost bool) {
	s.mu.Lock()
	active := s.active[executionID]
	if active != nil && s.liveMonitorLocked(executionID) && !runtimeLost {
		s.mu.Unlock()
		return
	}
	if active != nil && runtimeLost {
		active.cancel()
	}
	s.completeAgentOwnershipLocked(executionID, active)
	s.mu.Unlock()
}

func (s *Service) completeAgentOwnershipLocked(executionID string, active *activeExecution) {
	if active != nil {
		s.markActiveDoneLocked(executionID, active)
	}
	s.releaseReservationLocked(executionID)
}

func (s *Service) markActiveDoneLocked(executionID string, active *activeExecution) {
	active.doneOnce.Do(func() {
		active.completedAt = s.currentTime()
		close(active.done)
		s.completed = append(s.completed, executionID)
		s.pruneCompletedLocked(s.currentTime())
	})
}

func (s *Service) reconcileAgentExecution(ctx context.Context, sandboxRecord session.Record, record Record) (Record, error) {
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return Record{}, errors.New("sandbox runtime agent is unavailable")
	}
	if record.RuntimeIncarnation != "" && record.RuntimeIncarnation != sandboxRecord.RuntimeIncarnation {
		now := s.now().UTC()
		updated, err := s.updateExecution(ctx, record.ID, record.Status, StateLost, lostSourceFields("runtime_lost", "sandbox runtime incarnation changed", now))
		if err != nil || !updated {
			return Record{}, errors.Join(errors.New("persist lost execution"), err)
		}
		s.recordLoss(record, "runtime_lost", now)
		return s.repository.ExecutionByID(ctx, record.ID)
	}
	expected := sandboxRecord.RuntimeIdentity()
	request := map[string]any{"type": "execution.inspect", "request_id": appRuntime.NewRequestID("execution-inspect"), "runtime_incarnation": sandboxRecord.RuntimeIncarnation, "execution_id": record.ID}
	var response agentExecutionResponse
	err := appRuntime.CallAgent(ctx, agentRuntime, expected, request, &response)
	if appRuntime.IsAgentError(err, "execution_not_found") {
		if record.Status == StateQueued {
			return s.dispatchAgent(ctx, sandboxRecord, record, time.Duration(record.TimeoutSeconds)*time.Second)
		}
		if record.Status == StateDispatching {
			if record.RuntimeIncarnation == "" {
				now := s.now().UTC()
				updated, updateErr := s.updateExecution(ctx, record.ID, StateDispatching, StateLost, lostSourceFields("dispatch_outcome_unknown", "dispatch did not record its target runtime", now))
				if updateErr != nil || !updated {
					return Record{}, errors.Join(errors.New("persist lost execution"), updateErr)
				}
				return s.repository.ExecutionByID(ctx, record.ID)
			}
			// The previous start delivery was ambiguous. Re-submit the immutable
			// ID and fingerprint; the agent either starts it once or returns its
			// durable tombstone.
			return s.submitAgentExecution(ctx, sandboxRecord, record, time.Duration(record.TimeoutSeconds)*time.Second)
		}
		if record.Status == StateCanceling {
			now := s.now().UTC()
			updated, updateErr := s.updateExecution(ctx, record.ID, StateCanceling, StateCanceled, map[string]any{"reason": "canceled_before_dispatch", "finished_at": now, "output_complete": true})
			if updateErr != nil || !updated {
				return Record{}, errors.Join(errors.New("persist undispatched cancellation"), updateErr)
			}
			return s.repository.ExecutionByID(ctx, record.ID)
		}
		now := s.now().UTC()
		updated, updateErr := s.updateExecution(ctx, record.ID, record.Status, StateLost, lostSourceFields("dispatch_outcome_unknown", "runtime has no record of dispatched execution", now))
		if updateErr != nil || !updated {
			return Record{}, errors.Join(errors.New("persist lost execution"), updateErr)
		}
		return s.repository.ExecutionByID(ctx, record.ID)
	}
	if err != nil {
		return Record{}, err
	}
	if record.Status == StateCanceling && !response.Execution.Status.Terminal() {
		return s.cancelAgent(ctx, sandboxRecord, record)
	}
	return s.applyAgentProjection(ctx, record, response.Execution)
}

// LookupByIdempotencyKey returns the owner's execution of a sandbox that a
// create with key made, whatever request it was made for. It is internal
// to V1 conversations, which resolve their own unconfirmed starts with it;
// /v1/executions does not offer it.
func (s *Service) LookupByIdempotencyKey(ctx context.Context, ownerID, sessionID, key string) (Record, error) {
	record, err := s.repository.ExecutionByIdempotencyKey(ctx, sessionID, strings.TrimSpace(key))
	if errors.Is(err, ErrNotFound) || (err == nil && record.OwnerID != ownerID) {
		return Record{}, ErrNotFound
	}
	return record, err
}

// Lookup is Get for a consumer that must tell a missing execution from an
// unreadable store (a conversation deciding whether its process is gone):
// ErrNotFound only when the repository holds no such execution of the
// owner; any other failure is returned as it is. Get keeps its own answers.
func (s *Service) Lookup(ctx context.Context, ownerID, id string) (Record, error) {
	record, err := s.repository.ExecutionByID(ctx, id)
	if errors.Is(err, ErrNotFound) || (err == nil && record.OwnerID != ownerID) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}
	if refreshed, err := s.Get(ctx, ownerID, id); err == nil {
		return refreshed, nil
	}
	return record, nil // it exists; the refresh can be retried
}

func (s *Service) Get(ctx context.Context, ownerID, id string) (Record, error) {
	record, err := s.repository.ExecutionByID(ctx, id)
	if err != nil || record.OwnerID != ownerID {
		return Record{}, ErrNotFound
	}
	if record.Provider != nil {
		return s.refreshProviderResources(ctx, record)
	}
	if record.Status.Terminal() && !outputNeverStarted(record) && (record.RuntimeIncarnation != "" || !record.OutputComplete) {
		// A completed command has no permanent manager task just to watch its
		// retained group. Reads refresh output/drain metadata from the fenced
		// runtime, including after a manager restart. Its durable root outcome
		// remains readable when the source or metadata store is unavailable.
		observationCtx, cancel := context.WithTimeout(ctx, outputCompletionInterval)
		defer cancel()
		sandbox, loadErr := s.sessions.Get(observationCtx, ownerID, record.SessionID)
		if errors.Is(loadErr, session.ErrNotFound) || (loadErr == nil && outputSourceLost(record, sandbox)) {
			return s.persistUnavailableOutput(observationCtx, record, "output_source_lost")
		}
		agentRuntime, supported := s.runtime.(appRuntime.AgentRuntime)
		if loadErr == nil && supported && sandbox.RuntimeIncarnation == record.RuntimeIncarnation && (!record.OutputComplete || (record.ResourceState != "" && record.ResourceState != "drained")) {
			var response agentExecutionResponse
			request := map[string]any{"type": "execution.inspect", "request_id": appRuntime.NewRequestID("execution-inspect"), "runtime_incarnation": record.RuntimeIncarnation, "execution_id": id}
			inspectErr := appRuntime.CallAgent(observationCtx, agentRuntime, sandbox.RuntimeIdentity(), request, &response)
			if appRuntime.IsAgentError(inspectErr, "execution_not_found") {
				return s.persistUnavailableOutput(observationCtx, record, "execution_not_found")
			}
			if inspectErr == nil && response.Execution.ID == id && response.Execution.RuntimeIncarnation == record.RuntimeIncarnation {
				if projected, err := s.applyAgentProjectionByID(observationCtx, id, response.Execution); err == nil {
					return projected, nil
				}
			}
		}
	}
	return record, nil
}

func (s *Service) Cancel(ctx context.Context, ownerID, id string) error {
	return s.CancelFor(ctx, ownerID, id, CancelUserRequested)
}

// CancelFor cancels an execution and records why: the reason reaches the
// stop and cancel events of the manager and the runtime.
func (s *Service) CancelFor(ctx context.Context, ownerID, id string, reason CancelReason) error {
	if !reason.Valid() {
		return ErrInvalidInput
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if record.Provider != nil {
		return s.cancelProvider(ctx, record)
	}
	sandboxRecord, sessionErr := s.sessions.Get(ctx, ownerID, record.SessionID)
	if sessionErr == nil && sandboxRecord.Status == session.StateIncompatible {
		return ErrUnsupportedRuntime
	}
	if sessionErr == nil && sandboxRecord.RuntimeProtocol == appRuntime.AgentProtocolV1 {
		if record.Status.Terminal() {
			return nil
		}
		now := s.now().UTC()
		if record.Status != StateCanceling {
			updated, updateErr := s.updateExecution(ctx, record.ID, record.Status, StateCanceling, map[string]any{"cancel_requested_at": now, "cancel_reason": string(reason)})
			if updateErr != nil || !updated {
				return errors.Join(errors.New("persist execution cancellation"), updateErr)
			}
			record.Status, record.CancelReason = StateCanceling, reason
			s.audit.Record(observability.Event{Action: "execution_stop_requested", SandboxID: record.SessionID, ResourceType: "execution", ResourceID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, OccurredAt: now, Reason: string(reason), Outcome: "persisted", Liveness: &observability.LivenessEvidence{Authority: "execution_service", DeadlineAt: record.DeadlineAt}})
		}
		_, applyErr := s.cancelAgent(ctx, sandboxRecord, record)
		if applyErr != nil {
			s.requestRecovery()
		}
		return applyErr
	}
	return ErrUnsupportedRuntime
}

// drainLost drains an execution just recorded lost in a stopped sandbox.
func (s *Service) drainLost(ctx context.Context, id string) error {
	lost, err := s.repository.ExecutionByID(ctx, id)
	if err != nil || lost.ResourceState == "" || lost.ResourceState == "drained" {
		return err
	}
	return s.drainStopped(ctx, lost)
}

// drainStopped records that what a finished execution left running is gone:
// its sandbox's container is confirmed stopped or deleted.
func (s *Service) drainStopped(ctx context.Context, record Record) error {
	updated, err := s.updateExecution(ctx, record.ID, record.Status, record.Status, map[string]any{"resource_state": "drained", "resource_ended_at": s.now().UTC()})
	if err == nil && !updated {
		current, readErr := s.repository.ExecutionByID(ctx, record.ID)
		if readErr != nil {
			return readErr
		}
		if current.ResourceState != "drained" {
			return errors.New("execution resource drain was not persisted")
		}
	}
	return err
}

// ReleaseResources asks the runtime to stop what a finished execution's
// process left running (resource_state retained, stopping or unknown): the
// execution's supervisor stops its process group. It is internal to V1
// conversations, which own the processes of their participants until
// these are drained; /v1/executions does not offer it, and a
// cancellation of an execution does not include it. It answers nil when
// nothing is left to release.
func (s *Service) ReleaseResources(ctx context.Context, ownerID, id string) error {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if !record.Status.Terminal() || record.ResourceState == "" || record.ResourceState == "drained" || record.Provider != nil {
		return nil
	}
	sandboxRecord, err := s.sessions.Get(ctx, ownerID, record.SessionID)
	if err != nil {
		return err
	}
	if sandboxRecord.ProcessesStopped() {
		// The sandbox's container is confirmed stopped or deleted: nothing
		// of the execution runs any more.
		_, err := s.updateExecution(ctx, record.ID, record.Status, record.Status, map[string]any{"resource_state": "drained", "resource_ended_at": s.now().UTC()})
		return err
	}
	if record.RuntimeIncarnation == "" || record.RuntimeIncarnation != sandboxRecord.RuntimeIncarnation {
		// Another runtime incarnation cannot stop what the one that ran the
		// execution left (it keeps it as an unknown owner until the
		// container is cleaned up), and it is never asked to: the resources
		// stay owned. Unreachable is no proof either.
		return ErrResourcesUnconfirmed
	}
	if sandboxRecord.RuntimeProtocol != appRuntime.AgentProtocolV1 {
		return ErrUnsupportedRuntime
	}
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return ErrUnsupportedRuntime
	}
	request := map[string]any{"type": "execution.cancel", "request_id": appRuntime.NewRequestID("execution-release"), "runtime_incarnation": record.RuntimeIncarnation,
		"execution_id": record.ID, "operation_id": "release-" + record.ID, "reason": string(record.CancelReason.orDefault()), "release_resources": true}
	var response agentExecutionResponse
	if err := appRuntime.CallAgent(ctx, agentRuntime, sandboxRecord.RuntimeIdentity(), request, &response); err != nil {
		return err
	}
	if response.Execution.ID != record.ID || response.Execution.RuntimeIncarnation != record.RuntimeIncarnation {
		return errors.New("runtime answered the release for a different execution or incarnation")
	}
	_, err = s.applyAgentProjection(ctx, record, response.Execution)
	return err
}

func (s *Service) cancelAgent(ctx context.Context, sandboxRecord session.Record, record Record) (Record, error) {
	agentRuntime, ok := s.runtime.(appRuntime.AgentRuntime)
	if !ok {
		return Record{}, ErrUnsupportedRuntime
	}
	expected := sandboxRecord.RuntimeIdentity()
	request := map[string]any{"type": "execution.cancel", "request_id": appRuntime.NewRequestID("execution-cancel"), "runtime_incarnation": sandboxRecord.RuntimeIncarnation, "execution_id": record.ID, "operation_id": "cancel-" + record.ID,
		"reason": string(record.CancelReason.orDefault())}
	var response agentExecutionResponse
	if err := appRuntime.CallAgent(ctx, agentRuntime, expected, request, &response); err != nil {
		return Record{}, err
	}
	return s.applyAgentProjection(ctx, record, response.Execution)
}

type Page struct {
	Executions []Record `json:"executions"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

type listCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

func (s *Service) List(ctx context.Context, ownerID, sessionID, cursor string, limit int) (Page, error) {
	if _, err := s.sessions.Get(ctx, ownerID, sessionID); err != nil {
		return Page{}, ErrNotFound
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 100 {
		return Page{}, ErrInvalidInput
	}
	var before listCursor
	if cursor != "" {
		encoded, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || json.Unmarshal(encoded, &before) != nil || before.CreatedAt.IsZero() || before.ID == "" {
			return Page{}, ErrInvalidInput
		}
	}
	records, err := s.repository.ListSessionExecutions(ctx, ownerID, sessionID, before.CreatedAt, before.ID, limit+1)
	if err != nil {
		return Page{}, err
	}
	page := Page{Executions: records}
	if len(records) > limit {
		page.Executions = records[:limit]
		last := page.Executions[len(page.Executions)-1]
		encoded, marshalErr := json.Marshal(listCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		if marshalErr != nil {
			return Page{}, marshalErr
		}
		page.NextCursor = base64.RawURLEncoding.EncodeToString(encoded)
	}
	if page.Executions == nil {
		page.Executions = []Record{}
	}
	return page, nil
}

// Completed entries fence stale lifecycle reconciliation; they contain no output.
func (s *Service) evictCompletedLocked(id string) { delete(s.active, id) }

func (s *Service) pruneCompletedLocked(now time.Time) {
	kept := s.completed[:0]
	for _, id := range s.completed {
		active := s.active[id]
		if active == nil {
			continue
		}
		if !active.completedAt.IsZero() && !now.Before(active.completedAt.Add(completedRetention)) {
			s.evictCompletedLocked(id)
			continue
		}
		kept = append(kept, id)
	}
	for len(kept) > s.maxRetained {
		s.evictCompletedLocked(kept[0])
		kept = kept[1:]
	}
	s.completed = kept
}

func (s *Service) currentTime() time.Time {
	if s.now == nil {
		return time.Now().UTC()
	}
	return s.now().UTC()
}

func normalizeEnvironment(values []string) ([]string, error) {
	normalized, ok := appRuntime.NormalizeUserEnvironment(values)
	if !ok {
		return nil, ErrInvalidInput
	}
	return normalized, nil
}

func validateRequest(request CreateRequest) error {
	if request.OwnerID == "" || request.SessionID == "" || strings.TrimSpace(request.IdempotencyKey) == "" || len(request.IdempotencyKey) > 256 || len(request.Argv) == 0 || len(request.Argv) > 128 {
		return ErrInvalidInput
	}
	maxArgBytes := 16 << 10
	if request.DeadlineAt != nil && request.Agent != nil && request.Agent.Launcher == PairLauncher && request.LiveInput {
		// A bounded Conversation launch may carry trusted instructions.
		maxArgBytes = 32 << 10
	}
	for _, arg := range request.Argv {
		if len(arg) > maxArgBytes || strings.ContainsRune(arg, 0) {
			return ErrInvalidInput
		}
	}
	if request.WorkingDir != "/workspace/repo" && !strings.HasPrefix(request.WorkingDir, "/workspace/repo/") {
		return ErrInvalidInput
	}
	return nil
}

func randomID() (string, error) {
	raw := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
