package conversation

import (
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/agents"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// systemNoticeLabel is the first line of every V1 system notice. The pair
// instructions name it, so an agent tells a notice from user input and from
// its partner, whose messages always start with the sender label instead.
const systemNoticeLabel = "[Pandbox system notice]"

// Notice reasons, published in agent.notice.
const (
	noticePartnerUnavailable = "partner_unavailable"
	noticeMessageDropped     = "message_dropped"
	noticeMessagingResumed   = "messaging_resumed"
	noticeOutOfMemory        = "process_out_of_memory"
)

// memoryNoticeText is fixed: the kernel's count names no process, command
// or limit, so the notice blames none.
const memoryNoticeText = "The kernel stopped a process in this room for lack of memory. Check the result and reduce parallelism before retrying."

// memoryNoticePause bounds the memory notices to one agent.
const memoryNoticePause = 5 * time.Minute

// memoryKilled tells a working agent that the kernel stopped a process in
// its sandbox for lack of memory, at most once per memoryNoticePause. An
// agent that is not working is not told: the notice must not wake it.
func (r *runner) memoryKilled(role Role) {
	live := r.liveOf(role)
	if r.conv.Participant(role).State != AgentWorking || (!live.memoryNoticeAt.IsZero() && r.now().Sub(live.memoryNoticeAt) < memoryNoticePause) {
		return
	}
	live.memoryNoticeAt = r.now()
	r.notice(role, noticeOutOfMemory, memoryNoticeText)
}

// maxOpenNotices bounds the notices one agent has not confirmed yet; the
// oldest is given up beyond it.
const maxOpenNotices = 8

// maxNoticeRetries bounds the resends of one notice whose input the
// provider definitely did not accept within one process generation.
const maxNoticeRetries = 5

// notice owes one agent a short V1 system notice and hands it over as soon
// as the agent accepts input, so it does not wait for an answer that will
// not come. Only a running or starting agent gets one: an idle,
// unavailable or stopped agent waits for nothing, and a notice must not wake
// it. The obligation is saved with the agent, so it survives a Manager
// restart. agent.notice records the attempt; agent.notice.delivered the
// handoff.
func (r *runner) notice(to Role, reason, text string) {
	if r.owe(to, reason, text) {
		r.save()
		r.sendNotices(to)
	}
}

// owe records the obligation and its agent.notice event without saving, so
// a caller saves it in the same snapshot as the transition that requires it. A crash cannot keep the transition and
// lose the notice. It
// reports whether the agent is owed a notice at all.
func (r *runner) owe(to Role, reason, text string) bool {
	if r.closing() || r.conv.Status != StatusActive {
		return false
	}
	a := r.conv.Participant(to)
	switch a.State {
	case AgentReady, AgentWorking, AgentStarting, AgentRestarting:
	default:
		return false
	}
	text = systemNoticeLabel + "\n" + text
	id := newMessageID()
	// A notice is not an accepted message: it is never pending and never
	// itself reported as dropped, so no notice follows a notice.
	open := append(append([]OpenNotice(nil), a.Notices...), OpenNotice{ID: id, Reason: reason, Text: text})
	if len(open) > maxOpenNotices {
		r.service.logger.Warn("pair system notice given up", "pair_id", r.conv.ID, "role", to, "reason", open[0].Reason)
		if open[0].SentMethod == "turn/start" && open[0].SentTo == a.Generation {
			r.startUnknown(to) // handed to this process: its answer can no longer be matched
		}
		open = open[1:]
	}
	a.Notices = open
	r.record(EventAgentNotice, to, map[string]any{"message_id": id, "to": string(to), "reason": reason, "text": text})
	return true
}

// sendNotices hands every open notice the current process generation has not
// received yet to a role that accepts input. Housekeeping calls it too, so a
// notice whose input was definitely refused is retried by the same process.
func (r *runner) sendNotices(role Role) {
	a := r.conv.Participant(role)
	if !a.accepting() || r.closing() || r.inputWaits(role) {
		return
	}
	// A Claude handoff is one transition: its marks are saved before any
	// write, and nothing is written when that save fails. Each Codex notice
	// is reserved with its request in a save of its own (codexSend).
	handOver := r.batch
	if a.Spec.Kind == agents.Codex {
		handOver = func(fn func()) { fn() }
	}
	handOver(func() {
		live := r.liveOf(role)
		var due []queuedMessage
		for index := range a.Notices {
			open := &a.Notices[index]
			if open.SentTo == a.Generation || live.noticesHanded[open.ID] {
				continue
			}
			if a.Spec.Kind == agents.Codex {
				// Marked with the request that carries it (codexSend), each in
				// its own save: a mark without its request would wait for an
				// answer to nothing. Until then this memory mark holds it.
				live.noticesHanded[open.ID] = true
			} else {
				now := r.now()
				open.SentTo, open.HandedAt = a.Generation, &now
			}
			due = append(due, queuedMessage{id: open.ID, text: open.Text, fromPeer: true})
		}
		if len(due) == 0 {
			return
		}
		r.dirty = true
		for _, message := range due {
			r.send(role, message)
		}
	})
}

// noticesUnsettled reports a notice role's process may still act on: due
// and not handed yet, or handed within inputStallLimit and not confirmed.
// Until it settles, the process is not quiet (the idle stop would drop it).
func (r *runner) noticesUnsettled(role Role) bool {
	for _, open := range r.conv.Participant(role).Notices {
		if open.HandedAt == nil || r.service.now().Sub(*open.HandedAt) < inputStallLimit {
			return true
		}
	}
	return false
}

// noticeWaits makes a notice that a turn without input refused due again,
// without spending a retry: it is sent once the process takes input.
func (r *runner) noticeWaits(role Role, messageID string) {
	if open := r.conv.Participant(role).openNotice(messageID); open != nil {
		open.SentTo, open.HandedAt = 0, nil
		r.dirty = true
	}
	r.noticeDue(role, messageID)
}

// noticeDue lets sendNotices hand a notice to the same process again.
func (r *runner) noticeDue(role Role, messageID string) {
	if live := r.live[role.index()]; live != nil {
		delete(live.noticesHanded, messageID)
	}
}

// openNotice is the open notice with messageID, nil when there is none.
func (a *Participant) openNotice(messageID string) *OpenNotice {
	if messageID == "" {
		return nil
	}
	for index := range a.Notices {
		if a.Notices[index].ID == messageID {
			return &a.Notices[index]
		}
	}
	return nil
}

// noticeUndelivered handles input of an open notice that did not reach the
// provider and reports whether messageID was a notice. A definite refusal
// makes it due again for this generation, at most maxNoticeRetries times;
// an ambiguous one (the write may have arrived) waits for the confirmation
// or the next generation, so accepted input is not duplicated.
func (r *runner) noticeUndelivered(role Role, messageID string, definite bool) bool {
	a := r.conv.Participant(role)
	for index := range a.Notices {
		open := &a.Notices[index]
		if open.ID != messageID {
			continue
		}
		if !definite {
			return true
		}
		open.Retries++
		if open.Retries > maxNoticeRetries {
			r.service.logger.Warn("pair system notice given up after retries", "pair_id", r.conv.ID, "role", role, "reason", open.Reason)
			a.Notices = append(a.Notices[:index:index], a.Notices[index+1:]...)
		} else {
			open.SentTo, open.HandedAt = 0, nil
		}
		r.noticeDue(role, messageID)
		r.dirty = true
		return true
	}
	return false
}

// definiteInputFailure reports whether an input error means the input
// certainly did not reach the process (refused before it was sent, or
// explicitly by the runtime). Any other error, such as a transport failure
// or timeout after the request was sent, may hide an accepted write.
func definiteInputFailure(err error) bool { return errors.Is(err, execution.ErrInputNotDelivered) }

// noticeDelivered closes an open notice the provider confirmed.
func (r *runner) noticeDelivered(role Role, messageID string) bool {
	a := r.conv.Participant(role)
	for index, open := range a.Notices {
		if open.ID == messageID {
			a.Notices = append(a.Notices[:index:index], a.Notices[index+1:]...)
			r.emit(EventAgentNoticeDelivered, role, map[string]any{"message_id": messageID, "to": string(role)})
			return true
		}
	}
	return false
}

// forgetNotices drops the notices of an agent that stopped waiting: idle,
// unavailable or stopped. A later resume starts without stale notices. The
// change is marked unsaved, so it reaches storage even without another event.
func (r *runner) forgetNotices(role Role) {
	a := r.conv.Participant(role)
	if len(a.Notices) > 0 {
		a.Notices = nil
		r.dirty = true
	}
}

// oweMessagingResumed owes both live agents of a pair an older V1 saved
// paused the notice that messaging works again, so a conversation that waited
// for the pause to end continues without a new user or partner message. The
// caller saves it with the cleared pause and hands it over after the reattach.
func (r *runner) oweMessagingResumed() {
	for _, role := range r.conv.Roles() {
		r.owe(role, noticeMessagingResumed, "Messages between you and your partner work again: Pandbox no longer pauses a pair at a message limit. "+
			"If you stopped or waited because of the pause, continue the task now and send your partner again what it was refused.")
	}
}

// owePartnerUnavailable owes role's partner the notice that role became
// unavailable; setAgentState saves it with that state.
func (r *runner) owePartnerUnavailable(role Role, reason string) {
	if !r.conv.Paired() {
		return
	}
	r.owe(role.Other(), noticePartnerUnavailable, fmt.Sprintf(
		"Your partner %s is unavailable (%s). Your messages to it are not delivered and it will not answer. Continue on your own.",
		agentLabel(r.conv.Participant(role).Spec.Kind), humanReason(reason)))
}

// partnerUnavailable runs once that state is saved: the owed notice is
// handed over (the messages to role failed with that state).
func (r *runner) partnerUnavailable(role Role) {
	if !r.conv.Paired() {
		return
	}
	r.sendNotices(role.Other())
}

// noticeDropped tells sender that count of its accepted messages will not
// reach its partner. A drop because the partner became unavailable is
// covered by the partner_unavailable notice.
func (r *runner) noticeDropped(sender Role, count int, reason string) {
	if count == 0 || reason == "agent_unavailable" || !r.conv.Paired() {
		return
	}
	partner := agentLabel(r.conv.Participant(sender.Other()).Spec.Kind)
	what, it := "Your last message to "+partner+" was", "it"
	if count > 1 {
		what, it = fmt.Sprintf("%d of your messages to %s were", count, partner), "them"
	}
	r.notice(sender, noticeMessageDropped, fmt.Sprintf("%s not delivered (%s); %s will not answer %s. Continue on your own.",
		what, humanReason(reason), partner, it))
}

func humanReason(reason string) string { return strings.ReplaceAll(reason, "_", " ") }
