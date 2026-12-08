package conversation

import (
	"encoding/json"
	"slices"
	"time"
)

// claudeDelivered applies a Claude replay of a stdin message: the provider
// consumed it. The turn it joined is named only when that is proven: the
// open turn's start listed it, or no output of the open turn was lost (a
// gap may have hidden the end of that turn and the start of the next).
func (r *runner) claudeDelivered(role Role, messageID string) {
	if r.noticeDelivered(role, messageID) {
		return
	}
	a := r.conv.Participant(role)
	entry := r.entry(messageID)
	if entry == nil || entry.To != role || entry.State != MessageSending || entry.Send.Generation != a.Generation {
		return
	}
	turn := ""
	if a.State == AgentWorking && a.TurnID != "" && (slices.Contains(a.TurnMessages, messageID) || !a.TurnGap) {
		turn = a.TurnID
	}
	r.delivered(entry, turn)
}

// claudeReceived records that Claude received a sending message (not that
// it consumed it).
func (r *runner) claudeReceived(role Role, messageID string) {
	if entry := r.entry(messageID); entry != nil && entry.To == role && entry.State == MessageSending && entry.ReceivedAt == nil {
		now := r.now()
		entry.ReceivedAt = &now
		r.dirty = true
	}
}

// codexAnswered applies a Codex answer to a message's turn/start or
// turn/steer, matched by the request ID its sending save reserved in this
// generation (also after a Manager restart, from the journal). It reports
// whether the answer was a message's.
func (r *runner) codexAnswered(role Role, id int64, message *rpcMessage) bool {
	a := r.conv.Participant(role)
	entry := r.sendingByRPC(role, id)
	if entry == nil {
		return false
	}
	if message.Error != nil {
		r.codexRefused(a, entry, message.Error)
		return true
	}
	var result struct {
		TurnID string `json:"turnId"`
		Turn   struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	turn := ""
	if json.Unmarshal(message.Result, &result) == nil {
		switch entry.Send.Method {
		case "turn/start":
			turn = result.Turn.ID
		case "turn/steer":
			if result.TurnID == entry.Send.TargetTurn {
				turn = result.TurnID
			}
		}
	}
	if turn == "" || len(turn) > idLimit {
		// Not an answer V1 can read as this message's: it may have reached
		// the provider, so it is never sent again. A start may still start
		// a turn V1 cannot name.
		if entry.Send.Method == "turn/start" {
			r.startUnknown(entry.To)
		}
		r.unknown(entry, "unreadable_answer")
		return true
	}
	r.codexStartAnswered(entry.To, turn)
	r.delivered(entry, turn)
	return true
}

// sendingByRPC finds role's sending message whose write is request id of
// the current process.
func (r *runner) sendingByRPC(role Role, id int64) *InboxEntry {
	a := r.conv.Participant(role)
	entry := r.sending(role)
	if entry == nil || entry.Send == nil || entry.Send.RPCID != id || entry.Send.Generation != a.Generation || entry.Send.ExecutionID != a.ExecutionID {
		return nil
	}
	return entry
}

// codexRefused applies a Codex refusal of a message's input. Only the
// refusals the protocol probes showed, in their exact form (method, code
// and message), put the message back: no active turn (it is started
// instead), another active turn than the one it named (it is steered into
// that one), and a turn that takes no input (a compaction: the message is
// probed again after a backoff, without spending its budget). A refusal
// moves where the next message goes, never the observed turn. Any other
// error fails it: a JSON-RPC error answer means the input was refused.
func (r *runner) codexRefused(a *Participant, entry *InboxEntry, refusal *rpcError) {
	live := r.live[entry.To.index()]
	steer := entry.Send.Method == "turn/steer"
	if steer && noActiveTurn(refusal) {
		r.noTurnRuns(a, entry.Send.TargetTurn)
	}
	switch active, mismatch := activeTurnMismatch(refusal, entry.Send.TargetTurn); {
	case steer && live != nil && noActiveTurn(refusal):
		none := ""
		live.target = &none
		r.requeue(entry, "no_active_turn")
	case steer && live != nil && mismatch:
		r.codexStartAnswered(entry.To, active)
		live.target = &active // the provider runs it now: the next write steers into it, also when the answer names no turn (StartUnknown)
		r.requeue(entry, "turn_changed")
	case live != nil && notSteerable(entry.Send.Method, refusal) != "":
		r.blockInput(live, notSteerable(entry.Send.Method, refusal))
		entry.Requeues-- // waiting for a compaction is not a failed delivery
		r.requeue(entry, "turn_not_steerable")
	default:
		role := entry.To
		r.service.logger.Warn("conversation message was refused by the provider", "conversation_id", r.conv.ID, "message_id", entry.ID, "code", refusal.Code, "error", refusal.Message)
		r.failEntry(entry.ID, MessageFailed, "delivery_failed")
		r.pump(role)
	}
}

// turnObserved resets what Codex refusals told about the provider's turn
// once a turn start or end is observed: the next message goes by the
// observed turn, and a turn that took no input is evaluated again.
func (r *runner) turnObserved(role Role) {
	if live := r.live[role.index()]; live != nil {
		live.target, live.inputBlocked, live.blockedProbes, live.blockedUntil = nil, "", 0, time.Time{}
		r.stallEnds(r.sending(role)) // the process is busy: a stalled write waits anew
	}
}
