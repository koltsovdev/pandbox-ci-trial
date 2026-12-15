package mattermost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func newEventNoticeSender(t *testing.T) (eventSender, <-chan post) {
	t.Helper()
	writes := make(chan post, 12)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if req.Method != http.MethodPost || req.URL.Path != "/api/v4/posts" || json.NewDecoder(req.Body).Decode(&p) != nil {
			t.Errorf("unexpected notice write: %s %s", req.Method, req.URL.Path)
			http.NotFound(out, req)
			return
		}
		p.ID = p.PendingPostID
		writes <- p
		_ = json.NewEncoder(out).Encode(p)
	}))
	t.Cleanup(server.Close)
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	return testEventSender(w, "channel"), writes
}

func TestMattermostAgentStartNoticesFollowTheWaitAndRole(t *testing.T) {
	sender, writes := newEventNoticeSender(t)
	sender.placement.SetAnchor(conversation.Primary, "primary-anchor")
	sender.placement.SetAnchor(conversation.Peer, "peer-anchor")
	current := noticePair()
	statuses := []struct {
		data map[string]any
		want string
	}{
		{map[string]any{"state": "ready"}, ""},
		{map[string]any{"state": "pending", "waiting": bson.D{{Key: "cause", Value: "capacity"}, {Key: "since", Value: "time"}}},
			"Claude is waiting to start: no execution slot is free. Messages to it are kept while it waits."},
		{map[string]any{"state": "pending", "waiting": map[string]any{"cause": "capacity", "since": "time"}}, ""},
		{map[string]any{"state": "starting", "waiting": map[string]any{"cause": "sandbox_not_ready", "since": "time"}},
			"Claude is waiting to start: its sandbox is not ready. Messages to it are kept while it waits."},
		{map[string]any{"state": "starting", "waiting": map[string]any{"cause": "start_unresolved", "since": "time"}},
			"Claude is waiting to start: checking whether its last start was accepted."},
		{map[string]any{"state": "starting", "waiting": nil}, "Claude is starting."},
		{map[string]any{"state": "starting", "waiting": nil}, ""},
		{map[string]any{"state": "restarting", "reason": "process_exited"}, "Claude stopped unexpectedly and is restarting with its conversation."},
		{map[string]any{"state": "restarting", "reason": "stream_timeout"}, "Claude is restarting with its conversation (stream timeout)."},
		{map[string]any{"state": "unavailable", "reason": "restart_budget_exhausted"},
			"Claude is unavailable (restart budget exhausted). The primary agent continues alone; your next reply in a peer thread tries to start it again."},
		{map[string]any{"state": "unavailable", "reason": "sandbox_recovery_required", "waiting": nil},
			"Claude is unavailable: its sandbox could not be recovered automatically. Messages to it are not delivered; send a new message once the problem is solved."},
	}
	for _, status := range statuses {
		result := sender.SendEvent(t.Context(), current, conversation.Event{Type: conversation.EventAgentStatus, Role: conversation.Peer, Data: status.data})
		checkEventNotice(t, writes, result, "", status.want)
	}
	if sender.placement.Anchor(conversation.Primary) != "primary-anchor" || sender.placement.Anchor(conversation.Peer) != "" {
		t.Fatalf("wait or restart disturbed the other role's anchor: %v", sender.placement)
	}
}

func TestMattermostMessageRefusalsUseTheSenderThread(t *testing.T) {
	sender, writes := newEventNoticeSender(t)
	current := noticePair()
	event := conversation.Event{Type: conversation.EventMessageRefused, Role: conversation.Primary, Agent: "codex", Data: map[string]any{
		"from": "primary", "to": "peer", "code": "peer_unavailable",
	}}
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", "Codex could not reach Claude: it is unavailable. Codex continues on its own.")
	event.Data["code"], event.Data["reason"] = "queue_full", "The inbox is full."
	result := sender.SendEvent(t.Context(), current, event)
	anchor := inboundReceive(t, writes)
	if anchor.RootID != "" || anchor.Message != "Working…" || anchor.Props["override_username"] != "Primary · Codex" {
		t.Fatalf("refusal did not open the sender's anchor: %+v", anchor)
	}
	checkEventNotice(t, writes, result, anchor.ID, "Message to Claude refused: The inbox is full.")
	event.Type = conversation.EventSandboxMessageRefused
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", "")
}

func TestMattermostPostsOneNoticeForSandboxDeletion(t *testing.T) {
	sender, writes := newEventNoticeSender(t)
	current := noticePair()
	current.Status, current.StatusReason = conversation.StatusStopped, conversation.ReasonSandboxClosed
	sender.worker.service.deps.Conversations = deletionNoticeConversations{&restartConversations{current: current}}
	for _, role := range current.Roles() {
		event := conversation.Event{Type: conversation.EventAgentStatus, Role: role,
			Data: map[string]any{"state": "stopped", "reason": "sandbox_closed"}}
		checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", "")
	}
	turn := conversation.Event{Type: conversation.EventAgentTurn, Role: conversation.Primary,
		Data: map[string]any{"phase": "completed", "status": "interrupted", "reason": "sandbox_closed"}}
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, turn), "", "")
	unknown := conversation.Event{Type: conversation.EventMessageUnknown, Role: conversation.Primary,
		Data: map[string]any{"message_id": "input", "reason": conversation.ReasonSandboxClosed}}
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, unknown), "", "")
	event := conversation.Event{Type: conversation.EventConversationStatus,
		Data: map[string]any{"status": "stopped", "reason": "sandbox_closed"}}
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", "The sandbox was closed. The connection has ended.")
}

type deletionNoticeConversations struct{ *restartConversations }

func (deletionNoticeConversations) Message(context.Context, string, string, string) (conversation.Message, error) {
	return conversation.Message{ID: "input", To: conversation.Primary}, nil
}

func TestMattermostReportsIncompleteSandboxDeletionAndInterruptedWork(t *testing.T) {
	sender, writes := newEventNoticeSender(t)
	current := noticePair()
	current.Status = conversation.StatusActive
	source := &restartConversations{current: current}
	sender.worker.service.deps.Conversations = deletionNoticeConversations{source}
	turn := conversation.Event{Type: conversation.EventAgentTurn, Role: conversation.Primary,
		Data: map[string]any{"phase": "completed", "status": "interrupted", "reason": conversation.ReasonSandboxClosed}}
	unknown := conversation.Event{Type: conversation.EventMessageUnknown, Role: conversation.Primary,
		Data: map[string]any{"message_id": "input", "reason": conversation.ReasonSandboxClosed}}
	for _, event := range []conversation.Event{turn, unknown} {
		if got := sender.SendEvent(t.Context(), current, event); got.Outcome != delivery.PendingOutcome || len(writes) != 0 {
			t.Fatalf("published %s while deletion was pending: %+v", event.Type, got)
		}
	}
	source.current.Status, source.current.StatusReason = conversation.StatusStopped, conversation.ReasonSandboxDeleteIncomplete
	if result := sender.SendEvent(t.Context(), current, turn); result.Outcome != delivery.Delivered {
		t.Fatalf("interrupted turn was not delivered: %+v", result)
	}
	card := inboundReceive(t, writes)
	if props, _ := json.Marshal(card.Props); !strings.Contains(string(props), "Interrupted") {
		t.Fatalf("interrupted turn post = %+v", card)
	}
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, unknown), "", "A message to the primary agent has an unknown outcome (process stopped): it may have reached the agent and is not sent again. Check before you repeat it.")
	status := conversation.Event{Type: conversation.EventConversationStatus,
		Data: map[string]any{"status": "stopped", "reason": conversation.ReasonSandboxDeleteIncomplete}}
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, status), "", "The sandbox deletion did not finish. The conversation has stopped.")
}

func TestMattermostCancelNoticesUseFinalStandaloneOutcomes(t *testing.T) {
	sender, writes := newEventNoticeSender(t)
	sender.placement.SetAnchor(conversation.Peer, "peer-anchor")
	current := noticePair()
	current.Participants[1].Spec = conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"}
	event := conversation.Event{Type: conversation.EventOperationState, Role: conversation.Peer, Agent: "claude",
		Data: map[string]any{"kind": conversation.OperationCancel, "operation_id": "cancel-turn"}}
	for _, step := range []struct{ state, want string }{
		{conversation.OperationRequested, ""},
		{conversation.OperationSent, ""},
		{conversation.OperationCompleted, "Claude Opus 5.5 · Max's target turn has ended."},
		{conversation.OperationNoop, "Nothing to cancel: Claude Opus 5.5 · Max's turn had ended."},
		{conversation.OperationFailed, "Cancel failed: Claude Opus 5.5 · Max did not take it."},
		{conversation.OperationUnknown, "Could not confirm cancellation of Claude Opus 5.5 · Max's turn."},
	} {
		event.Data["state"] = step.state
		checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", step.want)
	}
	event.Data["message_id"] = "interrupt-message"
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", "")
	delete(event.Data, "message_id")
	event.Data["kind"] = "other"
	checkEventNotice(t, writes, sender.SendEvent(t.Context(), current, event), "", "")
	if got := sender.placement.Anchor(conversation.Peer); got != "peer-anchor" {
		t.Fatalf("cancel outcome changed the peer's anchor: %q", got)
	}
}

func noticePair() conversation.Conversation {
	return conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}}
}

func checkEventNotice(t *testing.T, posts <-chan post, result delivery.Result, root, text string) {
	t.Helper()
	if text == "" {
		if result.Outcome != delivery.Ignored || len(posts) != 0 {
			t.Fatalf("unexpected notice: %+v, %d posts", result, len(posts))
		}
		return
	}
	if result.Outcome != delivery.Delivered {
		t.Fatalf("%q was not delivered: %+v", text, result)
	}
	p := inboundReceive(t, posts)
	if p.Message != text || p.RootID != root || len(p.Props) != 0 || len(posts) != 0 {
		t.Fatalf("notice = %+v, want %q with root %q", p, text, root)
	}
}
