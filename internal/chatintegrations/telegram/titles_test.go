package telegram

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func TestTelegramCardTitleIsBoldAndKeepsTheText(t *testing.T) {
	card := outputCard{title: "Tool failed · @deploy"}
	card.add("Execution time", "3s")
	body := cardAgentText("", card)
	title := "Tool failed · @\u200bdeploy"
	if body.plain != title+"\n\nExecution time: 3s" || body.width != textWidth(body.plain) {
		t.Fatalf("card text changed: %q", body.plain)
	}
	if len(body.entities) != 1 || body.entities[0] != (agentTextEntity{Type: "bold", Length: textWidth(title)}) {
		t.Fatalf("title is not exactly bold: %+v", body.entities)
	}
	if body.rich != "<p><b>"+title+"</b><br><br>Execution time: 3s</p>" {
		t.Fatalf("rich title is not bold: %q", body.rich)
	}
	if untitled := titledAgentBody("", "only text"); len(untitled.entities) != 0 || untitled.rich != "<p>only text</p>" {
		t.Fatalf("a card without a title got a bold entity: %+v", untitled)
	}
}

func TestTelegramBotCardsStartWithABoldTitle(t *testing.T) {
	compact := conversation.Event{Seq: 1, Type: conversation.EventAgentCompact, Role: conversation.Primary, Agent: "codex",
		Data: map[string]any{"trigger": "manual", "occurrence_id": "compact-1", "before_tokens": 1234, "after_tokens": 20}}
	finished := toolEvent(2, "completed")
	finished.Data["tool_id"] = "other-tool"
	for name, test := range map[string]struct {
		events []conversation.Event
		titles []string
	}{
		"compact and tool outcome": {[]conversation.Event{compact, finished}, []string{"Context compacted", "Tool completed · shell"}},
		"working":                  {[]conversation.Event{toolEvent(1, "started")}, []string{"Working…"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupChatFixture(t, test.events...)
				f.worker.checkLinkedChat(testGroup)
				<-f.worker.room(testGroup).output.Reader.Done
				if len(f.posted) != len(test.titles) {
					t.Fatalf("posts=%+v", f.posted)
				}
				for i, title := range test.titles {
					post := f.posted[i]
					start := strings.Index(post.Text, title)
					want := agentTextEntity{Type: "bold", Offset: textWidth(post.Text[:max(start, 0)]), Length: textWidth(title)}
					found := false
					for _, entity := range post.Entities {
						found = found || entity == want
					}
					if start < 0 || !found {
						t.Fatalf("post %d has no bold %q: %q %+v", i, title, post.Text, post.Entities)
					}
				}
			})
		})
	}
}
