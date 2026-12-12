package conversation

import (
	"encoding/json"
	"slices"
	"time"
)

// rpcPending is a Codex request of the handshake or of a notice; a
// message's request is known by its SendDescriptor instead.
type rpcPending struct {
	purpose string // initialize | thread | inject | start | steer | terminals
	// method is the request's JSON-RPC method (codexSend sets it).
	method   string
	message  queuedMessage
	attempts int
	// target is the turn a steer expected.
	target string
	// epoch is the process's activity when an inspection was reserved.
	epoch uint64
}

// codexSend writes one request once the ID it reserves (Participant.RPCNext)
// is saved: an answer read after a Manager restart names one request only.
func (r *runner) codexSend(role Role, method string, params any, pending rpcPending) {
	if !r.applying {
		r.batch(func() { r.codexSend(role, method, params, pending) })
		return
	}
	live, a := r.live[role.index()], r.conv.Participant(role)
	a.RPCNext++
	id := a.RPCNext
	r.dirty = true
	pending.method = method
	live.rpc[id] = pending
	if open := a.openNotice(pending.message.id); open != nil {
		// Handed to this process together with the request that carries it.
		now := r.now()
		open.SentTo, open.SentRPC, open.SentMethod, open.HandedAt = a.Generation, id, method, &now
		open.SentTarget, open.SentAttempts = pending.target, pending.attempts
		delete(live.noticesHanded, open.ID) // SentTo holds it from now on
	}
	r.effect(role, func() {
		if pending.message.id != "" && r.inputHeld(role) != "" {
			// A notice an operation accepted since its reservation holds:
			// never written, so due again (also a reroute of a refusal).
			delete(live.rpc, id)
			r.noticeHeld(role, pending.message.id)
			return
		}
		if err := r.write(role, codexRequest(id, method, params)); err != nil {
			delete(live.rpc, id)
			if method == "turn/start" && pending.message.id != "" && !definiteInputFailure(err) {
				r.startUnknown(role) // it may have been written: its answer can no longer be matched
			}
			if pending.message.id != "" {
				r.noticeUndelivered(role, pending.message.id, definiteInputFailure(err))
			}
			if pending.handshake() {
				r.codexStartFailed(role, startFailure{reason: "handshake_failed", phase: startPhase(method), request: id})
			}
			return
		}
		if pending.handshake() {
			r.armHandshake(role, live, id)
		}
	})
}

// startFailure is a failed Codex start: why (reason), at which step of
// the handshake (phase, startPhase) and in which request (its JSON-RPC ID).
type startFailure struct {
	reason, phase string
	request       int64
}

// startPhase names the handshake step of a request's method.
func startPhase(method string) string {
	switch method {
	case "thread/start":
		return "thread_start"
	case "thread/resume", codexInjectMethod:
		// A messenger notice is part of the resume.
		return "thread_resume"
	}
	return "initialize"
}

// retryableStart reports a failed start that the next process may not
// repeat: no answer, a failed write, a refused initialize. A
// refused thread/start or thread/resume is the provider's answer: final.
func retryableStart(reason string) bool {
	return reason == "handshake_timeout" || reason == "handshake_failed" || reason == "initialize_failed" || reason == "handshake_reply_too_large"
}

func (r *runner) codexStartFailed(role Role, failure startFailure) {
	r.effect(role, func() { r.batch(func() { r.endCodexStart(role, failure) }) })
}

// endCodexStart ends a Codex process whose handshake failed, one
// transition: the intent (Ending, with the failure) and the state shown
// meanwhile are saved before the process is canceled; its confirmed end
// finishes it (finishEnding). A retryable failure within the restart budget
// restarts it (restarting, the failure's reason) and keeps its accepted
// messages; any other, or one past the budget, makes the participant
// unavailable and drops them. An ending already saved, an end already
// applied or a stop decides what follows instead.
func (r *runner) endCodexStart(role Role, failure startFailure) {
	a := r.conv.Participant(role)
	if a.Ending != nil || !r.hasProcess(role) || r.closing() {
		return
	}
	action, state, retry := endUnavailable, AgentUnavailable, false
	if retryableStart(failure.reason) && r.spendRestart(a) {
		// Save a restart that older releases can also complete.
		action, state, retry = endRestart, AgentRestarting, true
	} else {
		r.failAccepted(role, "agent_unavailable")
	}
	a.Ending = &Ending{Generation: a.Generation, ExecutionID: a.ExecutionID, Action: action, Reason: failure.reason,
		Phase: failure.phase, Request: failure.request, Retry: retry, At: r.now()}
	r.liveOf(role).endCanceled = false
	r.changeAgentState(role, state, failure.reason, map[string]any{"phase": failure.phase, "execution_id": a.ExecutionID})
	r.cancelEnding(role)
}

func (r *runner) codexResponse(role Role, message *rpcMessage) {
	live := r.live[role.index()]
	id, ok := rpcID(message.ID)
	if !ok || live == nil {
		return
	}
	pending, ok := live.rpc[id]
	if !ok {
		// An operation's or a message's request, a notice a previous
		// Manager sent, or nothing.
		if r.codexOperationAnswered(role, id, message) {
			return
		}
		if !r.codexAnswered(role, id, message) {
			r.noticeAnswered(role, id, message)
		}
		return
	}
	delete(live.rpc, id)
	if pending.handshake() {
		stopHandshake(live)
	}
	switch pending.purpose {
	case "initialize", "thread", "inject":
		if r.conv.Participant(role).Ending != nil {
			return // Ending suppresses new work
		}
		switch pending.purpose {
		case "initialize":
			r.codexInitialized(role, id, message)
		case "thread":
			r.codexThreadOpened(role, startFailure{phase: startPhase(pending.method), request: id}, message)
		default:
			r.codexNoticeInjected(role, message)
		}
	case "steer", "start":
		r.codexNoticeAnswered(role, message, pending)
	case "terminals":
		r.terminalsAnswered(role, id, pending, message)
	}
}

// noticeAnswered applies the answer to a notice's request that this
// process's open notice names (sent before a Manager restart).
func (r *runner) noticeAnswered(role Role, id int64, message *rpcMessage) {
	a := r.conv.Participant(role)
	for _, open := range a.Notices {
		if open.SentRPC != id || open.SentTo != a.Generation {
			continue
		}
		pending := rpcPending{purpose: "start", message: queuedMessage{id: open.ID, text: open.Text, fromPeer: true},
			target: open.SentTarget, attempts: open.SentAttempts}
		if open.SentMethod == "turn/steer" {
			pending.purpose = "steer"
		}
		r.codexNoticeAnswered(role, message, pending)
		return
	}
}

// codexNoticeAnswered applies the answer to a notice's turn/start or
// turn/steer. Ending suppresses new work (fallbacks), not the receipt of
// input already sent: a successful start or steer still delivers its
// notice; a refused one is settled with the ending.
func (r *runner) codexNoticeAnswered(role Role, message *rpcMessage, pending rpcPending) {
	if r.conv.Participant(role).Ending != nil && message.Error != nil {
		return
	}
	if pending.purpose == "steer" {
		r.codexSteered(role, message, pending)
		return
	}
	r.codexTurnStarted(role, message, pending)
}

// codexDeliveryRetries bounds the turn/start <-> turn/steer fallbacks of one message.
const codexDeliveryRetries = 2

func (r *runner) codexInitialized(role Role, id int64, message *rpcMessage) {
	if message.Error != nil {
		r.codexStartFailed(role, startFailure{reason: "initialize_failed", phase: "initialize", request: id})
		return
	}
	r.effect(role, func() {
		a, other := r.conv.Participant(role), r.partner(role)
		if err := r.write(role, codexNotification("initialized")); err != nil {
			r.codexStartFailed(role, startFailure{reason: "handshake_failed", phase: "initialize", request: id})
			return
		}
		method := "thread/start"
		if a.ConversationID != "" {
			method = "thread/resume"
		}
		params := codexThreadParams(a, other, a.ProcessKey, r.startTools(role))
		applyControlledThreadParams(r.conv.ControlledTurn, params, forProcess)
		r.codexSend(role, method, params, rpcPending{purpose: "thread"})
	})
}

// codexThreadOpened applies the answer to thread/start or thread/resume;
// failure names that request, for a refusal.
func (r *runner) codexThreadOpened(role Role, failure startFailure, message *rpcMessage) {
	a := r.conv.Participant(role)
	var result struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
		// What the thread runs with, as the app-server resolved it; null is
		// "none", a missing field is unreported.
		Model           json.RawMessage `json:"model"`
		ReasoningEffort json.RawMessage `json:"reasoningEffort"`
		ServiceTier     json.RawMessage `json:"serviceTier"`
	}
	if message.Error == nil && json.Unmarshal(message.Result, &result) == nil && result.Thread.ID != "" && len(result.Thread.ID) <= idLimit &&
		(a.ConversationID == "" || result.Thread.ID == a.ConversationID) {
		a.ConversationID, a.ConversationStarted = result.Thread.ID, true
		a.Confirmed = Confirmation{Model: reported(result.Model), Effort: reported(result.ReasoningEffort), ServiceTier: reported(result.ServiceTier)}
		if !r.injectCodexNotice(role) {
			r.becomeReady(role, a.StateReason)
		}
		return
	}
	r.service.logger.Warn("pair Codex thread did not open", "pair_id", r.conv.ID, "role", role, "error", message.Error)
	failure.reason = "thread_failed"
	if a.ConversationID != "" {
		// Never continued in a new thread on its own.
		failure.reason = "resume_failed"
	}
	r.codexStartFailed(role, failure)
}

// reported reads one nullable string a provider reported: nil when the
// field is absent or malformed, "" for null.
func reported(raw json.RawMessage) *string {
	if len(raw) == 0 {
		return nil
	}
	value := ""
	if string(raw) != "null" && json.Unmarshal(raw, &value) != nil {
		return nil
	}
	if len(value) > nameLimit {
		return nil // not stored rewritten: unreported
	}
	return &value
}

// codexSteered and codexTurnStarted settle a notice's request. Refusals
// are read like a message's (codexRefused), in their probed form only: they
// move the dispatch target, never the observed turn; a turn that takes no
// input makes the notice wait; any other refusal is a definite non-delivery.
func (r *runner) codexSteered(role Role, message *rpcMessage, pending rpcPending) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if message.Error == nil {
		var result struct {
			TurnID string `json:"turnId"`
		}
		if json.Unmarshal(message.Result, &result) == nil && result.TurnID != "" && result.TurnID == pending.target {
			r.codexStartAnswered(role, result.TurnID)
		}
		r.noticeDelivered(role, pending.message.id)
		return
	}
	if noActiveTurn(message.Error) {
		r.noTurnRuns(a, pending.target) // also with no retry left
	}
	retry := live != nil && pending.attempts < codexDeliveryRetries
	switch active, mismatch := activeTurnMismatch(message.Error, pending.target); {
	case retry && noActiveTurn(message.Error):
		none := ""
		live.target = &none
		pending.attempts, pending.purpose, pending.target = pending.attempts+1, "start", ""
		r.codexSend(role, "turn/start", codexTurnStart(a.ConversationID, pending.message.id, pending.message.text), pending)
	case retry && mismatch:
		r.codexStartAnswered(role, active)
		pending.attempts, pending.target = pending.attempts+1, active
		r.codexSend(role, "turn/steer", codexTurnSteer(a.ConversationID, active, pending.message.id, pending.message.text), pending)
	case live != nil && notSteerable("turn/steer", message.Error) != "":
		r.blockInput(live, notSteerable("turn/steer", message.Error))
		r.noticeWaits(role, pending.message.id)
	default:
		r.noticeUndelivered(role, pending.message.id, true)
	}
}

func (r *runner) codexTurnStarted(role Role, message *rpcMessage, pending rpcPending) {
	live := r.live[role.index()]
	if message.Error != nil {
		if kind := notSteerable("turn/start", message.Error); live != nil && kind != "" {
			r.blockInput(live, kind)
			r.noticeWaits(role, pending.message.id)
			return
		}
		r.noticeUndelivered(role, pending.message.id, true)
		return
	}
	var result struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if json.Unmarshal(message.Result, &result) == nil && result.Turn.ID != "" && len(result.Turn.ID) <= idLimit {
		r.codexStartAnswered(role, result.Turn.ID)
	} else {
		// An answer V1 cannot read: the start may still start a turn V1
		// cannot name.
		r.startUnknown(role)
	}
	r.noticeDelivered(role, pending.message.id)
}

// codexStartAnswered applies a turn the provider named running (a
// turn/start or turn/steer answer, a refusal naming the active turn): the
// steer target from now on. The observed turn changes only by observation:
// while another turn is open (its end not seen) only the dispatch target
// moves; turn/started opens the new turn with the provider's start time.
// Until then a ready participant keeps it as a running turn whose start it
// did not see (answeredTurn): its end, the next turn's start or the
// process's end settles it.
func (r *runner) codexStartAnswered(role Role, turn string) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if slices.Contains(a.EndedTurns, turn) || (a.StartUnknown && turn != a.TurnID) {
		// Read after its turn's end (no turn of it runs), or while V1
		// cannot tell an ended turn from a running one (StartUnknown): it
		// names no turn; an observed turn/started does.
		return
	}
	if a.TurnHidden && a.TurnHiddenUntil != turn {
		// The provider answered after all it printed before, a lost
		// stretch included: turn runs, so its end shows nothing the gap
		// hid runs (hiddenTurnEnded).
		a.TurnHiddenUntil, r.dirty = turn, true
	}
	if a.State == AgentWorking && a.TurnID != "" && a.TurnID != turn {
		if live != nil {
			live.target = &turn
		}
		if a.PendingTurn != turn {
			a.PendingTurn, r.dirty = turn, true // which turn runs is not known now
		}
		return
	}
	a.TurnID = turn
	if live != nil {
		live.target = nil
	}
}

// dispatchTarget is the turn role's next Codex input steers into ("": it
// starts a turn): the observed turn, unless a refusal or an answer named
// another one since.
func (r *runner) dispatchTarget(role Role) string {
	if live := r.live[role.index()]; live != nil && live.target != nil {
		return *live.target
	}
	return r.conv.Participant(role).TurnID
}

// blockInput records a turn that takes no input: input waits and probes
// again after a growing backoff, until a turn start or end is observed.
func (r *runner) blockInput(live *liveAgent, kind string) {
	live.inputBlocked = kind
	live.blockedProbes++
	live.blockedUntil = r.service.now().Add(blockedBackoff(live.blockedProbes))
}

// inputWaits: role's process takes no new input now (a turn that takes
// none, before its probe; a closed stdin; a refused write, before its
// backoff; an open operation, inputHeld).
func (r *runner) inputWaits(role Role) bool {
	live := r.live[role.index()]
	if live == nil {
		return false
	}
	if r.inputHeld(role) != "" {
		return true // tried again once the operation settled (settleOperation)
	}
	now := r.service.now()
	return (live.inputBlocked != "" && now.Before(live.blockedUntil)) || live.inputClosed || now.Before(live.writeRetryAt)
}

// codexHandshakeTimeout bounds each Codex handshake request (initialize,
// thread/start or thread/resume, a messenger notice): an app-server that
// does not answer is restarted within the restart budget (endCodexStart),
// then the agent is unavailable instead of starting forever.
const codexHandshakeTimeout = 60 * time.Second

func (p rpcPending) handshake() bool {
	return p.purpose == "initialize" || p.purpose == "thread" || p.purpose == "inject"
}

// armHandshake starts the reply deadline of one handshake request.
func (r *runner) armHandshake(role Role, live *liveAgent, id int64) {
	stopHandshake(live)
	generation := live.generation
	live.handshake = time.AfterFunc(codexHandshakeTimeout, func() {
		r.post(r.ctx, func() { r.handshakeExpired(role, generation, id) })
	})
}

func stopHandshake(live *liveAgent) {
	if live != nil && live.handshake != nil {
		live.handshake.Stop()
		live.handshake = nil
	}
}

// failOversizedCodexReply ends the handshake only for a reply matched to
// this generation's pending handshake request. The output gap is recorded
// separately and carries no information about which request was lost.
func (r *runner) failOversizedCodexReply(role Role, live *liveAgent, line []byte, complete bool) {
	if live.handshake == nil {
		return
	}
	id, ok := oversizedCodexReplyID(line, complete)
	pending := live.rpc[id]
	if !ok || !pending.handshake() {
		return
	}
	delete(live.rpc, id)
	stopHandshake(live)
	r.codexStartFailed(role, startFailure{reason: "handshake_reply_too_large", phase: startPhase(pending.method), request: id})
}

// handshakeExpired gives up a start whose handshake request is still pending.
func (r *runner) handshakeExpired(role Role, generation int, id int64) {
	_, live, ok := r.current(role, generation)
	if !ok || r.closing() {
		return
	}
	pending, ok := live.rpc[id]
	if !ok {
		return
	}
	delete(live.rpc, id)
	live.handshake = nil
	r.codexStartFailed(role, startFailure{reason: "handshake_timeout", phase: startPhase(pending.method), request: id})
}
