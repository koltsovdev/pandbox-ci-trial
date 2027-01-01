package mobilefeed

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// The reader serves the stored fields as the example shows them, and an edit
// takes them away with the text they described.
func TestFeedAnswers(t *testing.T) {
	raw, err := os.ReadFile("../mobileview/testdata/feed_answers.json")
	if err != nil {
		t.Fatal(err)
	}
	var examples struct {
		Items []struct {
			Data v.FeedMessageData `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &examples); err != nil || len(examples.Items) == 0 {
		t.Fatal(len(examples.Items), err)
	}
	var j journal
	for _, example := range examples.Items {
		message := example.Data
		event := j.add(c.EventUserInput, map[string]any{"message_id": message.ID, "to": "primary", "delivery": "steer", "text": message.Text,
			"question_id": int64(1), "from_web": message.Decision != nil})
		event.About, event.At = message.MessageAbout, message.AcceptedAt
	}
	items := j.answer(t, Query{}).(v.FeedPage).Items
	for index, example := range examples.Items {
		if got := items[index].Data.(v.FeedMessageData); !reflect.DeepEqual(got, example.Data) {
			t.Errorf("message = %+v, %+v", got, got.MessageAbout)
		}
	}

	edited := examples.Items[0].Data.ID
	j.add(c.EventMessageEdited, map[string]any{"message_id": edited, "revision": int32(2), "text": "Neither."})
	got, err := j.read(t).message(edited)
	if err != nil || got.Data.(v.FeedMessageData).MessageAbout != nil || got.Data.(v.FeedMessageData).Text != "Neither." {
		t.Fatal(got, err)
	}
	if raw, err := json.Marshal(got); err != nil || strings.Contains(string(raw), `"card":`) {
		t.Fatalf("%s %v", raw, err)
	}
}

// The longest answer stands in the text and in the comment.
func TestFeedLongestAnswer(t *testing.T) {
	comment := strings.Repeat("<", 20_000) // six bytes each in JSON
	var j journal
	j.add(c.EventUserInput, map[string]any{"message_id": "m", "to": "primary", "question_id": int64(1), "from_web": true, "text": "Answer: " + comment}).About = &c.MessageAbout{
		Card: c.MessageCard{Kind: "question", Text: "Why?"}, Decision: &c.MessageDecision{Type: "own", Comment: comment}}
	item, err := j.read(t).message("m")
	if err != nil {
		t.Fatal(err)
	}
	data := item.Data.(v.FeedMessageData)
	raw, err := json.Marshal(item)
	if err != nil || len(raw) > v.FeedItemBytes/4 || data.Truncated || data.Text != "Answer: "+comment || data.Decision.Comment != comment {
		t.Fatal(len(raw), data.Truncated, err)
	}
}
