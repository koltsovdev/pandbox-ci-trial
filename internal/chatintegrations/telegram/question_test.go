package telegram

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

// A question is a message of the agent: it passes every message filter, and
// its end adds nothing to the chat.
func TestTelegramPostsAQuestionOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupChatFixture(t,
			conversation.Event{Seq: 1, Type: conversation.EventUserQuestion, Role: conversation.Primary, Data: map[string]any{
				"question_id": int64(17), "phase": "asked", "question": "What should clients see?", "context": "Context.", "problem": "Problem.",
				"recommended": 1, "reason": "Reason.", "options": []map[string]any{{"label": "An error", "pros": "Clear", "cons": "Work", "effort_hours": 6.0}}}},
			conversation.Event{Seq: 2, Type: conversation.EventUserQuestion, Role: conversation.Primary, Data: map[string]any{
				"question_id": int64(17), "phase": conversation.QuestionAnswered, "question": "What should clients see?"}})
		f.worker.presentation.Store(&installation.ChatPresentation{DisabledMessageSources: installation.ChatMessagePeer | installation.ChatMessageTools |
			installation.ChatMessageBetweenAgents | installation.ChatMessageSystem})
		f.worker.checkLinkedChat(testGroup)
		<-f.worker.room(testGroup).output.Reader.Done
		if len(f.posted) != 1 || f.links.seq.Load() != 2 || !strings.Contains(f.posted[0].Text, "Question #17: What should clients see?") ||
			!strings.Contains(f.posted[0].Text, "1. An error (recommended)") || strings.Contains(f.posted[0].Text, "**") {
			t.Fatalf("posts = %+v, cursor = %d", f.posted, f.links.seq.Load())
		}
	})
}
