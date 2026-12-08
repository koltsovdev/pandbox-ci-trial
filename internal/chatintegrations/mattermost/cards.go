package mattermost

import (
	"math"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type outputCard struct {
	Title    string      `json:"title"`
	Fallback string      `json:"fallback,omitempty"`
	Text     string      `json:"text,omitempty"`
	Color    string      `json:"color"`
	Footer   string      `json:"footer,omitempty"`
	Fields   []cardField `json:"fields,omitempty"`
}

type cardField struct {
	Title string `json:"title"`
	Value string `json:"value"`
	Short bool   `json:"short"`
}

const (
	cardInfo    = "#3c6fd8"
	cardSuccess = "#2e7d32"
	cardWarning = "#b86b0d"
	cardError   = "#c62828"
)

func newOutputCard(title, color string) outputCard {
	return outputCard{Title: title, Fallback: title, Color: color}
}

func (c *outputCard) addField(title, value string, short bool) {
	if value != "" {
		c.Fields = append(c.Fields, cardField{Title: title, Value: value, Short: short})
	}
}

func turnCard(event conversation.Event) outputCard {
	title, color := turnCardTitle(eventText(event, "status"))
	if eventText(event, "kind") == "background" {
		title += " · background turn"
	}
	card := outputCard{Title: title, Color: color}
	card.Text = cardPlainText.Replace(eventText(event, "failure"))
	if card.Text == "" {
		card.Text = strings.ReplaceAll(eventText(event, "reason"), "_", " ")
	}
	model, effort := chatintegrations.TurnSelectionLabels(event)
	card.addField("Model", model, true)
	card.addField("Effort", effort, true)
	if event.Agent == agents.Codex {
		tier := "Unknown"
		switch eventText(event, "service_tier") {
		case conversation.ServiceTierFast:
			tier = "Fast"
		case "default":
			tier = "Default"
		}
		card.addField("Service Tier", tier, true)
	}
	usage := eventDocument(event.Data["usage"])
	incomplete := event.Data["usage_incomplete"]
	if usage != nil || hasIncompleteUsage(incomplete) {
		card.addField("Input Total", chatintegrations.UsageFigure(usage, incomplete, "input_tokens", true), true)
		card.addField("Output Total", chatintegrations.UsageFigure(usage, incomplete, "output_tokens", true), true)
		if usage["cached_input_tokens"] != nil || chatintegrations.ContainsMetric(incomplete, "cached_input_tokens") {
			card.addField("Cached Total", chatintegrations.UsageFigure(usage, incomplete, "cached_input_tokens", true), true)
		}
	}
	timing := chatintegrations.EventDuration(event)
	if timing == "" {
		timing = "unknown"
	}
	card.addField("Execution time", timing, true)
	addAdditionalUsageFields(&card, usage, incomplete)
	if result := eventText(event, "local_command_result"); result != "" {
		if event.Data["truncated_for_storage"] == true {
			result += "…"
		}
		label := "Command result"
		if command := eventText(event, "local_command"); command != "" {
			label += " · /" + cardPlainText.Replace(command)
		}
		card.addField(label, cardPlainText.Replace(result), false)
	}
	return card
}

func turnCardTitle(state string) (string, string) {
	switch state {
	case "completed":
		return "Done", "#57F287"
	case "failed":
		return "Turn failed", "#ED4245"
	case "interrupted":
		return "Interrupted", "#E67E22"
	case "lost":
		return "Turn lost", "#ED4245"
	default:
		return "Turn outcome unknown", "#5865F2"
	}
}

func hasIncompleteUsage(raw any) bool {
	switch list := raw.(type) {
	case []string:
		return len(list) > 0
	case []any:
		return len(list) > 0
	case bson.A:
		return len(list) > 0
	}
	return false
}

func addAdditionalUsageFields(card *outputCard, usage map[string]any, incomplete any) {
	for _, field := range []struct{ key, label string }{
		{"cache_creation_input_tokens", "Cache creation tokens"}, {"reasoning_output_tokens", "Reasoning tokens"}, {"cost_usd", "Cost (USD)"},
	} {
		var value string
		if field.key == "cost_usd" {
			cost, ok := usage[field.key].(float64)
			if ok && cost >= 0 && !math.IsInf(cost, 0) {
				value = strconv.FormatFloat(cost, 'f', -1, 64)
			}
			if chatintegrations.ContainsMetric(incomplete, field.key) {
				if value == "" {
					value = "unknown"
				} else {
					value += " (incomplete)"
				}
			}
		} else if usage[field.key] != nil || chatintegrations.ContainsMetric(incomplete, field.key) {
			value = chatintegrations.UsageFigure(usage, incomplete, field.key, true)
		}
		card.addField(field.label, value, true)
	}
}

func eventText(event conversation.Event, key string) string {
	value, _ := event.Data[key].(string)
	return value
}

func eventDocument(raw any) map[string]any {
	return chatintegrations.EventDocument(raw)
}
