package mattermost

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

// A question is a message of the agent: it passes every message filter, and
// its end adds nothing to the channel.
func TestMattermostPostsAQuestionOnce(t *testing.T) {
	writes := make(chan post, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p post
		if json.NewDecoder(r.Body).Decode(&p) != nil {
			t.Errorf("unexpected write: %s %s", r.Method, r.URL.Path)
		}
		p.ID = p.PendingPostID
		writes <- p
		_ = json.NewEncoder(w).Encode(p)
	}))
	defer server.Close()
	worker := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{}), identityResult: identitySupported}
	worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools |
		installation.ChatMessageBetweenAgents | installation.ChatMessageSystem})
	sender := testEventSender(worker, "channel")
	current := conversation.Conversation{ID: "room"}
	asked := conversation.Event{Seq: 1, Type: conversation.EventUserQuestion, Role: conversation.Primary, Agent: "codex", Data: map[string]any{
		"question_id": int64(17), "phase": "asked", "question": "What should clients see?", "context": "Context.", "problem": "Problem.",
		"recommended": 1, "reason": "Reason.", "options": []map[string]any{{"label": "An error", "pros": "Clear", "cons": "Work", "effort_hours": 6.0}}}}
	if got := sender.SendEvent(t.Context(), current, asked); got.Outcome != delivery.Delivered || len(writes) != 1 {
		t.Fatalf("question = %+v, posts %d", got, len(writes))
	}
	if p := <-writes; p.RootID != "" || !strings.Contains(p.Message, "**Question #17: What should clients see?**") ||
		!strings.Contains(p.Message, "**1. An error** (recommended)") {
		t.Fatalf("post = %+v", p)
	}
	closed := conversation.Event{Seq: 2, Type: conversation.EventUserQuestion, Role: conversation.Primary, Agent: "codex", Data: map[string]any{
		"question_id": int64(17), "phase": conversation.QuestionAnswered, "question": "What should clients see?"}}
	if got := sender.SendEvent(t.Context(), current, closed); got.Outcome != delivery.Ignored || len(writes) != 0 {
		t.Fatalf("closed question = %+v, posts %d", got, len(writes))
	}
}
