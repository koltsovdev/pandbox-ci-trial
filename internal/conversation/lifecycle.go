package conversation

import (
	"bytes"
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	// lookupTimeout bounds one sandbox or execution read.
	lookupTimeout                  = 10 * time.Second
	processEndSandboxLookupTimeout = time.Second
	// stderrTailLimit bounds the stderr published when a process exits.
	stderrTailLimit = 1000
)

func (r *runner) provision() {
	if r.conv.StopStatus != "" {
		r.continueStop()
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	sandbox, err := r.service.sandboxes.Get(ctx, r.conv.OwnerID, r.conv.SessionID)
	cancel()
	switch {
	case err == nil && sandbox.Status == session.StateFailed && sandbox.Provisioning != nil &&
		sandbox.Provisioning.ReasonCode == appRuntime.GitLabRateLimitExhaustedReason:
		r.fail(appRuntime.GitLabRateLimitExhaustedReason)
	case errors.Is(err, session.ErrNotFound) || (err == nil && (sandbox.Status == session.StateFailed || sandbox.Status == session.StateDeleted)):
		r.fail("sandbox_failed")
	case err == nil && sandbox.IsReadyForWork():
		// One save: the active status with every participant's state, so no
		// stored state is active with a participant nobody starts.
		messenger, known := r.sandboxMessenger(sandbox)
		if !known {
			// Asked again by the next poll: the conversation is not active
			// before it knows whether its primary gets the messenger.
			if r.service.now().After(r.provisionBy) {
				r.fail("sandbox_timeout")
			}
			return
		}
		r.batch(func() {
			r.conv.Status, r.conv.Messenger, r.conv.MessengerScope = StatusActive, messenger.legacy, messenger.scope
			r.touch()
			r.succeed()
			data := map[string]any{"status": string(StatusActive), "reason": "sandbox_ready"}
			messenger.put(data)
			r.announceInstructions(data)
			if preparation := sandbox.Lifecycle.ProjectPreparation; preparation != nil && preparation.EnvironmentGuide != "" && !r.conv.ServiceControlled {
				data["environment_guide"] = preparation.EnvironmentGuide
			}
			r.record(EventConversationStatus, "", data)
			for _, role := range r.conv.Roles() {
				r.activate(role)
			}
		})
	case r.service.now().After(r.provisionBy):
		r.fail("sandbox_timeout")
	}
}

// announceInstructions adds to the ready event what the chat can say before
// any agent starts: every participant will get instructions at its start, and
// the primary can ask the user. Without the first there is no announcement: a
// service-controlled conversation, a single agent without Pandbox tools, or a
// Codex thread to resume, which keeps its own.
func (r *runner) announceInstructions(data map[string]any) {
	if r.conv.ServiceControlled {
		return
	}
	for _, role := range r.conv.Roles() {
		a := r.conv.Participant(role)
		if a.Spec.Kind == agents.Codex && a.ConversationID != "" && a.ConversationStarted {
			return
		}
	}
	questions := r.questionTools(Primary)
	if !r.conv.Paired() && !questions && !r.messengerTools(Primary) && !r.chatFileTools(Primary) {
		return
	}
	data["instructions_follow"] = true
	if questions {
		data["asks_questions"] = true
	}
}

// activate gives a participant of a conversation that became active its
// first state (lazy start): it waits for its first message idle,
// with generation 0, and starts with it; a message accepted while the
// sandbox provisioned starts it now.
func (r *runner) activate(role Role) {
	if r.hasAccepted(role) {
		r.startAgent(role, true, AgentStarting, startReason(r.conv.Participant(role)))
		return
	}
	r.setAgentState(role, AgentIdle, "not_started")
}

// startReason distinguishes opening a native conversation from resuming
// one, including the first start of an adopted conversation.
func startReason(a *Participant) string {
	if !a.ConversationStarted {
		return "started_for_input"
	}
	return "resumed_for_input"
}

func (r *runner) fail(reason string) {
	_ = r.requestStop(StatusFailed, reason)
}

// processKeyBytes is the size of a process generation key (32 hex digits).
const processKeyBytes = 16

// startAgent saves the intent to start a new process generation, then
// creates it (launch). Inside a transition (batch, output chunk) the intent
// is stored by that transition's save and the process is created after it,
// so a crash in between leaves a start that recovery resolves, never an
// unrecorded one.
func (r *runner) startAgent(role Role, resume bool, state AgentState, reason string) {
	if r.fenced || r.closing() || r.controlledStartBlocked() {
		return
	}
	a := r.conv.Participant(role)
	if a.Ending != nil || len(a.Retiring) > 0 || r.halfStarts[role.index()] {
		// The start waits for terminal evidence from any process that is
		// still ending or may exist, or
		// for the replay of a start whose answer was lost.
		r.liveOf(role).startOwed = &startRequest{generation: a.Generation, resume: resume, state: state, reason: reason}
		r.cancelEnding(role) // the start waits on it: retry a refused cancel now
		return
	}
	if role == Primary && r.messengerCapabilityUnconfirmed() {
		// An older Manager may have discarded a project projection. Wait
		// for the sandbox/runtime read before freezing this generation.
		r.liveOf(role).startOwed = &startRequest{generation: a.Generation, resume: resume, state: state, reason: reason}
		return
	}
	if live := r.live[role.index()]; live != nil && live.cancel != nil {
		live.cancel()
	}
	stopHandshake(r.live[role.index()])
	r.refused[role.index()], r.regenerate[role.index()] = false, false
	key, err := randomHex(processKeyBytes)
	if err != nil {
		r.setAgentState(role, AgentUnavailable, "start_failed")
		return
	}
	r.nextGeneration(role, key, resume)
	a.PendingStart = pendingStart(a, r.partner(role), reason, a.ConversationStarted && resume, *a.StartTools)
	r.prepareControlledStart(a)
	live := newLiveAgent(a.Generation)
	r.live[role.index()] = live
	r.dirty = true // the start intent, saved before the execution exists
	r.setAgentState(role, state, reason)
	generation := a.Generation
	if r.applying {
		r.afterSave(func() { r.launch(role, generation) })
		return
	}
	if r.dirty && r.save() != nil {
		// Unsaved, the intent could not name an accepted process after a crash.
		a.StartArgv = nil
		r.startFailed(role, nil, nil)
		return
	}
	r.launch(role, generation)
}

// launch creates the process of a stored start intent of generation.
func (r *runner) launch(role Role, generation int) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if r.fenced || r.closing() || a.Generation != generation || a.ExecutionID != "" || len(a.StartArgv) == 0 || a.Ending != nil || live == nil || live.generation != generation {
		return
	}
	r.refused[role.index()] = false
	record, err := r.createExecution(role)
	if err != nil && r.ctx.Err() != nil {
		// This Manager is shutting down: no start failed. The saved intent
		// stays, and the next Manager resolves it (finishHalfStart); until
		// then the Create may have been accepted, so a command this runner
		// still runs (a queued Stop) keeps owning it.
		r.halfStarts[role.index()] = true
		return
	}
	switch {
	case errors.Is(err, execution.ErrSandboxRecoveryRequired):
		// Automatic recovery of the sandbox stopped: nothing will take this
		// start, so it is no wait. Nothing was stored.
		a.StartArgv = nil
		r.sandboxRecoveryRequired(role, err)
		return
	case err != nil && startWaits(err):
		// The sandbox cannot take it now and nothing was stored:
		// the same start is repeated (retryWait) while what it is owed waits.
		r.refused[role.index()] = true
		r.waitForStart(role, waitCause(err), err)
		return
	case err != nil && !definiteRefusal(err):
		// The execution may exist (a lost acknowledgement): the saved intent
		// stays, and its Create is replayed (finishHalfStart) before anything
		// else of the participant starts; what it is owed waits.
		r.halfStarts[role.index()], r.localHalf[role.index()] = true, true
		r.waitForStart(role, waitUnresolved, err)
		return
	}
	switch {
	case err == nil && record.RuntimeCapacityRejected():
		// The runtime was full: no process ran, nothing counts.
		r.capacityRefused(role, record.ID, record.Failure)
		return
	case err == nil && !record.Status.Terminal() && record.Status != execution.StateRunning:
		// Stored, but its start not confirmed by the runtime (a lost
		// dispatch answer): owned, and nothing written to it yet.
		r.awaitAcceptance(role, live, record.ID)
		return
	}
	if err != nil {
		a.StartArgv = nil
		r.startFailed(role, map[string]any{"code": startRefusalCode(err)}, err)
		return
	}
	if record.Status.Terminal() {
		if a.Spec.Kind != agents.Claude || !a.ConversationStarted {
			r.terminalStart(role, live, record)
			return
		}
		if confirmedNonStart(record.Status, record.Reason, record.StartedAt) != "" {
			// A resume that never ran has no process output to drain.
			a.ExecutionID = record.ID
			r.processEnded(role, generation, terminalRecordState(record))
			return
		}
		// Read the output of a Claude process that ended at once: it says
		// whether the CLI knew the session (resume_failed).
	}
	if runs(record.Status) || record.StartedAt != nil {
		r.recordStart(role, record.ID)
	}
	r.started(role, live, record.ID)
}

func confirmedStartRejection(status execution.State, reason string, started *time.Time) bool {
	return confirmedNonStart(status, reason, started) == "start_rejected"
}

func confirmedNonStart(status execution.State, reason string, started *time.Time) string {
	switch {
	case started != nil:
		return ""
	case status == execution.StateFailed && reason == "start_rejected",
		status == execution.StateCanceled && reason == "canceled_before_dispatch":
		return reason
	default:
		return ""
	}
}

// finishRejectedStart applies conclusive refusal evidence directly from an
// execution record. The rejection proves there is no process output to read.
func (r *runner) finishRejectedStart(role Role, record execution.Record) {
	a := r.conv.Participant(role)
	r.batch(func() {
		a.ExecutionID = record.ID
		r.processEnded(role, a.Generation, terminalRecordState(record))
	})
}

func terminalRecordState(record execution.Record) execution.StreamState {
	return execution.StreamState{
		ID: record.ID, Status: record.Status, Reason: record.Reason, ResourceState: record.ResourceState,
		StartedAt: record.StartedAt, ExitCode: record.ExitCode, StartRejectionCode: record.StartRejectionCode,
	}
}

// terminalStart handles a Create that returned an already terminal execution.
// A confirmed process is read to its end. Any resources it left stay owned.
func (r *runner) terminalStart(role Role, live *liveAgent, record execution.Record) {
	a := r.conv.Participant(role)
	a.StartArgv = nil
	data := map[string]any{"execution_id": record.ID}
	if record.StartedAt != nil {
		r.recordStart(role, record.ID)
		a.ExecutionID = record.ID
		a.Ending = &Ending{Generation: a.Generation, ExecutionID: record.ID, Action: endUnavailable, Reason: "start_failed", At: r.now()}
		live.endCanceled = true // the execution already ended
		r.afterSave(func() { r.attach(role, live, record.ID, 0) })
	} else {
		r.retire(role, record.ID)
	}
	code := record.StartRejectionCode
	if code == "" && record.StartedAt == nil {
		code = record.Reason
	}
	if code != "" {
		data["code"] = code
	}
	r.startFailed(role, data, nil)
}

// started runs the process of role's current start, created as execution
// id: its output is read from the start, and a Claude process is ready at
// once (a Codex one after its handshake).
func (r *runner) started(role Role, live *liveAgent, id string) {
	a := r.conv.Participant(role)
	a.ExecutionID, a.StartArgv = id, nil
	r.endWait(role)
	r.save()
	r.attach(role, live, id, 0)
	r.begin(role)
}

// begin opens a started process to the participant's work: a Codex
// process gets its handshake, a Claude process its input.
func (r *runner) begin(role Role) {
	if r.conv.Participant(role).Spec.Kind == agents.Codex {
		r.codexSend(role, "initialize", codexInitialize(), rpcPending{purpose: "initialize"})
		return
	}
	r.becomeReady(role, r.conv.Participant(role).StateReason)
}

// nextGeneration prepares the start intent of a new process generation: its
// key, the conversation it continues or opens, and its argv.
func (r *runner) nextGeneration(role Role, key string, resume bool) {
	a, other := r.conv.Participant(role), r.partner(role)
	a.Generation++
	a.ProcessKey, a.TurnID, a.Cursor, a.CursorSkip, a.MetaCursor, a.ExecutionID, a.PeerOutcomes = key, "", 0, 0, 0, "", nil
	a.ProcessEnded, a.ResumeFailed = false, false
	a.ReasoningItems = nil
	a.forgetProcess()
	resume = resume && a.ConversationID != "" && a.ConversationStarted
	// A Claude session ID that never received input is still unused and is
	// started again with --session-id; resuming it would fail.
	unused := a.ConversationID != "" && !a.ConversationStarted
	switch {
	case resume:
	case a.Spec.Kind == agents.Claude && !unused:
		a.ConversationID, a.ConversationStarted = newMessageID(), false
	case a.Spec.Kind == agents.Codex:
		a.ConversationID, a.ConversationStarted = "", false
	}
	tools := r.nextTools(role)
	r.rememberCodexTold(a, resume, tools)
	a.StartTools = &tools
	a.StartArgv = codexArgv
	if a.Spec.Kind == agents.Claude {
		a.StartArgv = claudeArgv(a, other, key, resume, tools)
	}
}

// nextTools are the tools the next process of role gets.
func (r *runner) nextTools(role Role) processTools {
	if r.conv.ServiceControlled {
		return processTools{}
	}
	return processTools{Messenger: r.messengerTools(role), ChatFiles: r.chatFileTools(role), Questions: r.questionTools(role), Merges: r.mergeTools(role)}
}

// partner returns the other participant of a pair, nil in a one-participant
// conversation.
func (r *runner) partner(role Role) *Participant {
	if !r.conv.Paired() {
		return nil
	}
	return r.conv.Participant(role.Other())
}

func startRefusalCode(err error) string {
	switch {
	case errors.Is(err, execution.ErrSandboxDeleting):
		return "sandbox_deleting"
	case errors.Is(err, execution.ErrNotFound):
		return "sandbox_not_found"
	case errors.Is(err, execution.ErrUnsupportedRuntime):
		return "unsupported_runtime"
	default: // the remaining definite refusal is ErrInvalidInput
		return "invalid_input"
	}
}

func (r *runner) startFailed(role Role, data map[string]any, err error) {
	if err != nil {
		a := r.conv.Participant(role)
		r.service.logger.Warn("pair agent did not start", "pair_id", r.conv.ID, "role", string(role), "generation", a.Generation, "category", "definite", "code", data["code"], "error", err)
	}
	r.batch(func() {
		r.failAccepted(role, "agent_unavailable")
		r.changeAgentState(role, AgentUnavailable, "start_failed", data)
	})
}

func (r *runner) becomeReady(role Role, reason string) {
	r.setAgentState(role, AgentReady, reason)
	r.pump(role)
	r.sendNotices(role)
}

func (r *runner) attach(role Role, live *liveAgent, executionID string, after uint64) {
	ctx, cancel := context.WithCancel(r.ctx)
	live.cancel = cancel
	generation := live.generation
	go r.read(ctx, role, generation, executionID, after)
}

func (r *runner) current(role Role, generation int) (*Participant, *liveAgent, bool) {
	a := r.conv.Participant(role)
	live := r.live[role.index()]
	return a, live, live != nil && live.generation == generation && a.Generation == generation
}

// processEnded handles terminal evidence for one generation: the frame
// after V1 read its output, a confirmed refusal, or an accounted loss. The
// whole end is one transition (batch): the new state, the cleared Ending,
// what it drops and its events are stored by one save, and a restart is
// created only after it.
func (r *runner) processEnded(role Role, generation int, state execution.StreamState) {
	a, live, ok := r.current(role, generation)
	if !ok || a.ProcessEnded {
		return
	}
	// A definitive refusal before dispatch has no running process to lose
	// during teardown. Apply it before stale journal callbacks can intervene.
	neverStarted := confirmedNonStart(state.Status, state.Reason, state.StartedAt) != ""
	if live.checkingSandboxAtExit && !neverStarted {
		return
	}
	if live.cancel != nil {
		live.cancel()
	}
	live.accepting = false
	ending := a.Ending
	wouldRestart := ending == nil || ending.Generation != generation || ending.Action == endRestart
	if r.closing() || neverStarted || !wouldRestart {
		r.finishProcessEnd(role, generation, state)
		return
	}
	live.inputClosed = true
	live.checkingSandboxAtExit = true
	r.checkSandboxAtProcessEnd(role, generation, live, state)
}

// checkSandboxAtProcessEnd resolves the deletion race without holding the
// runner's command loop. The timeout callback applies ordinary exit handling
// even if the sandbox read has yet to return.
func (r *runner) checkSandboxAtProcessEnd(role Role, generation int, live *liveAgent, state execution.StreamState) {
	ownerID, sessionID := r.conv.OwnerID, r.conv.SessionID
	lookup, cancel := context.WithTimeout(r.ctx, processEndSandboxLookupTimeout)
	complete := func(sandbox session.Record, err error) {
		r.post(r.ctx, func() {
			a, current, ok := r.current(role, generation)
			if !ok || current != live || a.ProcessEnded {
				return
			}
			r.batch(func() {
				switch {
				case r.closing():
				case errors.Is(err, session.ErrNotFound), err == nil && (sandbox.Status == session.StateDeleting || sandbox.Status == session.StateDeleted):
					// This shares the save that accounts for the terminal process frame.
					_ = r.saveStopIntent(StatusStopped, ReasonSandboxClosed)
				case err != nil:
					r.service.logger.Warn("could not read sandbox at process exit; applying ordinary exit handling", "session_id", sessionID, "error", err)
				}
				r.finishProcessEnd(role, generation, state)
			})
		})
	}
	stopTimeout := context.AfterFunc(lookup, func() { complete(session.Record{}, lookup.Err()) })
	go func() {
		defer cancel()
		sandbox, err := r.service.sandboxes.Get(lookup, ownerID, sessionID)
		if stopTimeout() {
			complete(sandbox, err)
		}
	}()
}

func (r *runner) finishProcessEnd(role Role, generation int, state execution.StreamState) {
	a, live, _ := r.current(role, generation)
	r.batch(func() {
		if state.StartedAt != nil {
			// A process whose start was not confirmed yet (awaitAcceptance)
			// ran before it ended.
			r.recordStart(role, a.ExecutionID)
		}
		r.unfinishedLine(role, live)
		a.ProcessEnded = true
		// What it was sent and did not confirm may have reached it; what it
		// was never written goes back to the inbox.
		r.endSending(role, generation, r.endReason(a, generation, state))
		r.settleOperations(role, generation)
		if !resourcesGone(state.ResourceState) {
			// What the process left running stays owned until it is gone.
			// No replacement participant starts beside it,
			// and a stop waits for it (reap).
			r.retire(role, a.ExecutionID)
		}
		capacityWait := state.StartedAt == nil && state.RuntimeCapacityRejected() &&
			(a.State == AgentStarting || a.State == AgentRestarting)
		if ending := a.Ending; capacityWait && ending != nil && ending.Generation == generation &&
			ending.ExecutionID == a.ExecutionID && ending.ExecutionID == state.ID &&
			ending.Action == endRestart && !ending.Retry && ending.Reason == "output_unreadable" {
			// The reader provisionally requested a restart before the runtime
			// proved that this very attempt never ran.
			a.Ending = nil
		}
		switch {
		case r.closing():
			// The stop goes before an older ending (idle, restart) and covers
			// a process that ended on its own.
			r.finishEnd(role, AgentStopped, r.conv.StopReason)
			r.afterSave(r.continueStop)
		case a.Ending != nil && a.Ending.Generation == generation:
			r.finishEnding(role, generation, state)
		case a.State == AgentIdle || a.State == AgentStopped || a.State == AgentUnavailable:
			// Not running any more by the state (an old ending already finished).
			a.forgetProcess()
			r.dirty = true
			r.startIfOwed(role)
		case capacityWait:
			// Its start was stored, then the runtime refused it for want of
			// room: it never ran, so it neither exited nor
			// counts as a restart; the start waits.
			a.forgetProcess()
			r.capacityRefused(role, state.ID, "")
		default:
			r.processExited(role, generation, state, live, "")
		}
	})
}

// endReason is why the messages a process did not confirm are unknown:
// V1 ended it, V1 could not read the rest of its output, or it exited.
func (r *runner) endReason(a *Participant, generation int, state execution.StreamState) string {
	switch {
	case r.conv.StopReason == ReasonSandboxClosed:
		return ReasonSandboxClosed
	case state.Reason == "output_incomplete" || state.Reason == "execution_not_found":
		return state.Reason
	case r.closing() || (a.Ending != nil && a.Ending.Generation == generation):
		return ReasonProcessStopped
	}
	return "process_exited"
}

// resourcesGone reports execution evidence that nothing of a finished
// process runs any more: its resources drained. A record without a resource
// state is from a runtime that does not report one: its terminal state is
// the only evidence there is.
func resourcesGone(state string) bool { return state == "" || state == "drained" }

// processExited settles a generation that must restart within the restart
// budget. A requested shutdown reason is retained for a cancel before dispatch.
func (r *runner) processExited(role Role, generation int, state execution.StreamState, live *liveAgent, requestedEndReason string) {
	a := r.conv.Participant(role)
	if a.State == AgentWorking {
		r.closeTurn(role, nil, "process_exited")
		a.clearTurn()
	}
	a.forgetProcess()
	reason := "process_exited"
	switch confirmedNonStart(state.Status, state.Reason, state.StartedAt) {
	case "start_rejected":
		reason = "start_failed"
		r.recordStartRejection(role, a.ExecutionID, state.StartRejectionCode)
	case "canceled_before_dispatch":
		if requestedEndReason != "" {
			r.endWait(role)
			reason = requestedEndReason
		} else {
			reason = "start_failed"
			r.recordStartRejection(role, a.ExecutionID, state.Reason)
		}
	default:
		exitReason := state.Reason
		if exitReason == "" {
			exitReason = reason
		}
		r.recordExit(role, a.ExecutionID, exitStatus(exitReason, "", state.ExitCode, live.stderr, live.stderrCut))
	}
	if a.ResumeFailed {
		// Do not continue in a new native conversation automatically.
		r.controlledProcessFailed("resume_failed")
		r.setAgentState(role, AgentUnavailable, "resume_failed")
		r.failAccepted(role, "agent_unavailable")
		return
	}
	if r.conv.ServiceControlled {
		r.controlledProcessFailed(reason)
		r.failAccepted(role, "process_exited")
		r.setAgentState(role, AgentIdle, reason)
		return
	}
	if !r.spendRestart(a) {
		r.setAgentState(role, AgentUnavailable, "restart_budget_exhausted")
		r.failAccepted(role, "agent_unavailable")
		return
	}
	r.startAgent(role, true, AgentRestarting, reason)
	if a.Generation == generation {
		// The start waits for what the process left (owed): shown as such.
		r.setAgentState(role, AgentRestarting, reason)
	}
}

// spendRestart counts one restart of a within the restart budget (at most
// restartBudget in restartWindow): it reports false, counting nothing, once
// the budget is spent. A process exit and a failed Codex handshake share it.
func (r *runner) spendRestart(a *Participant) bool {
	recent := a.Restarts[:0]
	for _, at := range a.Restarts {
		if r.service.now().Sub(at) < restartWindow {
			recent = append(recent, at)
		}
	}
	a.Restarts = recent
	r.dirty = true
	if len(a.Restarts) >= restartBudget {
		return false
	}
	a.Restarts = append(a.Restarts, r.now())
	return true
}

// exitStatus describes a process that ended and the stderr V1 read from it.
func exitStatus(reason, phase string, code *int, stderr []byte, stderrCut bool) map[string]any {
	data := map[string]any{"state": "exited", "reason": reason}
	if phase != "" {
		data["phase"] = phase
	}
	if code != nil {
		data["exit_code"] = *code
	}
	if tail := bytes.TrimSpace(stderr); len(tail) > 0 {
		start := max(0, len(tail)-stderrTailLimit)
		for start < len(tail) && !utf8.RuneStart(tail[start]) {
			start++
		}
		if start < len(tail) {
			data["stderr_tail"] = string(tail[start:])
			if start > 0 || stderrCut {
				data["stderr_tail_truncated"] = true
			}
		}
	}
	return data
}

func (r *runner) recordExit(role Role, id string, data map[string]any) {
	data["generation"] = r.conv.Participant(role).Generation
	if id != "" {
		data["execution_id"] = id
	}
	event := r.recordExecutionEvent(EventAgentStatus, role, id, data)
	phase, _ := data["phase"].(string)
	r.logState(event, phase)
}

// recordStartRejection settles the wait of this attempt before reporting the
// runtime refusal. Its caller retains the appropriate retry policy.
func (r *runner) recordStartRejection(role Role, id, code string) {
	a := r.conv.Participant(role)
	r.endWait(role)
	a.StartArgv = nil
	data := map[string]any{"state": string(a.State), "reason": "start_failed", "generation": a.Generation, "execution_id": id}
	if code != "" {
		data["code"] = code
	}
	r.logState(r.recordExecutionEvent(EventAgentStatus, role, id, data), "")
}

// finishEnding ends the participant's generation the way its saved Ending
// says, now that the process has ended. The Ending is cleared in the same
// save that publishes the new state.
func (r *runner) finishEnding(role Role, generation int, state execution.StreamState) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	ending := *a.Ending
	switch {
	case ending.Action == endRestart && !ending.Retry:
		a.Ending = nil
		r.processExited(role, generation, state, live, ending.Reason)
	case ending.retry(), ending.Action == endUnavailable:
		// A failed start: publish the process's end and what it printed
		// before the next generation replaces what V1 kept of it.
		r.recordExit(role, ending.ExecutionID, exitStatus(ending.Reason, ending.Phase, state.ExitCode, live.stderr, live.stderrCut))
		a.Ending = nil
		a.forgetProcess()
		r.dirty = true
		if r.conv.ServiceControlled {
			r.controlledProcessFailed(ending.Reason)
			r.failAccepted(role, "agent_unavailable")
			if !a.ResumeFailed {
				r.setAgentState(role, AgentIdle, ending.Reason)
			}
		} else if ending.retry() {
			// Resumes its thread if one opened; it waits for what the process
			// left (Retiring).
			r.startAgent(role, true, AgentRestarting, ending.Reason)
		}
	case ending.Action == endIdle:
		r.finishEnd(role, AgentIdle, ending.Reason)
		if ending.Reason == "inactivity" && !r.othersBusy(role) {
			// The conversation's idle stop; a retired process (input_unconfirmed)
			// is the participant's own, its agent.status says so.
			r.record(EventConversationStatus, "", map[string]any{"status": string(StatusActive), "reason": "idle_stopped", "idle_seconds": idleSeconds})
		}
		if live != nil && r.hasAccepted(role) && live.startOwed == nil {
			// Input arrived while the idle process ended.
			live.startOwed = &startRequest{generation: a.Generation, resume: true, state: AgentStarting, reason: startReason(a)}
		}
	case ending.Action == endStop:
		r.finishEnd(role, AgentStopped, ending.Reason)
		r.afterSave(r.continueStop)
	}
	r.startIfOwed(role)
	if r.conv.ServiceControlled {
		r.afterSave(r.controlledTick)
	}
}

// startIfOwed runs a start that waited for an ending or retired process,
// once nothing of the participant runs any more.
func (r *runner) startIfOwed(role Role) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if live == nil || live.startOwed == nil || a.Ending != nil || len(a.Retiring) > 0 || r.halfStarts[role.index()] || r.closing() {
		return
	}
	owed := *live.startOwed
	live.startOwed = nil
	if owed.generation != a.Generation {
		return // another start happened meanwhile
	}
	// In a batch its Create waits for the save of its intent: a failed
	// save is retried and fails no start.
	r.batch(func() { r.startAgent(role, owed.resume, owed.state, owed.reason) })
}

// liveOf returns the participant's in-memory process state, made on demand.
func (r *runner) liveOf(role Role) *liveAgent {
	live := r.live[role.index()]
	if live == nil {
		live = newLiveAgent(r.conv.Participant(role).Generation)
		r.live[role.index()] = live
	}
	return live
}

// endAgent ends a participant on purpose: idle or conversation stop (a
// failed Codex start: endCodexStart). It reports whether the participant has ended: only
// when no process of it runs (terminal evidence, never just an
// accepted cancellation). With a process, the intent (Ending) is saved
// first, the cancellation follows, and the process's own end, once its
// output is read, finishes the participant (finishEnding). A failed save
// or cancellation is retried by housekeeping.
func (r *runner) endAgent(role Role, state AgentState, reason string) bool {
	if r.fenced {
		return false
	}
	a := r.conv.Participant(role)
	if a.Ending == nil && !r.hasProcess(role) {
		if a.State != state || a.StateReason != reason {
			r.finishEnd(role, state, reason)
		}
		return true
	}
	action := map[AgentState]string{AgentIdle: endIdle, AgentStopped: endStop}[state]
	if a.Ending == nil || (action == endStop && a.Ending.Action != endStop) {
		a.Ending = &Ending{Generation: a.Generation, ExecutionID: a.ExecutionID, Action: action, Reason: reason, At: r.now()}
		r.liveOf(role).endCanceled = false
		r.dirty = true
		r.save()
	}
	r.cancelEnding(role)
	return false
}

// hasProcess reports a process of the participant that has not ended: one
// whose end was applied is gone, even while what it left (Retiring) or a
// start that waits for that is pending.
func (r *runner) hasProcess(role Role) bool {
	return r.conv.Participant(role).runsProcess()
}

// finishEnd records that the participant ended: its open turn is
// interrupted, and the saved Ending is cleared in the save of the new state.
func (r *runner) finishEnd(role Role, state AgentState, reason string) {
	a := r.conv.Participant(role)
	if state == AgentStopped && r.refused[role.index()] && !r.halfStarts[role.index()] {
		// A start the sandbox refused stored nothing: its intent ends with
		// the stop, so no recovery replays it. One of unknown
		// outcome stays owned until resolved (settleOwnership).
		a.StartArgv, r.refused[role.index()] = nil, false
	}
	if state == AgentStopped {
		endReason := ReasonProcessStopped
		if reason == ReasonSandboxClosed {
			endReason = reason
		}
		r.endSending(role, a.Generation, endReason)
		r.failAccepted(role, "conversation_stopped")
	}
	if a.State == AgentWorking {
		r.closeTurn(role, &turnObservation{Status: "interrupted", concluded: true}, reason)
	}
	a.clearTurn()
	a.forgetProcess()
	a.Ending = nil
	r.dirty = true
	if a.State == state && a.StateReason == reason {
		r.save()
		return
	}
	r.setAgentState(role, state, reason)
}

// cancelEnding asks the runtime to end the process of the saved Ending,
// once that intent is stored (inside a transition: after its save);
// housekeeping retries it until accepted.
func (r *runner) cancelEnding(role Role) {
	if r.applying {
		r.afterSave(func() { r.cancelEnding(role) })
		return
	}
	a, live := r.conv.Participant(role), r.liveOf(role)
	if a.Ending == nil || r.dirty || r.fenced || live.endCanceled {
		return
	}
	cause := execution.CancelUserRequested
	if a.Ending.Action == endIdle {
		cause = execution.CancelPairIdle // reported as such in the execution events
	}
	live.endCanceled = r.cancelExecution(role, a.Ending.ExecutionID, cause)
}

// forgetProcess drops what only the ended process had: its running tools,
// its background work and V1's connection to its journal. Tool and task IDs
// are scoped to the generation (docs/conversation-contract.md), so nothing is
// published for them: the process end itself is the event.
func (a *Participant) forgetProcess() {
	a.ActiveTools, a.Background, a.Stream, a.Confirmed, a.WakeupAt, a.PendingTurn = nil, nil, nil, Confirmation{}, nil, ""
	a.ToolsOverflow, a.BackgroundOverflow, a.Gapped, a.TurnHidden, a.TurnHiddenUntil = false, false, false, false, ""
	a.StartUnknown, a.EndedTurns, a.InterruptNames = false, nil, nil
}

// cancelExecution reports whether the process is no longer V1's to stop: the
// cancellation was accepted, or the execution already ended or is gone.
func (r *runner) cancelExecution(role Role, id string, cause execution.CancelReason) bool {
	if r.fenced {
		return false // another owner decides about the process now
	}
	ctx, cancel := context.WithTimeout(r.ctx, cancelTimeout)
	defer cancel()
	err := r.service.executions.CancelFor(ctx, r.conv.OwnerID, id, cause)
	if err == nil {
		return true
	}
	record, lookupErr := r.service.executions.Lookup(ctx, r.conv.OwnerID, id)
	if errors.Is(lookupErr, execution.ErrNotFound) || (lookupErr == nil && (record.Status.Terminal() || record.Status == execution.StateCanceling)) {
		return true
	}
	r.service.logger.Warn("pair agent cancellation was not accepted; retrying", "pair_id", r.conv.ID, "role", role, "error", err)
	return false
}

// closing reports a terminal pair or one with a stop intent: it takes no new
// work and does not restart processes.
func (r *runner) closing() bool { return r.conv.Status.Terminal() || r.conv.StopStatus != "" }
