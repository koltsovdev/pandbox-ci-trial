package agents

import (
	"reflect"
	"testing"
	"time"
)

func TestMergeSubscriptionWindows(t *testing.T) {
	const hours5, week = 5 * 60, 7 * 24 * 60
	now := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	window := func(minutes, percent int64, resets, measured time.Duration) SubscriptionWindow {
		return SubscriptionWindow{DurationMinutes: minutes, UsedPercent: percent, ResetsAt: now.Add(resets), MeasuredAt: now.Add(measured)}
	}
	model := func(w SubscriptionWindow, scope string) SubscriptionWindow { w.Scope = scope; return w }
	list := func(windows ...SubscriptionWindow) []SubscriptionWindow { return windows }
	known := list(window(hours5, 10, time.Hour, -time.Hour), window(week, 40, 48*time.Hour, -30*time.Second))
	for name, test := range map[string]struct {
		known, reported, want []SubscriptionWindow
		changed               bool
	}{
		"first measurement": {nil, list(window(week, 0, time.Hour, 0)), list(window(week, 0, time.Hour, 0)), true},
		"only the reported window is replaced": {known, list(window(week, 41, 48*time.Hour, 0)),
			list(known[0], window(week, 41, 48*time.Hour, 0)), true},
		"new window sorted by duration": {known[1:], list(window(hours5, 1, time.Hour, 0)), list(window(hours5, 1, time.Hour, 0), known[1]), true},
		"a model has its own limit of the same length": {known, list(model(window(week, 5, 48*time.Hour, 0), "model")),
			list(known[0], known[1], model(window(week, 5, 48*time.Hour, 0), "model")), true},
		"older measurement":            {known, list(window(week, 90, 48*time.Hour, -time.Minute)), known, false},
		"same numbers within a minute": {known, list(window(week, 40, 48*time.Hour, 0)), known, false},
		"reset time jitter":            {known, list(window(week, 40, 48*time.Hour+2*time.Second, 0)), known, false},
		"same numbers after a minute":  {known, list(window(hours5, 10, time.Hour, 0)), list(window(hours5, 10, time.Hour, 0), known[1]), true},
		"another reset time":           {known, list(window(week, 40, 72*time.Hour, 0)), list(known[0], window(week, 40, 72*time.Hour, 0)), true},
		"reported window has reset":    {known, list(window(week, 90, 0, 0)), known, false},
		"known window has reset":       {list(window(hours5, 99, 0, -time.Hour), known[1]), list(window(week, 41, 48*time.Hour, 0)), list(window(week, 41, 48*time.Hour, 0)), true},
	} {
		t.Run(name, func(t *testing.T) {
			got, changed := MergeSubscriptionWindows(test.known, test.reported, now)
			if changed != test.changed || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("changed %v, windows %+v; want %v, %+v", changed, got, test.changed, test.want)
			}
		})
	}
}
