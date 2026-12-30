package agents

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// subscriptionMeasurementStep is both the difference between two reset times
// that still name the same reset, and how often an unchanged window is worth
// recording as measured again: a provider can repeat one on every turn.
const subscriptionMeasurementStep = time.Minute

// SubscriptionUsage is what is known about the usage of an agent's
// subscription. No windows is an answer of the provider: it limits nothing
// now. Usage nobody measured yet has no SubscriptionUsage at all.
type SubscriptionUsage struct {
	// Plan is the provider's own name of the subscription.
	Plan       string               `bson:"plan,omitempty" json:"plan,omitempty"`
	MeasuredAt time.Time            `bson:"measured_at" json:"measured_at"`
	Windows    []SubscriptionWindow `bson:"windows" json:"windows"`
}

// SubscriptionWindow is one usage limit as last measured. Its scope and
// duration identify it: providers differ in the names of their windows and in
// which of them they report. A missing window means no data, never zero usage.
type SubscriptionWindow struct {
	// Scope is the provider's name or key of the model the limit is for; empty
	// is the general limit.
	Scope           string    `bson:"scope,omitempty" json:"scope,omitempty"`
	DurationMinutes int64     `bson:"duration_minutes" json:"duration_minutes"`
	UsedPercent     int64     `bson:"used_percent" json:"used_percent"`
	ResetsAt        time.Time `bson:"resets_at" json:"resets_at"`
	MeasuredAt      time.Time `bson:"measured_at" json:"measured_at"`
}

// AppendSubscriptionWindow adds a window as a provider reports it, with its
// reset in Unix seconds. One with an unknown or impossible field is left out.
func AppendSubscriptionWindow(windows []SubscriptionWindow, scope string, minutes *int64, percent, resetsAt *float64, measured time.Time) []SubscriptionWindow {
	const maxUnixSeconds = 253402300799 // the last second JSON can carry as a date
	if minutes == nil || *minutes < 1 || percent == nil || *percent < 0 || resetsAt == nil || *resetsAt < 1 || *resetsAt > maxUnixSeconds {
		return windows
	}
	return append(windows, SubscriptionWindow{Scope: scope, DurationMinutes: *minutes, UsedPercent: int64(math.Round(min(*percent, 100))),
		ResetsAt: time.Unix(int64(*resetsAt), 0).UTC(), MeasuredAt: measured.UTC()})
}

// CurrentSubscriptionWindows leaves out the windows that have reset.
func CurrentSubscriptionWindows(windows []SubscriptionWindow, now time.Time) []SubscriptionWindow {
	return slices.DeleteFunc(slices.Clone(windows), func(w SubscriptionWindow) bool { return !now.Before(w.ResetsAt) })
}

// MergeSubscriptionWindows applies newer measurements to the known windows,
// the general ones first, then shortest first. A window the report does not
// have keeps its last measurement until it resets. changed is false when there
// is nothing worth recording.
func MergeSubscriptionWindows(known, reported []SubscriptionWindow, now time.Time) (merged []SubscriptionWindow, changed bool) {
	merged = CurrentSubscriptionWindows(known, now)
	for _, window := range CurrentSubscriptionWindows(reported, now) {
		index := slices.IndexFunc(merged, func(w SubscriptionWindow) bool {
			return w.Scope == window.Scope && w.DurationMinutes == window.DurationMinutes
		})
		switch {
		case index < 0:
			merged, changed = append(merged, window), true
		case window.supersedes(merged[index]):
			merged[index], changed = window, true
		}
	}
	SortSubscriptionWindows(merged)
	return merged, changed
}

// SortSubscriptionWindows puts the general windows first, shortest first.
func SortSubscriptionWindows(windows []SubscriptionWindow) {
	slices.SortFunc(windows, func(a, b SubscriptionWindow) int {
		return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.DurationMinutes, b.DurationMinutes))
	})
}

// SameSubscriptionReset reports whether two reset times name the same reset.
func SameSubscriptionReset(a, b time.Time) bool {
	return a.Sub(b).Abs() < subscriptionMeasurementStep
}

func (w SubscriptionWindow) supersedes(known SubscriptionWindow) bool {
	newer := w.MeasuredAt.Sub(known.MeasuredAt)
	same := w.UsedPercent == known.UsedPercent && SameSubscriptionReset(w.ResetsAt, known.ResetsAt)
	return newer >= 0 && (!same || newer >= subscriptionMeasurementStep)
}
