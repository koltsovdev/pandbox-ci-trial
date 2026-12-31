package chatintegrations

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// QuestionText turns a question of the agent, or a merge request that waits
// for the user, into its text for a connected chat. The event of a closed question has no text: the answer reaches the
// chat as the message it is.
func QuestionText(event conversation.Event) conversation.Event {
	event.Data = maps.Clone(event.Data)
	delete(event.Data, "text")
	field := func(data map[string]any, name string) string {
		value, _ := data[name].(string)
		return value
	}
	if event.Data["phase"] == conversation.MergeOpen {
		title, site := "Merge request", "GitLab"
		if strings.HasPrefix(field(event.Data, "merge_url"), "https://github.com/") {
			title, site = "Question", "GitHub"
		}
		event.Data["text"] = fmt.Sprintf("**%s #%d waits for you: %s**\n%s\n\nWhat changes: %s\n\nHow it was tested: %s\n\nWhat to look at: %s\n\nDecide on the Questions page or in %s.",
			title, questionNumber(event.Data["question_id"]), field(event.Data, "question"), field(event.Data, "merge_url"),
			field(event.Data, "done"), field(event.Data, "checked"), field(event.Data, "attention"), site)
		return event
	}
	if event.Data["phase"] != "asked" {
		return event
	}
	var text strings.Builder
	fmt.Fprintf(&text, "**Question #%d: %s**", questionNumber(event.Data["question_id"]), field(event.Data, "question"))
	if event.Data["blocks_task"] == true {
		text.WriteString("\nBlocks the task")
	}
	fmt.Fprintf(&text, "\n\n%s\n\n%s\n", field(event.Data, "context"), field(event.Data, "problem"))
	recommended := questionNumber(event.Data["recommended"])
	for index, option := range questionOptions(event.Data["options"]) {
		number := int64(index + 1)
		fmt.Fprintf(&text, "\n**%d. %s**", number, field(option, "label"))
		if number == recommended {
			text.WriteString(" (recommended)")
		}
		// Not a list marker: both chats would render "+" and "-" as bullets.
		fmt.Fprintf(&text, "\nPros: %s\nCons: %s\nEffort: %s\n", field(option, "pros"), field(option, "cons"), questionEffort(option["effort_hours"]))
	}
	fmt.Fprintf(&text, "\nRecommended: %d. %s\n\nReply here or answer on the Questions page.", recommended, field(event.Data, "reason"))
	event.Data["text"] = text.String()
	return event
}

// questionNumber reads a number of a live event or of a stored one.
func questionNumber(value any) int64 {
	switch number := value.(type) {
	case int:
		return int64(number)
	case int32:
		return int64(number)
	case int64:
		return number
	}
	return 0
}

func questionOptions(value any) []map[string]any {
	switch list := value.(type) {
	case []map[string]any:
		return list
	case bson.A:
		options := make([]map[string]any, 0, len(list))
		for _, option := range list {
			options = append(options, EventDocument(option))
		}
		return options
	}
	return nil
}

func questionEffort(value any) string {
	hours, _ := value.(float64)
	if hours == 0 {
		return "no work"
	}
	return "about " + strconv.FormatFloat(hours, 'f', -1, 64) + " h"
}
