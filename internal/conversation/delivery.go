package conversation

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// inputTimeout bounds one write to a live process stdin.
const inputTimeout = 20 * time.Second

// queuedMessage is one V1 system notice handed to a process. Messages of
// the user and the partner go through the inbox (pump) instead.
type queuedMessage struct {
	id   string
	text string // exactly what the receiving agent reads
	// fromPeer: not user input; it is not marked as human input.
	fromPeer bool
}

func (r *runner) write(role Role, data []byte) error {
	if r.fenced {
		return ErrConflict // another owner runs the process now
	}
	a := r.conv.Participant(role)
	ctx, cancel := context.WithTimeout(r.ctx, inputTimeout)
	defer cancel()
	return r.service.executions.Input(ctx, r.conv.OwnerID, a.ExecutionID, data)
}

// send writes one notice to role's process. Inside a transition the write
// waits for that transition's save; a notice whose process stopped
// accepting or ended meanwhile is not written (its owner retries it).
func (r *runner) send(role Role, message queuedMessage) {
	if !r.applying {
		r.writeMessage(role, message)
		return
	}
	generation := r.conv.Participant(role).Generation
	r.afterSave(func() {
		if r.fenced || r.closing() {
			return
		}
		a, live := r.conv.Participant(role), r.live[role.index()]
		if a.Generation == generation && a.accepting() && !a.ProcessEnded && live != nil && live.generation == generation {
			r.writeMessage(role, message)
		}
	})
}

// noticeHeld puts back a notice an open operation keeps from role's
// process, before any byte of it was written: due again, without spending
// a retry. It reports whether it did.
func (r *runner) noticeHeld(role Role, messageID string) bool {
	if messageID == "" || r.inputHeld(role) == "" {
		return false
	}
	r.noticeWaits(role, messageID)
	r.save()
	return true
}

// writeMessage writes one notice to role's live process now.
func (r *runner) writeMessage(role Role, message queuedMessage) {
	if r.noticeHeld(role, message.id) {
		return
	}
	a := r.conv.Participant(role)
	// Input in flight to the process again: a stalled write waits anew,
	// and it may start a turn.
	r.stallEnds(r.sending(role))
	r.workMayStart(role)
	if a.Spec.Kind == agents.Codex {
		if target := r.dispatchTarget(role); target != "" {
			r.codexSend(role, "turn/steer", codexTurnSteer(a.ConversationID, target, message.id, message.text), rpcPending{purpose: "steer", message: message, target: target})
		} else {
			r.codexSend(role, "turn/start", codexTurnStart(a.ConversationID, message.id, message.text), rpcPending{purpose: "start", message: message})
		}
		return
	}
	if err := r.write(role, claudeInput(a.ConversationID, message.id, message.text, message.fromPeer)); err != nil {
		r.noticeUndelivered(role, message.id, definiteInputFailure(err))
	}
}

// discardPending drops messages a release before the durable inbox kept in
// Conversation.Pending, publishes message.dropped for each and returns how
// many came from the other agent.
func (r *runner) discardPending(role Role, messageIDs []string, reason string) int {
	fromPeer := 0
	for _, messageID := range messageIDs {
		for index, pending := range r.conv.Pending {
			if pending.ID == messageID {
				r.conv.Pending = append(r.conv.Pending[:index], r.conv.Pending[index+1:]...)
				if pending.FromPeer {
					fromPeer++
				}
				r.record(EventMessageDropped, pending.To, map[string]any{"message_id": messageID, "to": string(pending.To), "reason": reason})
				break
			}
		}
	}
	return fromPeer
}
