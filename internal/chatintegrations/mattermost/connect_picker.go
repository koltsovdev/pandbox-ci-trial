package mattermost

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

const connectPageSize = 10

// Every channel member can see this post. Never substitute a task or recap
// for an absent user title, or include the profile's configuration.
func connectDescription(sandbox session.Record, room conversation.Conversation, profile string, now time.Time) string {
	heading := connectField(chatintegrations.SandboxRoomName(sandbox))
	if title := strings.TrimSpace(sandbox.Title); title != "" {
		heading += " · " + connectField(title)
	}
	if !sandbox.CreatedAt.IsZero() {
		heading += " · " + connectAge(now.Sub(sandbox.CreatedAt))
	}

	path := session.SafeRepositoryPath(sandbox.RepositoryPath)
	if path == "" {
		path = "no repository"
	} else if runes := []rune(path); len(runes) > 80 {
		path = string(runes[:35]) + "…" + string(runes[len(runes)-44:])
	}
	fields := []string{heading, connectField(path), connectField(profile)}
	participants := room.Snapshot().Participants
	if room.Paired() {
		primary, peer := participants[0], participants[1]
		if primary.Role == conversation.Peer {
			primary, peer = peer, primary
		}
		fields = append(fields, connectAgent(primary, " ")+" + "+connectAgent(peer, " "))
	} else if len(participants) > 0 {
		fields = append(fields, connectAgent(participants[0], " · "))
	}
	return strings.Join(fields, " · ")
}

func connectAgent(p conversation.ParticipantSnapshot, separator string) string {
	model, effort, _ := chatintegrations.StatusSelection(p)
	return strings.Join([]string{connectField(model), connectField(effort), "ctx " + connectContext(p)}, separator)
}

func connectListRow(number int, room chatintegrations.ConnectRoom, here bool) (string, string) {
	line := fmt.Sprintf("%d. %s", number, room.Description)
	if here {
		return line + " · connected here", ""
	}
	if room.Link != (chatintegrations.ChatLink{}) {
		line += " · in " + room.Link.ProviderName()
	}
	return line, connectField(room.Name)
}

// Markdown escaping does not disable automatic links to plain hostnames.
var connectDomainSuffix = regexp.MustCompile(`(?i)\.([a-z]{2,})\b`)

func connectField(text string) string {
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, "\x00", "")), " ")
	if text == "" {
		return "—"
	}
	text = connectDomainSuffix.ReplaceAllString(cutCardText(text, 80), "\u200b.$1")
	return planMarkdown.Replace(cardPlainText.Replace(text))
}

func connectContext(p conversation.ParticipantSnapshot) string {
	c := p.Context
	if c == nil || c.Used < 0 {
		return "—"
	}
	model := p.Agent.Model
	if p.Selection != nil {
		model = p.Selection.Model
	}
	if p.Agent.Kind == agents.Codex && (c.Model == "" || c.Model != model) {
		return "—"
	}
	// The configured percentage may refer to a compaction threshold.
	if c.Window != nil && *c.Window > 0 {
		return fmt.Sprintf("%d%%", int(100*float64(c.Used)/float64(*c.Window)))
	}
	if c.PercentageBase == "window" && c.Percentage != nil && *c.Percentage >= 0 {
		return fmt.Sprintf("%d%%", *c.Percentage)
	}
	return "—"
}

func connectAge(age time.Duration) string {
	for _, unit := range []struct {
		duration time.Duration
		name     string
	}{{24 * time.Hour, "day"}, {time.Hour, "hour"}, {time.Minute, "minute"}} {
		if n := age / unit.duration; n >= 1 {
			if n == 1 {
				return "1 " + unit.name + " ago"
			}
			return fmt.Sprintf("%d %ss ago", n, unit.name)
		}
	}
	return "just now"
}
