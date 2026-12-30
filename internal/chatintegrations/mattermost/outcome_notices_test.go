package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type deliveryOutcomeMessages struct {
	Conversations
	readFailures <-chan error
}

func (m deliveryOutcomeMessages) Message(_ context.Context, _, _, id string) (conversation.Message, error) {
	select {
	case err := <-m.readFailures:
		return conversation.Message{}, err
	default:
	}
	switch id {
	case "user":
		return conversation.Message{ID: id, To: conversation.Peer}, nil
	case "partner":
		return conversation.Message{ID: id, From: conversation.Primary, To: conversation.Peer}, nil
	case "outside":
		return conversation.Message{ID: id, To: conversation.Primary, Outside: &conversation.OutsideOrigin{
			ConversationID: "another-room",
		}}, nil
	default:
		return conversation.Message{}, conversation.ErrNotFound
	}
}

func TestMattermostShowsUserDeliveryNoticesAndPartnerDropReason(t *testing.T) {
	writes := make(chan threadWrite, 12)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
			t.Errorf("decode: %v", err)
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		writes <- threadWrite{post: p, path: req.URL.Path}
		p.ID = "confirmed-post"
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{Conversations: deliveryOutcomeMessages{}})}
	sender := testEventSender(w, "channel")
	current := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}}
	steps := []struct {
		event   conversation.Event
		outcome delivery.Outcome
		text    string
	}{
		{conversation.Event{Type: conversation.EventMessage, Role: conversation.Primary, Data: map[string]any{
			"from": "primary", "to": "peer", "message_id": "partner", "text": "Try this",
		}}, delivery.Delivered, "**Codex → Claude** · _accepted by Pandbox_"},
		{conversation.Event{Type: conversation.EventMessageDropped, Data: map[string]any{
			"message_id": "partner", "reason": "delivery_failed",
		}}, delivery.Delivered, "_not delivered: delivery failed_"},
		{conversation.Event{Type: conversation.EventMessageUnknown, Data: map[string]any{
			"message_id": "user", "reason": "process_exited",
		}}, delivery.Delivered, "A message to the peer has an unknown outcome (process exited)"},
		{conversation.Event{Type: conversation.EventMessageDropped, Data: map[string]any{
			"message_id": "user", "reason": sandboxRecoveryRequired,
		}}, delivery.Delivered, "A message to the peer was not delivered: its sandbox could not be recovered automatically."},
		{conversation.Event{Type: conversation.EventMessageDropped, Data: map[string]any{
			"message_id": "user", "reason": "message_canceled",
		}}, delivery.Ignored, ""},
		{conversation.Event{Type: conversation.EventMessageUnknown, Data: map[string]any{
			"message_id": "partner", "reason": "process_exited",
		}}, delivery.Ignored, ""},
		{conversation.Event{Type: conversation.EventMessageUnknown, Data: map[string]any{
			"message_id": "outside", "reason": "process_exited",
		}}, delivery.Delivered, "A message to the primary agent has an unknown outcome (process exited): it may have reached the agent and is not sent again. Check before you repeat it."},
		{conversation.Event{Type: conversation.EventMessageDropped, Data: map[string]any{
			"message_id": "outside", "reason": sandboxRecoveryRequired,
		}}, delivery.Delivered, "A message to the primary agent was not delivered: its sandbox could not be recovered automatically. Send it again as a new message once the problem is solved."},
		{conversation.Event{Type: conversation.EventMessageDropped, Data: map[string]any{
			"message_id": "outside", "reason": "conversation_stopped",
		}}, delivery.Ignored, ""},
		{conversation.Event{Type: conversation.EventMessageDelivered, Data: map[string]any{
			"message_id": "outside",
		}}, delivery.Ignored, ""},
	}
	for _, step := range steps {
		if got := sender.SendEvent(t.Context(), current, step.event); got.Outcome != step.outcome {
			t.Fatalf("%s: %+v want %v", step.event.Type, got, step.outcome)
		}
		if step.text != "" {
			if post := inboundReceive(t, writes); post.RootID != "" || !strings.Contains(post.Message, step.text) {
				t.Fatalf("unexpected notice or delivery header: %+v; want %q", post, step.text)
			}
		}
	}
	if len(writes) != 0 {
		t.Fatal("unexpected extra outcome notice")
	}
}

func TestMattermostRetriesDeliveryNoticeLookupBeforeLaterOutput(t *testing.T) {
	synctest.Test(t, checkMattermostRetriesDeliveryNoticeLookupBeforeLaterOutput)
}

func checkMattermostRetriesDeliveryNoticeLookupBeforeLaterOutput(t *testing.T) {
	server, posts := roomInputTestServer(t)
	source := &restartConversations{
		wake:    make(chan struct{}),
		current: conversation.Conversation{ID: "room-conversation", Status: conversation.StatusStopped},
		events: []conversation.Event{{Seq: 1, Type: conversation.EventMessageUnknown, Data: map[string]any{
			"message_id": "user", "reason": "process_exited",
		}}},
	}
	source.publish(2, "The next agent reply")
	readFailures := make(chan error, 1)
	readFailures <- errors.New("temporary outcome store failure")
	store := &replayLinkStore{
		link:   Link{Instance: linkScope(server.URL), ChannelID: "room", ConversationID: source.current.ID},
		cursor: delivery.Checkpoint{Generation: "link-1", Seeded: true},
	}
	w := connectMembershipTestServer(t, New(Dependencies{
		Links: store, Conversations: deliveryOutcomeMessages{Conversations: source, readFailures: readFailures},
	}), server)
	r := w.room(store.link.ChannelID)
	if err := w.resumeReader(t.Context(), r, store.link); err != nil {
		t.Fatal(err)
	}
	defer r.output.Stop()
	if p := inboundReceive(t, posts); !strings.Contains(p.Message, "has an unknown outcome (process exited)") {
		t.Fatalf("expected the retried owner notice before the reply, got %q", p.Message)
	}
	if p := inboundReceive(t, posts); p.Message != "The next agent reply" {
		t.Fatalf("expected the next agent reply, got %q", p.Message)
	}
	_ = inboundReceive(t, r.output.Reader.Done)
	if !r.output.Reader.Drained() || w.outputPaused(store.link) || store.cursor.Seq != 2 || len(posts) != 0 {
		t.Fatalf("drained=%v, paused=%v, checkpoint=%d, extra posts=%d", r.output.Reader.Drained(), w.outputPaused(store.link), store.cursor.Seq, len(posts))
	}
}

func TestMattermostDoesNotRepeatWhatAgentsWereTold(t *testing.T) {
	writes := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		writes <- string(body)
		_ = json.NewEncoder(out).Encode(post{ID: "notice"})
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	current := conversation.Conversation{ID: "room", Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}}}}
	const private = "PRIVATE_CANARY"
	for _, test := range []struct {
		event string
		data  map[string]any
		want  delivery.Outcome
	}{
		{conversation.EventConversationStatus, map[string]any{"status": "active", "reason": "sandbox_ready", "instructions_follow": true, "asks_questions": true, "environment_guide": private}, delivery.Delivered},
		{conversation.EventAgentProcess, map[string]any{"reason": "started_for_input", "instructions": private}, delivery.Ignored},
		{conversation.EventAgentMessenger, map[string]any{"state": "on", "text": private}, delivery.Ignored},
	} {
		if got := sender.SendEvent(t.Context(), current, conversation.Event{Type: test.event, Role: conversation.Primary, Full: true, Data: test.data}); got.Outcome != test.want {
			t.Fatalf("%s = %+v", test.event, got)
		}
	}
	if len(writes) != 1 {
		t.Fatalf("%d posts, want the ready notice only", len(writes))
	}
	if ready := <-writes; strings.Contains(ready, private) || strings.Contains(ready, "instructions") {
		t.Fatalf("ready notice = %s", ready)
	}
}

func TestMattermostAnnouncesRoomReadyAndFailureAndResetsIdleAnchors(t *testing.T) {
	writes := make(chan post, 3)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		_ = json.NewDecoder(req.Body).Decode(&p)
		writes <- p
		p.ID = "new-room-notice"
		_ = json.NewEncoder(out).Encode(p)
	}))
	defer server.Close()
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	sender.setAnchor(conversation.Primary, "primary-anchor")
	sender.setAnchor(conversation.Peer, "peer-anchor")
	current := conversation.Conversation{ID: "room", Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude"}},
	}}
	status := func(status, reason string) delivery.Result {
		return sender.SendEvent(t.Context(), current, conversation.Event{
			Type: conversation.EventConversationStatus, Data: map[string]any{"status": status, "reason": reason},
		})
	}
	if got := status("active", "idle_stopped"); got.Outcome != delivery.Ignored {
		t.Fatal(got)
	}
	if (sender.placement.Anchor(conversation.Primary) != "" || sender.placement.Anchor(conversation.Peer) != "") || len(writes) != 0 {
		t.Fatalf("idle must silently reset both anchors: anchors=%v, writes=%d", sender.placement, len(writes))
	}
	if got := status("active", "sandbox_ready"); got.Outcome != delivery.Delivered {
		t.Fatal(got)
	}
	line := inboundReceive(t, writes)
	if !strings.Contains(line.Message, "Pair is ready: Codex and Claude.") ||
		!strings.Contains(line.Message, "Reply in a thread of Claude") ||
		!strings.Contains(line.Message, readyCommands) || line.RootID != "" {
		t.Fatalf("incorrect creation announcement: %+v", line)
	}
	if got := status("failed", "process_exited"); got.Outcome != delivery.Delivered {
		t.Fatalf("later failure was not delivered: %+v", got)
	}
	if line := inboundReceive(t, writes); line.Message != "Pair failed: process exited." || line.RootID != "" {
		t.Fatalf("incorrect later failure announcement: %+v", line)
	}
	current.Participants = current.Participants[:1]
	if got := status("failed", "sandbox_failed"); got.Outcome != delivery.Delivered {
		t.Fatal(got)
	}
	if line := inboundReceive(t, writes); line.Message != "The conversation failed: sandbox failed." || line.RootID != "" {
		t.Fatalf("incorrect solo failure announcement: %+v", line)
	}
	if got := status("failed", appRuntime.GitLabRateLimitExhaustedReason); got.Outcome != delivery.Delivered {
		t.Fatal(got)
	}
	if line := inboundReceive(t, writes); line.Message != session.GitLabRateLimitFailureMessage || line.RootID != "" {
		t.Fatalf("incorrect GitLab deadline announcement: %+v", line)
	}
}
