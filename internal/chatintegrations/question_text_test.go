package chatintegrations

import (
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestQuestionTextOfALiveAndAStoredEvent(t *testing.T) {
	data := map[string]any{"question_id": int64(17), "phase": "asked", "question": "What should clients see?", "context": "Others load our list.",
		"problem": "They get an empty page.", "blocks_task": true, "recommended": 2, "reason": "It explains itself.", "details": "Not for the chat.",
		"options": []map[string]any{
			{"label": "Nothing", "pros": "No work", "cons": "Still unclear", "effort_hours": 0.0},
			{"label": "An error", "pros": "Clear", "cons": "Two updates", "effort_hours": 1.5},
		}}
	const want = "**Question #17: What should clients see?**\nBlocks the task\n\nOthers load our list.\n\nThey get an empty page.\n" +
		"\n**1. Nothing**\nPros: No work\nCons: Still unclear\nEffort: no work\n" +
		"\n**2. An error** (recommended)\nPros: Clear\nCons: Two updates\nEffort: about 1.5 h\n" +
		"\nRecommended: 2. It explains itself.\n\nReply here or answer on the Questions page."
	raw, err := bson.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var stored bson.M
	if err := bson.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]map[string]any{"live": data, "stored": stored} {
		event := conversation.Event{Type: conversation.EventUserQuestion, Role: conversation.Primary, Data: data}
		if got := QuestionText(event).Data["text"]; got != want {
			t.Errorf("%s = %q", name, got)
		}
		if _, changed := data["text"]; changed {
			t.Errorf("%s: the event of the feed was changed", name)
		}
	}
	for _, phase := range []string{conversation.QuestionAnswered, conversation.QuestionWithdrawn, conversation.QuestionRoomClosed} {
		event := conversation.Event{Type: conversation.EventUserQuestion, Data: map[string]any{"question_id": int64(17), "phase": phase, "question": "What?"}}
		if text, found := QuestionText(event).Data["text"]; found {
			t.Errorf("%s has the text %q", phase, text)
		}
	}
}

func TestMergeRequestTextOnlyWhenItWaitsForTheUser(t *testing.T) {
	data := map[string]any{"question_id": int64(18), "phase": conversation.MergeOpen, "question": "!12 Retry once", "merge_url": "https://gitlab.example/12",
		"done": "Cards are retried.", "checked": "All tests.", "attention": "Nothing."}
	const want = "**Merge request #18 waits for you: !12 Retry once**\nhttps://gitlab.example/12\n\nWhat changes: Cards are retried.\n\nHow it was tested: All tests.\n\n" +
		"What to look at: Nothing.\n\nDecide on the Questions page or in GitLab."
	if got := QuestionText(conversation.Event{Type: conversation.EventUserQuestion, Data: data}).Data["text"]; got != want {
		t.Errorf("text = %q", got)
	}
	for _, phase := range []string{conversation.MergeChecks, conversation.MergeMerged} {
		data["phase"] = phase
		if text, found := QuestionText(conversation.Event{Type: conversation.EventUserQuestion, Data: data}).Data["text"]; found {
			t.Errorf("%s has the text %q", phase, text)
		}
	}
}

func TestPullRequestQuestionText(t *testing.T) {
	event := conversation.Event{Type: conversation.EventUserQuestion, Data: map[string]any{
		"question_id": int64(12), "phase": conversation.MergeOpen, "question": "PR #68 Retry once", "merge_url": "https://github.com/team/api/pull/68",
		"done": "A", "checked": "B", "attention": "C",
	}}
	const want = "**Question #12 waits for you: PR #68 Retry once**\nhttps://github.com/team/api/pull/68\n\nWhat changes: A\n\nHow it was tested: B\n\nWhat to look at: C\n\nDecide on the Questions page or in GitHub."
	if got := QuestionText(event).Data["text"]; got != want {
		t.Errorf("text = %q", got)
	}
}
