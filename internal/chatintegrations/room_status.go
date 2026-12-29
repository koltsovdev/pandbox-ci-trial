package chatintegrations

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// ParticipantStatusFields renders the public fields common to chat providers.
func ParticipantStatusFields(p conversation.ParticipantSnapshot, sandbox string, now time.Time, clean func(string) string, add func(string, string, bool)) {
	activity := StateLabel(string(p.State))
	if p.State == conversation.AgentReady && len(p.BackgroundTasks) > 0 {
		activity = "Working"
	}
	uptime, version := "no process", "no process"
	if process := p.Process; process != nil {
		uptime, version = "unknown", "unknown"
		if process.StartedAt != nil && !process.StartedAt.After(now) {
			uptime = now.Sub(*process.StartedAt).Truncate(time.Second).String()
		}
		raw := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(process.CLIVersion, "Claude Code "), "Codex "), "codex-cli ")
		if v := PublicIdentifier(raw); v != "" {
			version = "v" + strings.TrimPrefix(v, "v")
			if p.Agent.Kind == agents.Claude {
				version = "Claude Code " + version
			}
		}
	}
	model, effort, speed := StatusSelection(p)
	if model == "" {
		model = "Model unavailable"
	}
	totals := p.UsageTotals
	add("Project", "`/workspace/repo`", false)
	add("Activity", activity, true)
	add("Uptime", uptime, true)
	add("Tokens In", statusTokenCount(totals.Usage.InputTokens, slices.Contains(totals.Incomplete, "input_tokens")), true)
	add("Tokens Out", statusTokenCount(totals.Usage.OutputTokens, slices.Contains(totals.Incomplete, "output_tokens")), true)
	add("Model", model, true)
	add("Version", version, true)
	add("Reasoning", effort, true)
	add("Sandbox", clean(sandbox), true)
	add("Speed", speed, true)
	add("Thread", clean(p.NativeConversationID), true)
	add("Last turn", statusLastTurn(p.LastTurn, p.Agent, clean), true)
	add("Observation", statusObservation(p.Observation, now, clean), true)
	add("Connection to the agent", statusRuntime(p), true)
	add("Connection to Pandbox", "connected", true)
}

// StatusSelection uses the current process selection when available.
func StatusSelection(p conversation.ParticipantSnapshot) (model, effort, speed string) {
	values := conversation.Selection{Model: p.Agent.Model, Effort: p.Agent.Effort, ServiceTier: p.Agent.ServiceTier}
	var confirmed []string
	if running := p.Selection; running != nil {
		values, confirmed = running.Selection, running.Confirmed
	}
	model, effort, speed = statusSelectionLabels(p.Agent.Kind, values)
	return statusSelectionValue("model", model, confirmed),
		statusSelectionValue("effort", effort, confirmed), speed
}

func statusSelectionLabels(kind string, values conversation.Selection) (model, effort, speed string) {
	agent, _ := agents.Lookup(kind)
	model, effort = PublicIdentifier(values.Model), PublicIdentifier(values.Effort)
	if entry, found := agent.Model(values.Model); found {
		model = entry.Label
	}
	if entry, found := agent.Effort(values.Effort); found {
		effort = entry.Label
	}
	if kind == agents.Codex && values.ServiceTier == conversation.ServiceTierFast {
		speed = "⚡ Fast"
	}
	return model, effort, speed
}

func statusSelectionValue(name, label string, confirmed []string) string {
	if label == "" && slices.Contains(confirmed, name) {
		return name + " none"
	}
	return label
}

func statusRuntime(p conversation.ParticipantSnapshot) string {
	if p.Stream == nil {
		if p.Process != nil {
			return "not observed yet"
		}
		return "no process"
	}
	switch p.Stream.State {
	case conversation.StreamAttached:
		return "connected"
	case conversation.StreamReconnecting:
		if !p.Stream.Since.IsZero() {
			return "lost since " + statusClock(p.Stream.Since) + ", reconnecting"
		}
		return "lost, reconnecting"
	default:
		return "unknown"
	}
}

func statusLastTurn(turn *conversation.LastTurn, spec conversation.AgentSpec, clean func(string) string) string {
	if turn == nil {
		return "none yet"
	}
	state := clean(turn.Status)
	if turn.Kind != "" && turn.Kind != "user" {
		state = clean(turn.Kind) + " " + state
	}
	duration := "duration unknown"
	if ms := turn.DurationMS; ms != nil && *ms >= 0 && *ms <= math.MaxInt64/int64(time.Millisecond) {
		duration = (time.Duration(*ms) * time.Millisecond).Round(100 * time.Millisecond).String()
	}
	parts := []string{state, duration}
	model, effort, speed := statusSelectionLabels(spec.Kind, turn.Selection)
	for _, label := range []string{model, effort, speed} {
		if label != "" {
			parts = append(parts, label)
		}
	}
	var in, out *int64
	if turn.Usage != nil {
		in, out = turn.Usage.InputTokens, turn.Usage.OutputTokens
	}
	parts = append(parts, statusTokenCount(in, slices.Contains(turn.UsageIncomplete, "input_tokens"))+" in / "+
		statusTokenCount(out, slices.Contains(turn.UsageIncomplete, "output_tokens"))+" out")
	return strings.Join(parts, " · ")
}

func statusObservation(o *execution.Observation, now time.Time, clean func(string) string) string {
	if o == nil {
		return "observation unavailable"
	}
	if o.State == "progress_unavailable" || o.PendingBoundary == "provider_boundary_unobservable" {
		return "progress not observable"
	}
	wait := map[string]string{"provider_tool_pending": "running a command", "provider_model_request_pending": "waiting for the model",
		"provider_outer_cell_pending": "waiting for an outer step"}[o.PendingBoundary]
	if wait == "" && o.PendingBoundary != "" {
		wait = "waiting (" + clean(strings.ReplaceAll(o.PendingBoundary, "_", " ")) + ")"
	}
	text := clean(strings.ReplaceAll(o.State, "_", " "))
	switch {
	case wait != "" && o.PendingSince != nil:
		text = wait + " since " + statusClock(*o.PendingSince) + " (" + now.Sub(*o.PendingSince).Truncate(time.Second).String() + " as of " + statusClock(now) + ")"
	case wait != "":
		text = wait + ", start unknown"
	case text == "":
		text = "state unknown"
	}
	if n := len(o.PendingOperations); n == 1 {
		text += " · 1 known pending operation"
	} else if n > 1 {
		text += fmt.Sprintf(" · %d known pending operations", n)
	}
	return text
}

func statusClock(t time.Time) string {
	return t.UTC().Format("15:04:05") + " UTC"
}

func statusTokenCount(value *int64, incomplete bool) string {
	if value == nil {
		return "unknown"
	}
	label := CompactTokenCount(*value)
	if incomplete {
		label = "≈" + label + " (incomplete)"
	}
	return label
}

// Provider values can outlive catalog entries. Only use short plain identifiers
// as fallbacks in the channel's Markdown header.
func PublicIdentifier(value string) string {
	if len(value) > 64 || strings.ContainsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-_+[]", r))
	}) {
		return ""
	}
	return value
}

func CompactTokenCount(tokens int64) string {
	switch {
	case tokens >= 1_000_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(tokens)/1_000_000), ".0") + "M"
	case tokens >= 1_000:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(tokens)/1_000), ".0") + "k"
	default:
		return strconv.FormatInt(tokens, 10)
	}
}
