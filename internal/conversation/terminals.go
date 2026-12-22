package conversation

import (
	"encoding/json"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// A Codex command can outlive its turn (probe: a yielded exec_command
// completes after turn/completed). V1 sees it as a tool until its item
// completes, but an output gap can hide its start and lose its completion.
// So a Codex process is quiet only once the CLI's own list of its
// background terminals (thread/backgroundTerminals/list) was empty, with
// nothing that may start work seen since that request was reserved
// (liveAgent.activity). Memory only: after a Manager restart the next one
// asks again.

const (
	// terminalsTimeout bounds one inspection; a late answer is ignored.
	terminalsTimeout = 30 * time.Second
	// terminalsRecheck spaces inspections that found background terminals.
	terminalsRecheck = 30 * time.Second
	// rpcMethodNotFound is the JSON-RPC answer of a CLI without the method.
	rpcMethodNotFound = -32601
)

// terminalInspection is the state of one process's inspection.
type terminalInspection struct {
	// rpc is the request in flight (0: none), reserved at sentAt.
	rpc    int64
	sentAt time.Time
	// clear: the CLI listed no background terminal for the request reserved
	// at activity clearAt. busy: its last usable answer listed some.
	clear   bool
	clearAt uint64
	busy    bool
	// nextAt: no request before; failures sets the backoff of unusable
	// or missing answers.
	nextAt   time.Time
	failures int
	// unsupported: the CLI has no such list (an older CLI). V1's own
	// observation stands in only when it is complete (Participant.Gapped).
	unsupported bool
	// explicit inspections serve a participant command. Their answers do
	// not trigger an inactivity check of the whole conversation.
	explicit bool
}

// workMayStart records what may start work in role's process: a turn or a
// tool start, input handed over, lost output, a reconnect. An inspection
// reserved before it proves nothing.
func (r *runner) workMayStart(role Role) {
	if live := r.live[role.index()]; live != nil {
		live.activity++
	}
}

// workSeen records that work started, or may have started unseen, in
// role's process: besides workMayStart, the wait of its sending message for
// a receipt starts anew (retireStalled counts known quiet time only).
func (r *runner) workSeen(role Role) {
	r.workMayStart(role)
	r.stallEnds(r.sending(role))
}

// observationLost records that output of role's current process was not
// applied (a gap, a row that did not fit): what it held is unknown.
func (r *runner) observationLost(role Role) {
	a := r.conv.Participant(role)
	if !a.Gapped {
		a.Gapped = true
	}
	a.hideTurn()
	a.usageLost()
	r.dirty = true
	r.workSeen(role)
}

// codexTerminalsBusy reports a Codex process that may run a background
// terminal: no current empty list for it. A process that answers no
// inspection stays busy: unknown is never quiet.
func (r *runner) codexTerminalsBusy(role Role, live *liveAgent) bool {
	a, t := r.conv.Participant(role), &live.terminals
	if t.unsupported {
		// Without the CLI's list, V1's observation decides, only when no
		// output was lost and the tool list is complete; otherwise the work
		// stays unknown until the process ends.
		return len(a.ActiveTools) > 0 || a.ToolsOverflow || a.Gapped
	}
	return !t.clear || t.clearAt != live.activity
}

// inspectTerminals asks role's Codex process for its background terminals
// when they decide whether it may be stopped: nothing else keeps it from
// being quiet, a write waits for its receipt or the conversation's idle time
// passed with its inbox empty, and no current answer says. An unanswered
// request is given up after terminalsTimeout.
func (r *runner) inspectTerminals(role Role) {
	r.requestTerminalInspection(role, false)
}

func (r *runner) requestTerminalInspection(role Role, explicit bool) {
	a, live := r.conv.Participant(role), r.live[role.index()]
	if a.Spec.Kind != agents.Codex || live == nil || live.terminals.unsupported || r.fenced || r.closing() {
		return
	}
	t, now := &live.terminals, r.service.now()
	if t.rpc != 0 {
		if now.Sub(t.sentAt) < terminalsTimeout {
			return
		}
		delete(live.rpc, t.rpc)
		t.rpc = 0
		r.terminalsUnusable(t)
	}
	needed := r.sending(role) != nil || (!r.unconfirmedInput(role) && (explicit || now.Sub(r.conv.ActivityAt) >= idleTimeout))
	if !needed || !r.quietBesideTerminals(role) || (t.clear && t.clearAt == live.activity) || now.Before(t.nextAt) || !a.ConversationStarted {
		return
	}
	r.codexSend(role, "thread/backgroundTerminals/list", map[string]any{"threadId": a.ConversationID}, rpcPending{purpose: "terminals", epoch: live.activity})
	if pending, ok := live.rpc[a.RPCNext]; ok && pending.purpose == "terminals" {
		t.rpc, t.sentAt, t.explicit = a.RPCNext, now, explicit
	}
}

// terminalsUnusable spaces the next inspection after an unusable answer.
func (r *runner) terminalsUnusable(t *terminalInspection) {
	t.failures++
	t.nextAt = r.service.now().Add(blockedBackoff(t.failures))
}

// terminalsAnswered applies the CLI's list. Only an explicit empty page
// (data: [], no next cursor) for a request reserved at the current
// activity proves no background terminal runs; anything listed keeps the
// process busy; an error, a malformed answer or one left incomplete is
// unknown. -32601 means the CLI has no such list. A settled answer runs
// the idle and retirement checks at once (inspected).
func (r *runner) terminalsAnswered(role Role, id int64, pending rpcPending, message *rpcMessage) {
	live := r.live[role.index()]
	t := &live.terminals
	if t.rpc != id {
		return // given up or superseded
	}
	t.rpc = 0
	if message.Error != nil {
		if message.Error.Code == rpcMethodNotFound {
			t.unsupported = true
			r.inspected = r.inspected || !t.explicit
			return
		}
		r.terminalsUnusable(t)
		return
	}
	var page struct {
		Data       *[]json.RawMessage `json:"data"`
		NextCursor *string            `json:"nextCursor"`
	}
	if json.Unmarshal(message.Result, &page) != nil || page.Data == nil {
		r.terminalsUnusable(t)
		return
	}
	t.failures = 0
	if len(*page.Data) > 0 {
		t.clear, t.busy, t.nextAt = false, true, r.service.now().Add(terminalsRecheck)
		return
	}
	if page.NextCursor != nil && *page.NextCursor != "" {
		r.terminalsUnusable(t)
		return
	}
	t.busy = false
	if pending.epoch != live.activity {
		return // work may have started since the request: asked again
	}
	t.clear, t.clearAt = true, live.activity
	r.inspected = r.inspected || !t.explicit
}

// terminalEnded asks a Codex process again soon once a command V1 saw ends.
func (r *runner) terminalEnded(role Role) {
	if live := r.live[role.index()]; live != nil && r.conv.Participant(role).Spec.Kind == agents.Codex {
		live.terminals.nextAt = time.Time{}
	}
}
