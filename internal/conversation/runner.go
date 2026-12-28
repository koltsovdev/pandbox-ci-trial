package conversation

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// runner owns one pair. Every state change runs on its goroutine, in the
// order the commands arrive; readers and API calls only post commands.
type runner struct {
	service  *Service
	conv     Conversation
	commands chan func()
	done     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc

	live [2]*liveAgent
	// admission measures the send command that runs now (admission_timing.go).
	admission   *admissionTiming
	provisionBy time.Time
	// rateTimers wake a participant's pump when a partner message held by
	// messages_per_minute may leave.
	rateTimers [2]*time.Timer
	// handing names the bound sends to other sandboxes whose hand-over
	// runs now (messenger.go): one at a time per request.
	handing map[string]bool
	// mergeReadsFailed counts the reads of a merge request that failed in a
	// row, by its number. A restart begins anew.
	mergeReadsFailed map[int64]int
	// The projection may lag the sandbox after a failed switch or rollback.
	// A read or messenger admission repairs it without a new timer.
	messengerNeedsSync bool
	// Only the runner that issued a switch knows its target and the
	// capability that was verified before starting it.
	messengerAttempt session.MessengerMode
	// A confirmed sandbox fence remains valid if the projection save must retry.
	messengerFence messengerFence
	// codexTold is what the primary's Codex thread was last told about the
	// messenger: by its start instructions or a notice (codex_notice.go).
	// Memory only; nil until the next generation reads it from the stored
	// start_tools of the process before it.
	codexTold *bool
	// halfStarts: a start the previous Manager did not finish, or one whose
	// Create answer was lost, not resolved yet; localHalf: that start began
	// in this Manager (its state and reason are its own).
	halfStarts, localHalf [2]bool
	// refused: the last Create of the current start was refused before
	// anything was stored, so its wait holds no execution. Set
	// only by that answer and reset before every Create; never restored
	// after a Manager restart.
	refused [2]bool
	// regenerate: the runtime rejected the current start because it was
	// full (capacityRefused); retryWait starts a new generation at retryAt,
	// retryDelay later each time, until the wait ends. Never restored after
	// a Manager restart: the next Manager starts again at once.
	regenerate [2]bool
	// recoveryRequired: automatic recovery of the sandbox stopped, as a
	// refused Create or the sandbox read last told (recovery_required.go).
	// A new message reads the sandbox again before it fails. Not restored
	// after a Manager restart: there the participants' stored state tells
	// admission to read it (storedRecoveryRequired).
	recoveryRequired [2]bool
	// recoveryUnread: the last read of the sandbox's recovery failed (its
	// failure is logged once per streak).
	recoveryUnread bool
	retryAt        [2]time.Time
	retryDelay     [2]time.Duration
	// dirty: memory holds changes no save has confirmed; housekeeping retries.
	// unsynced: the last save failed, so the stored revision is unknown and
	// is read back before the next write.
	dirty, unsynced bool
	// unsent events have a sequence but no confirmed insert; eventsAligned:
	// the sequence is known to follow every stored event. outboxStale: the
	// stored state still lists events stored since. fenced: another owner
	// wrote the state; this runner writes nothing more.
	unsent        []Event
	eventsAligned bool
	outboxStale   bool
	fenced        bool
	// baseSave is the SaveID of the last state known stored: an
	// unconfirmed write is resolved against it. confirmed is that state
	// (without its outbox): readers see only stored state, never what a
	// failed write left in memory. storedSeq is the last event known stored.
	baseSave  string
	confirmed Conversation
	storedSeq uint64
	// retired holds retired executions whose cancellation was accepted;
	// unconfirmed those whose resources can be confirmed gone only by a
	// sandbox stop (warned about once).
	retired, unconfirmed map[string]bool
	// chunkBase is the measured size of the document when the output chunk
	// being applied began; chunkGrowth bounds what its applied rows added
	// since (size.go).
	chunkBase, chunkGrowth int
	// applying is set while one output chunk is applied: its saves wait for
	// the chunk's single save, and so do its process actions (effect).
	applying bool
	// outboxBytes is the stored size of the unsent events; backlogged is
	// set while it is at outboxLimit, and the output readers wait.
	outboxBytes int
	backlogged  atomic.Bool
	// heldOutput counts the readers whose output waited for the outbox and
	// that have not read their journal to its end since: what waits behind
	// it may show a process busy, so none is quiet meanwhile.
	heldOutput atomic.Int32
	// inspected: an inspection of a Codex process's background terminals
	// settled; the idle and retirement checks run after this command.
	inspected bool
	// saved holds actions that wait for the next confirmed save, in order:
	// a peer decision is answered and delivered only once it is durable.
	saved []func()
}

// liveAgent is the in-memory part of one process generation.
type liveAgent struct {
	generation int
	cancel     context.CancelFunc
	line       []byte
	// lineThrough is the output event that carried the end of line.
	lineThrough uint64
	// lineStartUnknown holds until a newline after lost or discarded stdout.
	lineStartUnknown bool
	// chunkPrefix is how much of line came before the stdout chunk being
	// applied, chunkSkip how many leading bytes of that chunk were applied
	// before; stalled: a row of the chunk waits for a subagent link that
	// could not be read, and the chunk is read again from the cursor.
	chunkPrefix, chunkSkip int
	stalled                bool
	rpc                    map[int64]rpcPending
	// unwritten are sending messages whose save is stored but whose bytes
	// this Manager has not written yet: the process's end puts them back.
	unwritten map[string]bool
	// unwrittenOps are sent operations whose save is stored but whose
	// request this Manager has not written yet (never, once its process
	// ended).
	unwrittenOps map[string]bool
	// noticesHanded are the Codex notices handed to this process whose
	// request (and with it their SentTo mark) is not reserved yet.
	noticesHanded map[string]bool
	// target, once a Codex refusal named the provider's active turn (or
	// none), is where the next message goes until a turn start or end is
	// observed: a refusal moves the dispatch target, never the observed turn.
	target *string
	// inputBlocked is the kind of the running turn that takes no input (a
	// Codex compaction). Messages wait until blockedUntil, then probe again
	// (blockedProbes sets the backoff), until a turn start or end is seen.
	inputBlocked  string
	blockedUntil  time.Time
	blockedProbes int
	// inputClosed: the process's stdin is closed (it ended or is ending);
	// messages wait for its end and the next process.
	inputClosed bool
	// writeRetryAt and writeRetries: a write the runtime refused before it
	// reached stdin (backpressure, the runtime unreachable) is tried again
	// after a growing backoff.
	writeRetryAt time.Time
	writeRetries int
	// plainInput: the runtime has no sequenced input (an older runtime
	// agent): a write is never repeated.
	plainInput bool
	// unresolvedID is the sending message whose write may or may not have
	// happened; resolveSending writes it again at resolveAt (resolveTries
	// sets the backoff).
	unresolvedID string
	resolveAt    time.Time
	resolveTries int
	// caughtUp: this Manager read the process's backlog (its stream is
	// attached); the stored stream state may be an earlier Manager's.
	caughtUp bool
	// activity counts what may start work in the process (workMayStart);
	// terminals is the inspection of its background terminals (Codex).
	activity  uint64
	terminals terminalInspection
	stderr    []byte
	stderrCut bool
	// skipSeq and skip: the first skip bytes of stdout event skipSeq were
	// applied before a Manager restart (Participant.CursorSkip).
	skipSeq uint64
	skip    int
	// endCanceled: the cancellation of the saved Ending was accepted.
	endCanceled bool
	// startOwed waits for earlier process ownership or the primary's
	// messenger capability to be resolved.
	startOwed *startRequest
	// handshake fires when the pending Codex handshake request gets no reply.
	handshake *time.Timer
	// accepting: V1 stored the execution but the runtime has not confirmed
	// its start (awaitAcceptance): nothing is written to it yet.
	accepting bool
	// A terminal frame is waiting for the asynchronous sandbox lookup.
	checkingSandboxAtExit bool
	// memoryNoticeAt is when this process's agent was last told of a
	// memory kill in its sandbox.
	memoryNoticeAt time.Time
}

func newLiveAgent(generation int) *liveAgent {
	return &liveAgent{generation: generation, rpc: map[int64]rpcPending{}, unwritten: map[string]bool{}, unwrittenOps: map[string]bool{}, noticesHanded: map[string]bool{}}
}

// startRequest is a startAgent call that waits.
type startRequest struct {
	generation int // the generation it would follow
	resume     bool
	state      AgentState
	reason     string
}

func newRunner(s *Service, p Conversation) *runner {
	ctx, cancel := context.WithCancel(s.ctx)
	r := &runner{service: s, conv: p, commands: make(chan func(), 256), done: make(chan struct{}), ctx: ctx, cancel: cancel,
		provisionBy: p.CreatedAt.Add(provisioningTimeout)}
	// p is the stored state; the events its outbox lists may not be stored.
	r.confirm()
	r.storedSeq = p.EventSeq - min(uint64(len(p.Outbox)), p.EventSeq)
	return r
}

// confirm records the current memory as the stored state.
func (r *runner) confirm() {
	stored := r.conv
	stored.Outbox = nil
	r.confirmStored(stored.Clone())
}

// The list signal reaches both streams after the save. Ordinary turn
// activity stays on the slower sidebar path, without a list reload.
func (r *runner) confirmStored(stored Conversation) {
	if r.confirmed.ID != "" {
		if stored.Status != r.confirmed.Status || questionCardsChanged(r.confirmed, stored) {
			r.service.notifyConversationChanged(stored)
		} else if !stored.ActivityAt.Equal(r.confirmed.ActivityAt) || stored.WorkSummary() != r.confirmed.WorkSummary() {
			r.service.notifyConversationActivity(stored)
		}
	}
	r.confirmed = stored
}

// snapshot is the last stored state, with the events it reflects that the
// stream cannot serve yet.
func (r *runner) snapshot() Conversation {
	snapshot := r.confirmed.Clone()
	snapshot.Unpublished = snapshot.EventSeq - min(r.storedSeq, snapshot.EventSeq)
	if !snapshot.Status.Terminal() {
		idle := idleSeconds
		snapshot.IdleSeconds = &idle
	}
	return snapshot
}

func (r *runner) now() time.Time { return r.service.now().UTC().Truncate(time.Millisecond) }

// call runs fn on the runner and waits for its result.
func (r *runner) call(ctx context.Context, fn func() error) error {
	result := make(chan error, 1)
	select {
	case r.commands <- func() { result <- fn() }:
	case <-r.done:
		return ErrStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	return r.await(ctx, result)
}

// await returns the answer of a command posted to the runner. A command that
// ends the runner answers before done closes, and select picks randomly among
// ready cases, so done alone does not mean the command never ran.
func (r *runner) await(ctx context.Context, result <-chan error) error {
	select {
	case err := <-result:
		return err
	case <-r.done:
		select {
		case err := <-result:
			return err
		default:
			return ErrStopped
		}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// post queues fn without waiting; it returns false once the runner ended.
func (r *runner) post(ctx context.Context, fn func()) bool {
	select {
	case r.commands <- fn:
		return true
	case <-r.done:
		return false
	case <-ctx.Done():
		return false
	}
}

// postWait is post that returns once fn ran.
func (r *runner) postWait(ctx context.Context, fn func()) bool {
	ran := make(chan struct{})
	if !r.post(ctx, func() { defer close(ran); fn() }) {
		return false
	}
	select {
	case <-ran:
		return true
	case <-r.done:
		return false
	case <-ctx.Done():
		return false
	}
}

func (r *runner) run(recovered bool) {
	defer close(r.done)
	defer r.cancel()
	defer func() { stopHandshake(r.live[0]); stopHandshake(r.live[1]) }()
	defer func() {
		for _, timer := range r.rateTimers {
			if timer != nil {
				timer.Stop()
			}
		}
	}()
	r.eventsAligned = !recovered
	if recovered {
		r.recover()
		r.recoverDecisions()
	}
	poll := time.NewTicker(provisioningPoll)
	defer poll.Stop()
	housekeeping := time.NewTicker(housekeepingPeriod)
	defer housekeeping.Stop()
	if r.conv.Status == StatusProvisioning {
		r.provision()
	}
	var answers answerSchedule
	defer answers.stop()
	// A terminal status that is not saved yet, or events of it not stored,
	// keep the runner alive: housekeeping retries, or recovery finishes it
	// after a restart.
	for !r.settled() {
		select {
		case <-answers.next(r):
			answers.execute(r)
		case fn := <-r.commands:
			fn()
			r.afterTerminalInspection()
		case <-poll.C:
			if r.conv.Status == StatusProvisioning {
				r.provision()
			}
		case <-housekeeping.C:
			r.housekeeping()
		case <-r.ctx.Done():
			return
		}
	}
	// Drain commands already accepted so their callers get an answer.
	for {
		select {
		case fn := <-r.commands:
			fn()
		default:
			return
		}
	}
}

// unpersisted reports state or events that are not stored yet, or a stored
// outbox that still lists events stored since.
func (r *runner) unpersisted() bool {
	return !r.fenced && (r.dirty || len(r.unsent) > 0 || r.outboxStale)
}

// settled: the conversation ended and nothing of it is left to store (its
// state, events, message outcomes, recent configuration and subagent
// links), or another owner runs it now.
func (r *runner) settled() bool {
	return r.fenced || (r.conv.Status.Terminal() && !r.unpersisted() && len(r.conv.Finished) == 0 && len(r.conv.FinishedOperations) == 0 &&
		!r.conv.configurationOwed() && !r.conv.linksOwed())
}
