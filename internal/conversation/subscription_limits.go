package conversation

import (
	"cmp"
	"encoding/json"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// Claude subscription usage in the output of a live process. It belongs to the
// provider connection, not to the conversation: a report is handed on, and
// nothing of it is stored or published here. Every field is read on its own,
// so an unknown shape is no data and cannot cost the row or the process.

// SubscriptionReport is what one Claude process said about its subscription.
type SubscriptionReport struct {
	OwnerID, ExecutionID string
	Windows              []agents.SubscriptionWindow
}

const claudeLimitRow = "rate_limit_event"

// claudeWindows are the windows V1 knows in a Claude rate limit row. Either
// can be missing.
var claudeWindows = map[string]int64{"five_hour": 5 * 60, "seven_day": 7 * 24 * 60}

// parseClaudeLimits reads the windows of a rate_limit_event row, whose
// utilization goes from 0 to 1.
func parseClaudeLimits(line []byte) []observation {
	var row struct {
		WrittenAt json.RawMessage `json:"written_at"`
		Info      struct {
			Windows map[string]json.RawMessage `json:"unifiedWindows"`
			Scopes  json.RawMessage            `json:"usageScopes"`
		} `json:"rate_limit_info"`
	}
	if json.Unmarshal(line, &row) != nil {
		return nil
	}
	var written time.Time
	_ = json.Unmarshal(row.WrittenAt, &written) // zero: measured when it is read
	var windows []agents.SubscriptionWindow
	for name, minutes := range claudeWindows {
		var window struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    *float64 `json:"resetsAt"`
		}
		if json.Unmarshal(row.Info.Windows[name], &window) != nil || window.Utilization == nil {
			continue
		}
		percent := *window.Utilization * 100
		windows = agents.AppendSubscriptionWindow(windows, "", &minutes, &percent, window.ResetsAt, written)
	}
	if len(windows) == 0 {
		return nil
	}
	windows = appendClaudeModelLimits(windows, row.Info.Scopes, written)
	return []observation{{kind: obsLimits, limits: windows}}
}

// appendClaudeModelLimits adds the limits that some models have to themselves.
// Claude names them by an opaque key: the one the turn counted toward is
// "claimed", the rest are "others". They come without a duration, so each takes
// the one of the general window that resets with it, and is left out without
// such a window. The field is undocumented: any other shape is no data.
func appendClaudeModelLimits(windows []agents.SubscriptionWindow, raw json.RawMessage, written time.Time) []agents.SubscriptionWindow {
	type limit struct {
		Scope       string   `json:"usage_scope"`
		Utilization *float64 `json:"utilization"`
		ResetsAt    *float64 `json:"resets_at"`
	}
	var scopes struct {
		Claimed json.RawMessage            `json:"claimed"`
		Others  map[string]json.RawMessage `json:"others"`
	}
	_ = json.Unmarshal(raw, &scopes) // reads what it can
	general := windows
	add := func(raw json.RawMessage, scope string) {
		var model limit
		if json.Unmarshal(raw, &model) != nil || model.Utilization == nil || model.ResetsAt == nil {
			return
		}
		if scope = cmp.Or(scope, model.Scope); scope == "" {
			return
		}
		var minutes int64 // the longest, should two windows reset together
		for _, window := range general {
			if agents.SameSubscriptionReset(window.ResetsAt, time.Unix(int64(*model.ResetsAt), 0)) {
				minutes = max(minutes, window.DurationMinutes)
			}
		}
		percent := *model.Utilization * 100
		windows = agents.AppendSubscriptionWindow(windows, scope, &minutes, &percent, model.ResetsAt, written)
	}
	add(scopes.Claimed, "")
	for scope, raw := range scopes.Others {
		add(raw, scope)
	}
	return windows
}

// reportLimits hands the windows on. A provider's own time is kept unless it
// is in the future: that would hide every later measurement.
func (r *runner) reportLimits(a *Participant, windows []agents.SubscriptionWindow) {
	report := r.service.subscriptionReport
	if report == nil {
		return
	}
	now := r.service.now().UTC()
	for index := range windows {
		if measured := windows[index].MeasuredAt; measured.IsZero() || measured.After(now) {
			windows[index].MeasuredAt = now
		}
	}
	report(SubscriptionReport{OwnerID: r.conv.OwnerID, ExecutionID: a.ExecutionID, Windows: windows})
}
