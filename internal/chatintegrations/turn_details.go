package chatintegrations

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TurnSelectionLabels(event conversation.Event) (model, effort string) {
	model, _ = event.Data["model"].(string)
	effort, _ = event.Data["effort"].(string)
	if agent, found := agents.Lookup(event.Agent); found {
		if choice, ok := agent.Model(model); ok {
			model = choice.Label
		}
		if choice, ok := agent.Effort(effort); ok {
			effort = choice.Label
		}
	}
	if model == "" {
		model = "unknown"
	}
	if effort == "" {
		effort = "unknown"
	}
	return model, effort
}

func UsageFigure(usage map[string]any, incomplete any, metric string, explainIncomplete bool) string {
	tokens, ok := EventInteger(usage[metric])
	switch {
	case !ok || tokens < 0:
		return "unknown"
	case ContainsMetric(incomplete, metric):
		value := "≈" + formatTurnTokens(tokens)
		if explainIncomplete {
			value += " (incomplete)"
		}
		return value
	default:
		return formatTurnTokens(tokens)
	}
}

func formatTurnTokens(tokens int64) string {
	if tokens < 1000 {
		return strconv.FormatInt(tokens, 10)
	}
	if tokens < 1_000_000 {
		return fmt.Sprintf("%.1fk", float64(tokens)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(tokens)/1_000_000)
}

func EventDuration(event conversation.Event) string {
	ms, ok := EventInteger(event.Data["duration_ms"])
	if !ok || ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return ""
	}
	return (time.Duration(ms) * time.Millisecond).Round(100 * time.Millisecond).String()
}

func EventInteger(raw any) (int64, bool) {
	switch value := raw.(type) {
	case int:
		return int64(value), true
	case int32:
		return int64(value), true
	case int64:
		return value, true
	case float64:
		if value >= math.MinInt64 && value < 1<<63 && math.Trunc(value) == value {
			return int64(value), true
		}
	}
	return 0, false
}

func ContainsMetric(raw any, key string) bool {
	var values []any
	switch list := raw.(type) {
	case []string:
		return slices.Contains(list, key)
	case []any:
		values = list
	case bson.A:
		values = list
	}
	return slices.ContainsFunc(values, func(value any) bool {
		name, _ := value.(string)
		return name == key
	})
}
