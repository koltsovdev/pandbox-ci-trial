package conversation

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Sandboxes is the subset of the session service a pair needs.
type Sandboxes interface {
	Create(context.Context, session.CreateRequest) (session.Record, error)
	Get(context.Context, string, string) (session.Record, error)
	// List returns the owner's sandboxes that are not deleted. The
	// messenger uses this list to discover and address sandboxes.
	List(ctx context.Context, ownerID string) ([]session.Record, error)
}

// Executions is the subset of the execution service a pair needs.
type Executions interface {
	Create(context.Context, execution.CreateRequest) (execution.Record, error)
	Get(context.Context, string, string) (execution.Record, error)
	// Lookup answers ErrNotFound only for an execution that does not exist.
	Lookup(context.Context, string, string) (execution.Record, error)
	CancelFor(context.Context, string, string, execution.CancelReason) error
	// ReleaseResources asks the runtime to stop what a finished execution
	// left running (resource_state not drained).
	ReleaseResources(context.Context, string, string) error
	// LookupByIdempotencyKey finds the execution a create with the key made
	// in a sandbox, whatever request it was made for.
	LookupByIdempotencyKey(ctx context.Context, ownerID, sessionID, key string) (execution.Record, error)
	Input(context.Context, string, string, []byte) error
	// InputOnce writes sequenced input at most once per sequence
	// (execution.Service.InputOnce); written: this call wrote it.
	InputOnce(ctx context.Context, ownerID, id string, seq int64, data []byte) (written bool, err error)
	ReplyPeer(context.Context, string, string, string, execution.PeerDecision) (bool, error)
	// RuntimeHas asks the sandbox's runtime agent for an optional
	// capability; an error when it could not be asked.
	RuntimeHas(ctx context.Context, ownerID, sessionID, capability string) (bool, error)
	Stream(context.Context, string, string, uint64, func(execution.StreamFrame) error) error
	// List pages through the executions of a sandbox (an adoption checks
	// that none of its agent executions runs).
	List(ctx context.Context, ownerID, sessionID, cursor string, limit int) (execution.Page, error)
}

const (
	provisioningTimeout = 30 * time.Minute
	provisioningPoll    = 2 * time.Second
	// housekeepingPeriod limits idle-stop delay to 5 seconds.
	housekeepingPeriod = 5 * time.Second
	restartWindow      = 10 * time.Minute
	restartBudget      = 3
	maxUserInputChars  = 100_000
	// saveTimeout bounds one pair state read-back and write.
	saveTimeout = 10 * time.Second
	// cancelTimeout bounds one execution cancellation and its check.
	cancelTimeout = 15 * time.Second
	// Startup recovery retries back off from recoveryRetryMin to recoveryRetryMax.
	recoveryRetryMin       = time.Second
	recoveryRetryMax       = 30 * time.Second
	recoveryAttemptTimeout = 30 * time.Second
)

type CreateRequest struct {
	OwnerID, IdempotencyKey string
	ProfileID               string
	ProfileRevision         int64
	ReleaseID, RepositoryID string
	TaskDescription         string
	AgentFullAccess         bool
	CreationOrigin          session.CreationOrigin
	// A response preference is not part of the conversation or its identity.
	RespondAsync bool `json:"-"`
	// Primary is required; Peer is set only for a pair (two participants).
	Primary AgentSpec
	Peer    *AgentSpec
	// SessionID adopts this existing sandbox instead of creating one; each
	// participant then resumes its native conversation (adopt.go).
	SessionID                 string
	PrimaryNative, PeerNative string

	ServiceControlled bool
	// Messenger enables messaging between sandboxes and is stored on the new
	// sandbox. When SessionID is set, adoption uses the existing sandbox's setting.
	Messenger        bool
	MessengerScope   string
	MattermostOrigin *MattermostOrigin `json:"-"`
	// AskQuestions lets the primary of a new sandbox put questions to the
	// user. It never changes after the create.
	AskQuestions bool
}

// specs lists the requested participants, primary first.
func (r CreateRequest) specs() []AgentSpec {
	if r.Peer == nil {
		return []AgentSpec{r.Primary}
	}
	return []AgentSpec{r.Primary, *r.Peer}
}

type Service struct {
	deletionPauses sync.Map // session ID to deletion operation ID
	repository     Repository
	sandboxes      Sandboxes
	executions     Executions
	chatFiles      chatFileStore
	chatFileTarget ChatFileTarget
	chatFileSlots  chan struct{}
	checkAnswer    AnswerCheck
	questions      QuestionStore          // nil: no questions
	mergeWatches   map[string]*mergeWatch // one independent watch per host
	mergeDecisions runningDecisions
	logger         *slog.Logger
	now            func() time.Time
	audit          *messengerAudit

	ctx     context.Context
	cancel  context.CancelFunc
	mu      sync.Mutex
	runners map[string]*runner
	// finished pairs ended under this service; a replayed create holding an
	// older snapshot must not adopt them again.
	finished map[string]struct{}
	waiters  map[string]map[chan struct{}]struct{}
	wg       sync.WaitGroup
	// recovered: open pairs were listed and adopted (Start succeeded).
	recovered atomic.Bool
	// history keeps the stored history within its limit (history.go).
	history       HistoryKeeper
	recoveryRetry time.Duration
	// outboxLimit bounds the unsent events of one conversation (bytes).
	outboxLimit int
	// documentLimit and stopReserve bound one conversation document and
	// the room kept for a stop (size.go); tests lower them.
	documentLimit, stopReserve int
	// links caches stored subagent links (links.go).
	links *linkCache
	// fence serializes a conversation's claim of a sandbox with its close.
	// Tests can omit the fence.
	fence SessionFence

	conversationChanged func(ownerID, sessionID string)
	// conversationActivity reports a stored save that changed only the
	// conversation's activity.
	conversationActivity func(ownerID, sessionID string)
	readMoved            func(ownerID, sessionID string)
	subscriptionReport   func(SubscriptionReport)
}

func NewService(repository Repository, sandboxes Sandboxes, executions Executions, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{repository: repository, sandboxes: sandboxes, executions: executions, chatFileSlots: make(chan struct{}, chatFileReadSlots), logger: logger, now: time.Now, recoveryRetry: recoveryRetryMin,
		outboxLimit: outboxLimit, documentLimit: documentLimit, stopReserve: stopReserve, links: newLinkCache(linkCacheSize), ctx: ctx, cancel: cancel, runners: map[string]*runner{}, finished: map[string]struct{}{}, waiters: map[string]map[chan struct{}]struct{}{}}
}

// Start re-adopts every open pair after a Manager restart. Live processes
// keep running in their sandboxes; only in-memory queues are lost.
func (s *Service) Start(ctx context.Context) error {
	pairs, err := s.repository.ListOpenConversations(ctx)
	if err != nil {
		return err
	}
	for _, p := range pairs {
		s.adopt(p, true)
	}
	s.recovered.Store(true)
	// Every runner exists now: the sends to other sandboxes a restart left
	// bound and without an outcome are handed over again.
	for _, p := range pairs {
		if r := s.runner(p.ID); r != nil && len(p.OutsideSends) > 0 {
			r.post(ctx, r.replayOutside)
		}
	}
	return nil
}

// Recover runs Start and, when the store does not answer, keeps retrying in
// the background until it does or the service closes. Until then pair
// commands without a runner answer ErrRecovering.
func (s *Service) Recover(ctx context.Context) error {
	err := s.Start(ctx)
	if err != nil {
		s.wg.Add(1)
		go s.retryStart()
	}
	return err
}

func (s *Service) retryStart() {
	defer s.wg.Done()
	delay := s.recoveryRetry
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		ctx, cancel := context.WithTimeout(s.ctx, recoveryAttemptTimeout)
		err := s.Start(ctx)
		cancel()
		if err == nil {
			s.logger.Info("pair recovery completed after a retry")
			return
		}
		s.logger.Warn("pair recovery failed; retrying", "error", err, "retry_in", delay)
		delay = min(delay*2, recoveryRetryMax)
	}
}

func (s *Service) Close() {
	s.cancel()
	s.wg.Wait()
}

func (spec AgentSpec) selection() session.AgentSelection {
	return session.AgentSelection{Kind: spec.Kind, Model: spec.Model, Effort: spec.Effort}
}

// ServiceTierFast is the only Codex service tier V1 offers.
const ServiceTierFast = "fast"

// ErrUnsupportedServiceTier: a service tier for an agent without one (Claude)
// or a tier V1 does not offer.
var ErrUnsupportedServiceTier = errors.New("service tier is unsupported for this agent")

// validSpecs shape-checks the participants. It is enough to replay an
// accepted create: a conversation keeps its selection after V1 retires its
// model or effort.
func validSpecs(request CreateRequest) error {
	for _, spec := range request.specs() {
		if !spec.selection().Valid() {
			return ErrInvalidInput
		}
	}
	return nil
}

// offeredSpecs checks the participants of a new conversation against the V1
// catalog before any side effect. A shape error is ErrInvalidInput; a model or
// effort outside the catalog is a *session.UnsupportedSelectionError naming
// it; a service tier the agent does not have is ErrUnsupportedServiceTier.
func offeredSpecs(request CreateRequest) error {
	for _, spec := range request.specs() {
		if err := spec.selection().Offered(); errors.Is(err, session.ErrInvalidInput) {
			return ErrInvalidInput
		} else if err != nil {
			return err
		}
		if spec.ServiceTier != "" && (spec.Kind != agents.Codex || spec.ServiceTier != ServiceTierFast) {
			return ErrUnsupportedServiceTier
		}
	}
	return nil
}

// createFingerprint keeps the encoding of the pair create (two participants,
// no service tier) byte for byte, so a create accepted before the engine
// became the conversation engine replays to the same conversation.
func createFingerprint(r CreateRequest) string {
	peer := AgentSpec{}
	if r.Peer != nil {
		peer = *r.Peer
	}
	encoded, _ := json.Marshal(struct {
		ProfileID, ReleaseID, RepositoryID, TaskDescription string
		ProfileRevision                                     int64
		AgentFullAccess                                     bool
		Primary, Peer                                       AgentSpec
		SessionID, PrimaryNative, PeerNative                string `json:",omitempty"`
		// Absent when off: a create without the messenger keeps the
		// fingerprint computed by older releases.
		Messenger      bool   `json:",omitempty"`
		MessengerScope string `json:"messenger_scope,omitempty"`

		ServiceControlled bool `json:"service_controlled,omitempty"`
		AskQuestions      bool `json:"ask_questions,omitempty"`
	}{r.ProfileID, r.ReleaseID, r.RepositoryID, r.TaskDescription, r.ProfileRevision, r.AgentFullAccess, r.Primary, peer, r.SessionID, r.PrimaryNative, r.PeerNative, r.Messenger, r.MessengerScope, r.ServiceControlled, r.AskQuestions})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// sandboxCapabilities lists each agent provider once, plus access to the
// repository's own source when a repository is requested, as session admission
// requires. An invalid repository ID adds nothing; admission then refuses it.
func sandboxCapabilities(request CreateRequest) []string {
	capabilities := []string{}
	for _, spec := range request.specs() {
		agent, _ := agents.Lookup(spec.Kind)
		if !slices.Contains(capabilities, agent.Capability) {
			capabilities = append(capabilities, agent.Capability)
		}
	}
	if id := strings.TrimSpace(request.RepositoryID); id != "" {
		if source, err := repositories.SourceOf(id); err == nil {
			capabilities = append(capabilities, source)
		}
	}
	return capabilities
}

// SetConversationChangeNotifier configures list invalidation before recovery.
func (s *Service) SetConversationChangeNotifier(changed func(ownerID, sessionID string)) {
	s.conversationChanged = changed
}

// SetConversationActivityNotifier configures the activity-only report before
// recovery. It does not invalidate the conversation list.
func (s *Service) SetConversationActivityNotifier(changed func(ownerID, sessionID string)) {
	s.conversationActivity = changed
}

// SetReadNotifier configures, before recovery, who is told that the owner has
// read a conversation further. Unlike activity, it is shown at once.
func (s *Service) SetReadNotifier(moved func(ownerID, sessionID string)) {
	s.readMoved = moved
}

// SetSubscriptionReporter configures where the subscription usage reported by
// live processes goes, before recovery. The reporter must not block.
func (s *Service) SetSubscriptionReporter(report func(SubscriptionReport)) {
	s.subscriptionReport = report
}

func (s *Service) notifyConversationActivity(p Conversation) {
	if s.conversationActivity != nil {
		s.conversationActivity(p.OwnerID, p.SessionID)
	}
}

func (s *Service) notifyConversationChanged(p Conversation) {
	if s.conversationChanged != nil {
		s.conversationChanged(p.OwnerID, p.SessionID)
	}
}

func (s *Service) Create(ctx context.Context, request CreateRequest) (Conversation, error) {
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if request.MessengerScope != "" {
		request.RepositoryID = strings.TrimSpace(request.RepositoryID)
		if !session.ValidMessengerCreate(request.Messenger, request.MessengerScope, request.RepositoryID) {
			return Conversation{}, ErrInvalidInput
		}
	}
	if request.OwnerID == "" || request.IdempotencyKey == "" || len(request.IdempotencyKey) > 200 {
		return Conversation{}, ErrInvalidInput
	}
	if err := validSpecs(request); err != nil {
		return Conversation{}, err
	}
	if err := validAdoption(request); err != nil {
		return Conversation{}, err
	}
	if origin := request.MattermostOrigin; origin != nil && (!origin.valid() || request.SessionID != "") {
		return Conversation{}, ErrInvalidInput
	}
	if request.ServiceControlled && (request.SessionID == "" || request.Peer != nil) {
		return Conversation{}, ErrInvalidInput
	}
	fingerprint := createFingerprint(request)
	// An accepted create is replayed before the catalog check, so a retry
	// across a V1 release that retired its model still returns the pair.
	if existing, err := s.replayCreate(ctx, request, fingerprint); !errors.Is(err, ErrNotFound) {
		return existing, err
	}
	if err := offeredSpecs(request); err != nil {
		return Conversation{}, err
	}
	sessionID := request.SessionID
	if sessionID != "" {
		// The owner's sandbox is found first; then a close of it under way
		// refuses the adoption before the busy check. The same hold covers the busy
		// checks up to the insert.
		sandbox, err := s.ownedSandbox(ctx, request)
		if err != nil {
			return Conversation{}, err
		}
		release, err := s.holdSession(ctx, request.OwnerID, sessionID)
		if err != nil {
			return s.closingUnlessReplayed(ctx, request, fingerprint, err)
		}
		defer release()
		if request.ServiceControlled && (sandbox.MessengerMode().Enabled() || sandbox.RuntimeIncarnation == "") {
			return Conversation{}, ErrInvalidInput
		}
		if err := s.adoptable(ctx, request, sandbox); errors.Is(err, ErrSandboxBusy) {
			return s.busyUnlessReplayed(ctx, request, fingerprint, err)
		} else if err != nil {
			return Conversation{}, err
		}
	} else {
		selection := request.Primary.selection()
		sandbox, err := s.sandboxes.Create(ctx, session.CreateRequest{
			TaskDescription: request.TaskDescription, OwnerID: request.OwnerID, RepositoryID: request.RepositoryID,
			Capabilities: sandboxCapabilities(request), IdempotencyKey: "pair:" + request.IdempotencyKey, ProfileID: request.ProfileID,
			ProfileRevision: request.ProfileRevision, ReleaseID: request.ReleaseID, AgentFullAccess: request.AgentFullAccess,
			LaunchMode: session.LaunchHeadless, AgentSelection: &selection, Messenger: request.Messenger, MessengerScope: request.MessengerScope,
			ReportPreWriteFailure: true, CreationOrigin: request.CreationOrigin, RespondAsync: request.RespondAsync,
		})
		if err != nil {
			return Conversation{}, err
		}
		sessionID = sandbox.ID
		// A close of the new sandbox is not accepted between this check
		// and the insert. A close already under way blocks the insert.
		release, err := s.holdSession(ctx, request.OwnerID, sessionID)
		if err != nil {
			return s.closingUnlessReplayed(ctx, request, fingerprint, err)
		}
		defer release()
	}
	id, err := randomHex(16)
	if err != nil {
		return Conversation{}, err
	}
	now := s.now().UTC().Truncate(time.Millisecond)
	p := Conversation{ID: id, OwnerID: request.OwnerID, IdempotencyKey: request.IdempotencyKey, Fingerprint: fingerprint,
		SessionID: sessionID, Status: StatusProvisioning, CreatedAt: now, UpdatedAt: now, ActivityAt: now, Revision: 1,
		Configuration: request.configuration(), LaunchSession: sessionID, ServiceControlled: request.ServiceControlled}
	if request.MattermostOrigin != nil {
		origin := *request.MattermostOrigin
		origin.DeliveredSeq = p.EventSeq
		p.MattermostOrigin = &origin
	}
	p.OpenSession = p.claim()
	for index, spec := range request.specs() {
		role, native := Primary, request.PrimaryNative
		if index == 1 {
			role, native = Peer, request.PeerNative
		}
		// An adopted native conversation was started: the first process
		// resumes it.
		// Usage totals start exact and empty. Only documents with missing totals
		// are incomplete.
		p.Participants = append(p.Participants, Participant{Role: role, Spec: spec, State: AgentPending, ConversationID: native, ConversationStarted: native != "",
			Totals: &UsageTotals{}})
	}
	inserted, err := s.repository.InsertConversation(ctx, p)
	if errors.Is(err, ErrSandboxBusy) {
		// Another open conversation claimed the sandbox first, unless the
		// claim is this create's own (an insert whose answer was lost).
		return s.busyUnlessReplayed(ctx, request, fingerprint, err)
	}
	if err != nil {
		// The insert may be applied with its acknowledgement lost.
		if existing, replayErr := s.replayCreate(ctx, request, fingerprint); replayErr == nil || errors.Is(replayErr, ErrMattermostAttachRefused) {
			s.notifyConversationChanged(existing)
			return existing, replayErr
		}
		return Conversation{}, err
	}
	if !inserted {
		return s.replayCreate(ctx, request, fingerprint)
	}
	s.notifyConversationChanged(p)
	s.adopt(p.Clone(), false)
	return p, nil
}

// closingUnlessReplayed answers a create the close fence refused: a create
// of the same key accepted before the close is still its answer
// (busyUnlessReplayed); a failed fence check is that failure.
func (s *Service) closingUnlessReplayed(ctx context.Context, request CreateRequest, fingerprint string, err error) (Conversation, error) {
	if errors.Is(err, ErrSandboxClosing) {
		return s.busyUnlessReplayed(ctx, request, fingerprint, err)
	}
	return Conversation{}, err
}

// busyUnlessReplayed answers an adoption refused as busy, which a create of
// the same key accepted meanwhile may have caused (both found the key
// free): the key is read again, and that create's conversation is the
// answer, or its idempotency conflict. Only a key still free is busy; one
// that could not be read is that failure.
func (s *Service) busyUnlessReplayed(ctx context.Context, request CreateRequest, fingerprint string, busy error) (Conversation, error) {
	existing, err := s.replayCreate(ctx, request, fingerprint)
	switch {
	case err == nil:
		return existing, nil
	case errors.Is(err, ErrNotFound):
		return Conversation{}, busy
	default:
		return Conversation{}, err
	}
}

// replayCreate returns the pair an earlier create with this key accepted and
// makes sure it is managed: an accepted pair whose create was not confirmed
// has no runner yet.
func (s *Service) replayCreate(ctx context.Context, request CreateRequest, fingerprint string) (Conversation, error) {
	existing, err := s.repository.ConversationByIdempotencyKey(ctx, request.OwnerID, request.IdempotencyKey)
	if err != nil {
		return Conversation{}, err
	}
	if existing.Fingerprint != fingerprint {
		return Conversation{}, ErrIdempotencyConflict
	}
	if request.MattermostOrigin != nil {
		if existing.MattermostOrigin == nil {
			return existing, ErrMattermostAttachRefused
		}
		if !request.MattermostOrigin.matches(existing.MattermostOrigin) {
			return Conversation{}, ErrIdempotencyConflict
		}
	}
	s.adopt(existing.Clone(), true)
	if existing.Status == StatusActive {
		return s.loadConversation(ctx, request.OwnerID, existing.ID, true, nil)
	}
	return existing, nil
}

// Get returns the pair with each running agent's current execution
// observation, read from its execution record: the runtime is the one owner
// of activity evidence, the pair only carries it. The same read gives the
// process its start time and the CLI version from the sandbox's tools.
// Those tools are frozen at acceptance and every generation uses that version.
func (s *Service) Get(ctx context.Context, ownerID, id string) (Conversation, error) {
	p, err := s.loadConversation(ctx, ownerID, id, true, nil)
	if err != nil {
		return Conversation{}, err
	}
	var tools []session.Tool
	toolsRead := false
	for index := range p.Participants {
		a := &p.Participants[index]
		if a.ExecutionID == "" || !a.running() {
			continue
		}
		// Best effort: the pair stays readable without its observation.
		record, err := s.executions.Get(ctx, ownerID, a.ExecutionID)
		if err == nil && !record.Status.Terminal() {
			a.Observation = record.Observation
		}
		if !a.showsProcess() {
			continue
		}
		process := &ProcessInfo{Generation: a.Generation, ExecutionID: a.ExecutionID}
		if err == nil {
			process.StartedAt = cloneTime(record.StartedAt)
		}
		if !toolsRead {
			toolsRead = true
			if sandbox, err := s.sandboxes.Get(ctx, ownerID, p.SessionID); err == nil {
				tools = sandbox.Tools
			}
		}
		if agent, ok := agents.Lookup(a.Spec.Kind); ok {
			for _, tool := range tools {
				if tool.Name == agent.ToolID {
					process.CLIVersion = bounded(tool.Version, nameLimit)
				}
			}
		}
		a.Process = process
	}
	return p, nil
}

func (s *Service) load(ctx context.Context, ownerID, id string) (Conversation, error) {
	return s.loadConversation(ctx, ownerID, id, false, nil)
}

// loadConversation reads the conversation as its runner holds it, or as
// stored without one. timing, when set, gets the runner's queue wait and
// the run of that read (an admission's measurement).
func (s *Service) loadConversation(ctx context.Context, ownerID, id string, verifyMessenger bool, timing *admissionTiming) (Conversation, error) {
	if r := s.runner(id); r != nil {
		var snapshot Conversation
		var queue, run time.Duration
		err := r.timedCall(ctx, &queue, &run, func() error {
			if r.conv.OwnerID != ownerID {
				return ErrNotFound
			}
			if err := r.repairMessenger(); verifyMessenger && (err != nil || r.confirmed.PublicStatus() == string(StatusActive) && r.messengerNeedsSync) {
				return ErrUnconfirmed
			}
			if r.selectionWriteUnconfirmed() {
				// Read past a lost selection acknowledgement in the same
				// runner command as the Messenger verification.
				lookup, cancel := context.WithTimeout(ctx, lookupTimeout)
				defer cancel()
				var err error
				snapshot, err = s.loadStoredConversation(lookup, ownerID, id)
				return err
			}
			snapshot = r.snapshot()
			return nil
		})
		if timing != nil && commandAnswered(err) {
			timing.loadQueue, timing.load = queue, run
		}
		if err == nil {
			return snapshot, nil
		}
		if !errors.Is(err, ErrStopped) {
			return Conversation{}, err
		}
	}
	p, err := s.loadStoredConversation(ctx, ownerID, id)
	if err != nil {
		return Conversation{}, err
	}
	// Without a runner an empty projection can be an ongoing narrowing or
	// an older writer's save. Project can be an unconfirmed widening. A
	// stored legacy All was published only after confirmation.
	if verifyMessenger && p.PublicStatus() == string(StatusActive) && p.Messenger != MessengerOn {
		return Conversation{}, ErrUnconfirmed
	}
	return p, nil
}

func (s *Service) loadStoredConversation(ctx context.Context, ownerID, id string) (Conversation, error) {
	p, err := s.repository.ConversationByID(ctx, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Conversation{}, err // the store is unavailable, not the pair missing
	}
	if err != nil || p.OwnerID != ownerID {
		return Conversation{}, ErrNotFound
	}
	// The state is stored before its events; those it lists in its outbox
	// may not be served yet.
	p.Unpublished = uint64(len(p.Outbox))
	return p, nil
}

func (s *Service) Stop(ctx context.Context, ownerID, id string) (Conversation, error) {
	p, err := s.load(ctx, ownerID, id)
	if err != nil {
		return Conversation{}, err
	}
	if p.Status.Terminal() {
		return p, nil
	}
	r, err := s.liveRunner(id)
	if err != nil {
		return Conversation{}, err
	}
	var snapshot Conversation
	// Success means the stop intent is saved; the snapshot is terminal once
	// both processes are confirmed canceled, otherwise V1 keeps retrying.
	err = r.call(ctx, func() error {
		if err := r.requestStop(StatusStopped, "user_stopped"); err != nil {
			return err
		}
		snapshot = r.snapshot()
		return nil
	})
	return snapshot, err
}

// Events returns events after seq and a channel closed at the next event.
func (s *Service) Events(ctx context.Context, ownerID, id string, after uint64, limit int) ([]Event, <-chan struct{}, Conversation, error) {
	p, err := s.load(ctx, ownerID, id)
	if err != nil {
		return nil, nil, Conversation{}, err
	}
	wake := s.watchEvents(id)
	events, err := s.repository.ConversationEventsAfter(ctx, id, after, limit)
	if err != nil || len(events) > 0 {
		s.forget(id, wake)
		closed := make(chan struct{})
		close(closed)
		return events, closed, p, err
	}
	return nil, wake, p, nil
}

// WatchEvents subscribes to the next publication without reading history.
// A state observer subscribes before reading its snapshot and releases the
// channel with ReleaseWaiter if it stops waiting.
func (s *Service) WatchEvents(ctx context.Context, ownerID, id string) (<-chan struct{}, error) {
	if _, err := s.load(ctx, ownerID, id); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.watchEvents(id), nil
}

func (s *Service) watchEvents(id string) chan struct{} {
	wake := make(chan struct{})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters[id] == nil {
		s.waiters[id] = map[chan struct{}]struct{}{}
	}
	s.waiters[id][wake] = struct{}{}
	return wake
}

func (s *Service) forget(id string, wake chan struct{}) {
	s.mu.Lock()
	s.dropWaiter(id, wake)
	s.mu.Unlock()
}

// ReleaseWaiter drops a wake channel returned by Events that was not used.
func (s *Service) ReleaseWaiter(id string, wake <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for candidate := range s.waiters[id] {
		if candidate == wake {
			s.dropWaiter(id, candidate)
		}
	}
}

// dropWaiter removes one wake channel and the empty map of a pair; s.mu is held.
func (s *Service) dropWaiter(id string, wake chan struct{}) {
	delete(s.waiters[id], wake)
	if len(s.waiters[id]) == 0 {
		delete(s.waiters, id)
	}
}

func (s *Service) notify(id string) {
	s.mu.Lock()
	waiters := s.waiters[id]
	delete(s.waiters, id)
	s.mu.Unlock()
	for wake := range waiters {
		close(wake)
	}
}

func (s *Service) runner(id string) *runner {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runners[id]
}

// liveRunner returns the runner of an open pair. Before startup recovery
// adopted the open pairs, a missing runner is temporary.
func (s *Service) liveRunner(id string) (*runner, error) {
	if r := s.runner(id); r != nil {
		return r, nil
	}
	if !s.recovered.Load() {
		return nil, ErrRecovering
	}
	return nil, ErrNotFound
}

func (s *Service) adopt(p Conversation, recovered bool) {
	s.mu.Lock()
	_, finished := s.finished[p.ID]
	// An ended conversation is run again only to store the events its state
	// still lists (a Manager restart between the two writes).
	if _, exists := s.runners[p.ID]; exists || finished || p.Settled() {
		s.mu.Unlock()
		return
	}
	r := newRunner(s, p)
	s.runners[p.ID] = r
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		r.run(recovered)
		s.mu.Lock()
		delete(s.runners, p.ID)
		if s.ctx.Err() == nil {
			// The terminal status is saved; a snapshot read earlier is stale.
			s.finished[p.ID] = struct{}{}
		}
		if s.ctx.Err() == nil {
			s.requestRetention(true) // settled: its message set may go
		}
		s.mu.Unlock()
		s.notify(p.ID)
	}()
}

func randomHex(size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// newMessageID returns a random UUID: Claude requires the stdin message uuid
// to be one, and it doubles as the V1 message ID.
func newMessageID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}
