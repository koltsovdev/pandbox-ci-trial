package conversation

import "github.com/koltsovdev/pandbox/internal/agents"

// codexInjectMethod appends model-visible items to a Codex thread.
const codexInjectMethod = "thread/inject_items"

// messengerOffNotice tells a resumed Codex thread that the messenger it was
// told about at its start is gone.
const messengerOffNotice = "The messenger between sandboxes is off now: list_sandboxes and send_to_sandbox are no longer available.\n"

// messengerNotice is the exact text of the notice for the messenger's new
// position.
func messengerNotice(on bool) string {
	if on {
		return "The messenger between sandboxes is on now.\n" + messengerInstructions
	}
	return messengerOffNotice
}

// A Codex thread keeps the developer instructions of its thread/start:
// thread/resume takes new MCP servers from the process configuration but
// ignores new developerInstructions (codex app-server 0.174). When the
// messenger was switched on or off since the thread was last told, the
// resume adds a developer message with the change before the agent is
// ready. Claude needs none of this: --append-system-prompt is per process.

// rememberCodexTold runs when a new generation of the primary freezes its
// tools. A new thread is told by its start instructions. A resumed one
// was told what the process before it started with, unless this Manager
// saw a notice since.
func (r *runner) rememberCodexTold(a *Participant, resume bool, tools processTools) {
	switch {
	case a.Role != Primary || a.Spec.Kind != agents.Codex:
	case !resume:
		told := tools.Messenger
		r.codexTold = &told
	case r.codexTold == nil && a.StartTools != nil:
		told := a.StartTools.Messenger
		r.codexTold = &told
	}
}

// injectCodexNotice sends the notice a resumed thread is owed and reports
// whether it did; its answer makes the agent ready (codexNoticeInjected).
func (r *runner) injectCodexNotice(role Role) bool {
	tools := r.startTools(role)
	if role != Primary || r.codexTold == nil || *r.codexTold == tools.Messenger {
		return false
	}
	item := map[string]any{"type": "message", "role": "developer",
		"content": []map[string]any{{"type": "input_text", "text": messengerNotice(tools.Messenger)}}}
	r.codexSend(role, codexInjectMethod, map[string]any{"threadId": r.conv.Participant(role).ConversationID, "items": []any{item}},
		rpcPending{purpose: "inject"})
	return true
}

// codexNoticeInjected applies the answer to a notice: an accepted one is
// shown in the chat, saved with the ready state that follows. A refused notice
// does not fail the start: the process has the right tools, and the next
// resume owes the notice again.
func (r *runner) codexNoticeInjected(role Role, message *rpcMessage) {
	a := r.conv.Participant(role)
	if message.Error == nil {
		told := r.startTools(role).Messenger
		r.codexTold = &told
		state := "off"
		if told {
			state = "on"
		}
		r.record(EventAgentMessenger, role, map[string]any{"state": state, "text": messengerNotice(told)})
		r.dirty = true
	} else {
		r.service.logger.Warn("pair Codex thread refused the messenger notice", "pair_id", r.conv.ID, "role", role, "error", message.Error)
	}
	r.becomeReady(role, a.StateReason)
}
