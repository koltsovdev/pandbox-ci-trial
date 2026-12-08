package chatintegrations

import (
	"slices"
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const compactNoticeMemory = 256

// CompactNotices remembers confirmed occurrences for one conversation link.
type CompactNotices struct {
	seen map[conversation.Role][]string
}

func (notices *CompactNotices) Seen(role conversation.Role, id string) bool {
	return id != "" && slices.Contains(notices.seen[role], id)
}

func (notices *CompactNotices) Remember(role conversation.Role, id string) {
	if id == "" {
		return
	}
	if notices.seen == nil {
		notices.seen = make(map[conversation.Role][]string, 2)
	}
	ids := notices.seen[role]
	if len(ids) == compactNoticeMemory {
		copy(ids, ids[1:])
		ids = ids[:len(ids)-1]
	}
	notices.seen[role] = append(ids, id)
}

type CompactionNotice struct {
	ID, Text, Trigger, Model string
}

func DescribeCompaction(current conversation.Conversation, event conversation.Event) (CompactionNotice, bool) {
	trigger, _ := event.Data["trigger"].(string)
	if !event.Role.Valid() || trigger != "auto" && trigger != "manual" {
		return CompactionNotice{}, false
	}
	author := AnswerAgentSpec(current, event)
	who := "Agent"
	if agent, ok := agents.Lookup(author.Kind); ok {
		who = agent.Label
	}
	text := who + " compacted its conversation's context (" + trigger
	if count, ok := EventInteger(event.Data["threshold"]); trigger == "auto" && ok && count >= 0 {
		text += " — threshold " + CompactTokenCount(count)
	}
	text += ")."
	if count, ok := EventInteger(event.Data["before_tokens"]); ok && count >= 0 {
		text += " Before: " + CompactTokenCount(count) + "."
	}
	if count, ok := EventInteger(event.Data["after_tokens"]); ok && count >= 0 {
		text += " After: " + CompactTokenCount(count) + "."
	}
	id, _ := event.Data["occurrence_id"].(string)
	return CompactionNotice{ID: id, Text: text, Trigger: trigger, Model: safeCompactModel(author.Model)}, true
}

func safeCompactModel(model string) string {
	if len(model) > 100 {
		return ""
	}
	for _, r := range model {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._/-", r)) {
			return ""
		}
	}
	return model
}
