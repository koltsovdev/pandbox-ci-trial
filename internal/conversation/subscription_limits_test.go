package conversation

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

func TestSubscriptionLimitRows(t *testing.T) {
	const resets = 1798628400
	written := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	scoped := func(windows, scopes string) string {
		return `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","unifiedWindows":` + windows + `,"usageScopes":` + scopes + `},"uuid":"u","session_id":"s","written_at":"2026-03-04T05:06:07Z"}`
	}
	claude := func(windows string) string { return scoped(windows, `{"others":{"utilization":0.9}}`) }
	const bothWindows = `{"five_hour":{"utilization":0.1,"resetsAt":1798610400},"seven_day":{"utilization":0.22,"resetsAt":1798628400}}`
	short := agents.SubscriptionWindow{DurationMinutes: 300, UsedPercent: 10, ResetsAt: time.Unix(1798610400, 0).UTC(), MeasuredAt: written}
	window := func(minutes, percent int64, measured time.Time) agents.SubscriptionWindow {
		return agents.SubscriptionWindow{DurationMinutes: minutes, UsedPercent: percent, ResetsAt: time.Unix(resets, 0).UTC(), MeasuredAt: measured}
	}
	model := func(scope string, percent int64) agents.SubscriptionWindow {
		limit := window(10080, percent, written)
		limit.Scope = scope
		return limit
	}
	earlier := model("a", 4)
	earlier.ResetsAt = earlier.ResetsAt.Add(-time.Second)
	for name, test := range map[string]struct {
		parse func([]byte) []observation
		row   string
		want  []agents.SubscriptionWindow
	}{
		"claude week only": {parseClaude, claude(`{"seven_day":{"utilization":0.22,"resetsAt":1798628400}}`), []agents.SubscriptionWindow{window(10080, 22, written)}},
		"claude both windows": {parseClaude, claude(`{"five_hour":{"utilization":1.2,"resetsAt":1798628400},"seven_day":{"utilization":0,"resetsAt":1798628400}}`),
			[]agents.SubscriptionWindow{window(300, 100, written), window(10080, 0, written)}},
		"claude one window unreadable": {parseClaude, claude(`{"five_hour":"soon","seven_day":{"utilization":0.225,"resetsAt":1798628400}}`), []agents.SubscriptionWindow{window(10080, 23, written)}},
		"claude without a reset time":  {parseClaude, claude(`{"seven_day":{"utilization":0.22}}`), nil},
		"claude without a percent":     {parseClaude, claude(`{"seven_day":{"resetsAt":1798628400}}`), nil},
		"claude reset beyond a date":   {parseClaude, claude(`{"seven_day":{"utilization":0.22,"resetsAt":1e15}}`), nil},
		"claude other windows":         {parseClaude, claude(`{"monthly":{"utilization":0.22,"resetsAt":1798628400}}`), nil},
		"claude no windows":            {parseClaude, `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed"}}`, nil},
		"claude unknown shape":         {parseClaude, `{"type":"rate_limit_event","rate_limit_info":["x"],"written_at":7}`, nil},
		"claude limits of models": {parseClaude, scoped(bothWindows, `{"claimed":{"usage_scope":"b","utilization":0.94,"resets_at":1798628400,"at_limit":false},"others":{"a":{"utilization":0.04,"resets_at":1798628400,"at_limit":false}}}`),
			[]agents.SubscriptionWindow{short, window(10080, 22, written), model("a", 4), model("b", 94)}},
		"claude limit of a model that resets a moment earlier": {parseClaude, scoped(bothWindows, `{"others":{"a":{"utilization":0.04,"resets_at":1798628399.9}}}`),
			[]agents.SubscriptionWindow{short, window(10080, 22, written), earlier}},
		"claude limit of a model without its window": {parseClaude, scoped(bothWindows, `{"others":{"a":{"utilization":0.04,"resets_at":1798628460},"b":{"utilization":0.04},"c":{"resets_at":1798628400}}}`),
			[]agents.SubscriptionWindow{short, window(10080, 22, written)}},
		"claude limits of models in another shape": {parseClaude, scoped(bothWindows, `{"claimed":["b"],"others":{"a":"x","b":{"utilization":0.04,"resets_at":1798628400}}}`),
			[]agents.SubscriptionWindow{short, window(10080, 22, written), model("b", 4)}},
		"claude scopes of another type": {parseClaude, scoped(bothWindows, `7`), []agents.SubscriptionWindow{short, window(10080, 22, written)}},
		// Codex usage is polled: two sources would disagree.
		"codex notification": {parseCodex, `{"method":"account/rateLimits/updated","params":{"rateLimits":{"limitId":"codex","primary":{"usedPercent":82,"windowDurationMins":10080,"resetsAt":1798628400}}}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			observations := test.parse([]byte(test.row))
			if test.want == nil {
				if len(observations) != 0 {
					t.Fatalf("got %+v, want nothing", observations)
				}
				return
			}
			if len(observations) != 1 || observations[0].kind != obsLimits {
				t.Fatalf("got %+v, want one report", observations)
			}
			got := observations[0].limits
			agents.SortSubscriptionWindows(got)
			if !slices.Equal(got, test.want) {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestSubscriptionLimitsAreReportedOutsideTheConversation(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	var mu sync.Mutex
	var reports []SubscriptionReport
	h.onRunner(func(r *runner) {
		r.service.SetSubscriptionReporter(func(report SubscriptionReport) {
			mu.Lock()
			defer mu.Unlock()
			reports = append(reports, report)
		})
	})
	reported := func(count int) func() bool {
		return func() bool { mu.Lock(); defer mu.Unlock(); return len(reports) == count }
	}
	before := h.describeEvents()
	now := h.clock.Now()
	claude := `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":0.5,"resetsAt":1798628400}}},"written_at":%q}` + "\n"
	h.executions.push(h.executionOf(Primary), "stdout", `{"type":"rate_limit_event","rate_limit_info":7}`+"\n"+fmt.Sprintf(claude, now.Add(-time.Hour).Format(time.RFC3339Nano)))
	h.eventually("the Claude report", reported(1))
	h.executions.push(h.executionOf(Primary), "stdout", fmt.Sprintf(claude, now.Add(time.Hour).Format(time.RFC3339Nano)))
	h.eventually("the second Claude report", reported(2))

	mu.Lock()
	defer mu.Unlock()
	for index, want := range []struct {
		measured time.Time
	}{{now.Add(-time.Hour)}, {now}} {
		got := reports[index]
		if got.OwnerID != "owner" || got.ExecutionID != h.executionOf(Primary) || !got.Windows[0].MeasuredAt.Equal(want.measured) {
			t.Errorf("report %d = %+v, want %+v", index, got, want)
		}
	}
	if after := h.describeEvents(); after != before {
		t.Fatalf("usage must not reach the conversation: before\n%s\nafter\n%s", before, after)
	}
}
