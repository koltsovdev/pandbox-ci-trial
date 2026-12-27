package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// peerReplyTimeout bounds handing one send_to_peer decision to the runtime.
const peerReplyTimeout = 10 * time.Second

type peerRequestEvent struct {
	Type          string    `json:"type"`
	PeerRequestID string    `json:"peer_request_id"`
	DeadlineAt    time.Time `json:"deadline_at"`
	Text          string    `json:"text"`
}

// peerRequest applies one send_to_peer call: V1 checks the limits, labels
// the text and delivers it as ordinary input of the other agent.
func (r *runner) peerRequest(from Role, sequence uint64, data []byte) {
	var request peerRequestEvent
	if json.Unmarshal(data, &request) != nil || request.Type != "peer.request" || request.PeerRequestID == "" {
		return
	}
	if !request.DeadlineAt.After(r.service.now()) {
		return // the runtime already refused it on timeout; never deliver late
	}
	a := r.conv.Participant(from)
	if !r.conv.Paired() {
		return // no peer channel is configured without a partner
	}
	if decision, seen := a.peerOutcome(request.PeerRequestID); seen {
		// Replayed after a Manager restart: the runtime may still wait for the answer.
		r.replyPeer(from, a.ExecutionID, request.PeerRequestID, decision)
		return
	}
	if a.peerBacklogFull() {
		// Not remembered, so the bound holds: a replay reaches this request
		// with the same full backlog and refuses it again.
		decision := execution.PeerDecision{Code: "peer_backlog", Message: "Too many messages wait behind unfinished output; try again later."}
		r.emit(EventMessageRefused, from, map[string]any{"from": string(from), "to": string(from.Other()), "code": decision.Code, "reason": decision.Message})
		r.replyPeer(from, a.ExecutionID, request.PeerRequestID, decision)
		return
	}
	r.touch()
	code, reason := r.peerRefusal(from, request.Text)
	if code == "" {
		r.acceptPeer(from, sequence, request)
		return
	}
	decision := execution.PeerDecision{Code: code, Message: reason}
	a.rememberPeer(request.PeerRequestID, sequence, decision)
	executionID := a.ExecutionID
	r.afterSave(func() { r.replyPeer(from, executionID, request.PeerRequestID, decision) })
	r.emit(EventMessageRefused, from, map[string]any{"from": string(from), "to": string(from.Other()), "code": code, "reason": reason})
}

// peerRefusal applies the message policy in its documented order and returns
// why a request is refused (no code: accepted). Only technical guards refuse:
// nothing here pauses the pair or waits for the user.
func (r *runner) peerRefusal(from Role, text string) (code, reason string) {
	to := from.Other()
	recipient := r.conv.Participant(to)
	switch {
	case r.conv.Status != StatusActive || r.closing():
		return "pair_stopped", "The pair is not active."
	case strings.TrimSpace(text) == "":
		return "empty_message", "The message is empty."
	case utf8.RuneCountInString(text) > maxMessageChars:
		return "message_too_long", fmt.Sprintf("The message has %d characters; the limit is %d. Shorten it.", utf8.RuneCountInString(text), maxMessageChars)
	case recipient.State == AgentUnavailable || recipient.State == AgentStopped:
		// A restarting recipient comes back on its own: the message waits in
		// its inbox, bounded by queue_limit below. One that is
		// unavailable is not woken by its partner (that would bypass the
		// restart budget).
		return "peer_unavailable", fmt.Sprintf("%s is unavailable right now; continue on your own.", agentLabel(recipient.Spec.Kind))
	}
	if held := r.heldPartnerMessages(from); held >= messageQueueLimit {
		return "rate_queue_full", fmt.Sprintf("%d of your messages already wait for the limit of %d messages per minute; they will be delivered in order. Send more once they are delivered.", held, messagesPerMinute)
	}
	count, bytes := r.unconfirmedSize(to)
	// queue_limit bounds what waits for a recipient that takes no input now
	// (starting, resuming, ending, ended: what keeps pump from handing
	// over), as the pair's resume queue did.
	// It counts every unconfirmed message to it, a user's and the one in
	// flight too; the inbox bound below holds always.
	waits := !recipient.accepting() || recipient.ProcessEnded
	if (waits && count >= messageQueueLimit) || count >= inboxMessages || bytes+len(text) > inboxBytes || r.finishedCount() >= finishedAdmission {
		return "queue_full", fmt.Sprintf("%d messages already wait for %s; try again later.", count, agentLabel(recipient.Spec.Kind))
	}
	return "", ""
}

// heldPartnerMessages counts sender's accepted partner messages that wait
// for messages_per_minute: those past what the sender may still hand over
// in the current window. A message waiting only for the one in flight is
// not held.
func (r *runner) heldPartnerMessages(sender Role) int {
	accepted := 0
	for _, entry := range r.conv.Inbox {
		if entry.From == sender && entry.State == MessageAccepted && !entry.RateCounted {
			accepted++
		}
	}
	return max(0, accepted-max(0, messagesPerMinute-len(r.recentPeerSends(sender, r.service.now()))))
}

// acceptPeer admits an accepted request as a message to the partner: its
// payload is stored first (its ID and reference follow from the request,
// so a replay of the request finds the same one), then the entry, the
// remembered decision and its events are saved with the output chunk; only
// then is the caller answered and the message handed on (pump).
func (r *runner) acceptPeer(from Role, sequence uint64, request peerRequestEvent) {
	a, to := r.conv.Participant(from), from.Other()
	recipient := r.conv.Participant(to)
	id := peerMessageID(r.conv.ID, a.ExecutionID, request.PeerRequestID)
	payload := MessagePayload{ConversationID: r.conv.ID, MessageID: id, Ref: peerPayloadRef, To: to, From: from, Delivery: DeliverySteer,
		Text: request.Text, CreatedAt: r.now()}
	if code, reason := r.storePeerPayload(payload); code != "" {
		decision := execution.PeerDecision{Code: code, Message: reason}
		a.rememberPeer(request.PeerRequestID, sequence, decision)
		executionID := a.ExecutionID
		r.afterSave(func() { r.replyPeer(from, executionID, request.PeerRequestID, decision) })
		r.emit(EventMessageRefused, from, map[string]any{"from": string(from), "to": string(to), "code": code, "reason": reason})
		return
	}
	r.conv.MessageSeq++
	r.conv.Inbox = append(r.conv.Inbox, InboxEntry{ID: id, To: to, From: from, Seq: r.conv.MessageSeq, State: MessageAccepted, Revision: 1,
		PayloadRef: payload.Ref, Delivery: payload.Delivery, Bytes: payload.size(), AcceptedAt: r.now()})
	accepted := execution.PeerDecision{OK: true, MessageID: id}
	a.rememberPeer(request.PeerRequestID, sequence, accepted)
	executionID := a.ExecutionID
	r.afterSave(func() {
		r.replyPeer(from, executionID, request.PeerRequestID, accepted)
		r.wake(to, true)
	})
	r.emit(EventMessage, from, map[string]any{"message_id": id, "from": string(from), "to": string(to),
		"from_agent": a.Spec.Kind, "to_agent": recipient.Spec.Kind, "text": request.Text})
}

// peerPayloadRef is the reference of a partner message's only payload: a
// partner message is never edited.
const peerPayloadRef = "peer"

// storePeerPayload stores a partner message's payload. A payload stored by
// an earlier reading of the same request is that message when its content
// agrees. A store that does not answer refuses the request (the decision
// is remembered, so a replay never accepts what was refused).
func (r *runner) storePeerPayload(payload MessagePayload) (code, reason string) {
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	inserted, err := r.service.repository.InsertMessagePayload(ctx, payload)
	if err == nil && !inserted {
		stored, readErr := r.service.repository.MessagePayload(ctx, payload.ConversationID, payload.MessageID, payload.Ref)
		if readErr == nil && stored.Text == payload.Text && stored.From == payload.From && stored.To == payload.To {
			return "", ""
		}
		err = errors.Join(errors.New("stored partner message differs"), readErr)
	}
	if err != nil {
		r.service.logger.Warn("conversation partner message was not stored", "conversation_id", r.conv.ID, "message_id", payload.MessageID, "error", err)
		return "store_unavailable", "The message could not be stored; try again later."
	}
	return "", ""
}

func (r *runner) replyPeer(from Role, executionID, requestID string, decision execution.PeerDecision) {
	if r.fenced {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, peerReplyTimeout)
	defer cancel()
	accepted, err := r.service.executions.ReplyPeer(ctx, r.conv.OwnerID, executionID, requestID, decision)
	if err != nil || !accepted {
		// The runtime already answered the caller (timeout: status unknown, do
		// not resend); the decision stands and is not applied again.
		r.service.logger.Warn("pair peer decision was not delivered", "pair_id", r.conv.ID, "role", from, "accepted", accepted, "error", err)
	}
}
