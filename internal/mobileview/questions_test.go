package mobileview

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestQuestionListContract(t *testing.T) {
	// The example is also a valid browser list. Add internal state which
	// must never appear, then check the entire device payload byte for byte.
	raw, err := os.ReadFile("testdata/questions.json")
	if err != nil {
		t.Fatal(err)
	}
	var list conversation.QuestionList
	if err = json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	list.Pending[0].Action.Access.DeviceID = "private-device"
	list.Open[0].Images[0].SHA256 = "private-open-digest"
	list.Closed[0].Images[0].SHA256 = "private-closed-digest"
	list.Closed[0].MessageID = "private-message"
	list.Merges[0].Merge.Project = "private-project"
	list.Merges[0].Merge.Choice = &conversation.MergeChoice{Text: "private-decision"}
	Golden(t, "testdata", "questions.json", FromQuestions(list))
	empty, err := json.Marshal(FromQuestions(conversation.QuestionList{}))
	if err != nil || string(empty) != `{"server_time":"","pending":[],"open":[],"closed":[],"merges":[]}` {
		t.Fatalf("empty questions: %s %v", empty, err)
	}
}

func TestPullRequestCardKeepsRequiredFields(t *testing.T) {
	card := &conversation.MergeRequest{Host: "github", MergeMethod: "rebase", IID: 68}
	view := FromQuestions(conversation.QuestionList{Merges: []conversation.QuestionView{{Merge: card}}})
	for _, v := range []any{card, view.Merges[0].Merge} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		if fields["host"] != "github" || fields["merge_method"] != "rebase" {
			t.Fatalf("missing PR metadata: %s", b)
		}
		for _, key := range []string{"iid", "url", "done", "checked", "attention", "source_branch", "target_branch", "sha", "files", "additions", "deletions", "can_decide"} {
			if fields[key] == nil {
				t.Errorf("missing %s: %s", key, b)
			}
		}
	}
}
