package chatintegrations

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func StatusRoleLabel(role conversation.Role) string {
	if role == conversation.Peer {
		return "Peer"
	}
	return "Primary"
}

func PrependChatSummary(header, summary string, maxRunes int) string {
	remaining := maxRunes - utf8.RuneCountInString(header)
	if remaining < 0 || header == "" {
		return ""
	}
	if summary == "" || remaining <= 2 {
		return header
	}
	summary = strings.Join(strings.Fields(summary), " ")
	chars := []rune(summary)
	limit := min(200, remaining-2)
	if len(chars) > limit {
		summary = string(chars[:limit-1]) + "…"
	}
	return strings.TrimRight(summary, ".!?。！？") + ". " + header
}

func FormatChatHeader(snapshot conversation.Snapshot, sandboxName string, mode credentials.ChannelHeaderMode) string {
	if mode.Effective() == credentials.ChannelHeaderOff || snapshot.SessionID == "" || len(snapshot.Participants) == 0 {
		return ""
	}
	pair := len(snapshot.Participants) > 1
	var segments []string
	for _, role := range []conversation.Role{conversation.Primary, conversation.Peer} {
		for _, participant := range snapshot.Participants {
			if participant.Role != role {
				continue
			}
			text := formatHeaderParticipant(participant, mode == credentials.ChannelHeaderFull)
			if pair {
				text = StatusRoleLabel(role) + " " + text
			}
			segments = append(segments, text)
			break
		}
	}
	if len(segments) == 0 {
		return ""
	}
	technical := strings.Join(segments, " | ")
	if sandboxName == "" {
		return technical
	}
	if technical == "" {
		return sandboxName
	}
	return technical + " · " + sandboxName
}

func formatHeaderParticipant(participant conversation.ParticipantSnapshot, showContext bool) string {
	agent, known := agents.Lookup(participant.Agent.Kind)
	if !known {
		return "Agent"
	}
	var fields []string
	if process := participant.Process; process != nil {
		version := process.CLIVersion
		for _, prefix := range []string{"Claude Code ", "Codex ", "codex-cli "} {
			version = strings.TrimPrefix(version, prefix)
		}
		if version := PublicIdentifier(version); version != "" {
			version = "v" + strings.TrimPrefix(version, "v")
			if agent.Kind == agents.Claude {
				version = "Claude Code " + version
			}
			fields = append(fields, version)
		}
	}
	model, effort, tier := participant.Agent.Model, participant.Agent.Effort, participant.Agent.ServiceTier
	var confirmed []string
	if selection := participant.Selection; selection != nil {
		model, effort, tier, confirmed = selection.Model, selection.Effort, selection.ServiceTier, selection.Confirmed
	}
	modelLabel := PublicIdentifier(model)
	if entry, ok := agent.Model(model); ok {
		modelLabel = entry.Label
	}
	effortLabel := PublicIdentifier(effort)
	if entry, ok := agent.Effort(effort); ok {
		effortLabel = entry.Label
	}
	for _, field := range []struct{ name, label string }{{"model", modelLabel}, {"effort", effortLabel}} {
		if field.label != "" {
			fields = append(fields, field.label)
		} else if slices.Contains(confirmed, field.name) {
			fields = append(fields, field.name+" none")
		}
	}
	if agent.Kind == agents.Codex && tier == conversation.ServiceTierFast {
		fields = append(fields, "⚡ Fast")
	}
	context := participant.Context
	if showContext && context != nil && context.Used >= 0 && context.Limit != nil && *context.Limit > 0 &&
		context.Percentage != nil && *context.Percentage >= 0 &&
		(agent.Kind != agents.Codex || context.Model != "" && context.Model == model) {
		fields = append(fields, fmt.Sprintf("%d%% · %s / %s", *context.Percentage, CompactTokenCount(context.Used), CompactTokenCount(*context.Limit)))
	}
	return strings.Join(fields, " · ")
}
