package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// SubscriptionLimits is the entire owner resource, including disconnected
// providers. A new frame replaces both sides, including any old usage.
type SubscriptionLimits struct {
	Codex  Subscription `json:"codex"`
	Claude Subscription `json:"claude"`
}

type Subscription struct {
	Connected bool               `json:"connected"`
	Usage     *SubscriptionUsage `json:"usage,omitempty"`
}

type SubscriptionUsage struct {
	Plan             string               `json:"plan,omitempty"`
	MeasuredAt       time.Time            `json:"measured_at"`
	Windows          []SubscriptionWindow `json:"windows"`
	WindowsTruncated bool                 `json:"windows_truncated,omitempty"`
}

type SubscriptionWindow struct {
	Scope           string    `json:"scope,omitempty"`
	DurationMinutes int64     `json:"duration_minutes"`
	UsedPercent     int64     `json:"used_percent"`
	ResetsAt        time.Time `json:"resets_at"`
	MeasuredAt      time.Time `json:"measured_at"`
}

// CardWindows bounds both providers together within a 64 KiB frame,
// even with fully escaped plan and scope labels.
const CardWindows = 24

// NewSubscription distinguishes no measurement from an explicit empty
// window list. The client can hide expired windows by its own clock.
func NewSubscription(connected bool, usage *agents.SubscriptionUsage) Subscription {
	value := Subscription{Connected: connected}
	if !connected || usage == nil {
		return value
	}
	windows := make([]SubscriptionWindow, min(len(usage.Windows), CardWindows))
	for i, w := range usage.Windows[:len(windows)] {
		scope, _ := cut(w.Scope, CardLabelBytes)
		windows[i] = SubscriptionWindow{Scope: scope, DurationMinutes: w.DurationMinutes, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt, MeasuredAt: w.MeasuredAt}
	}
	value.Usage = &SubscriptionUsage{Plan: label(usage.Plan), MeasuredAt: usage.MeasuredAt, Windows: windows, WindowsTruncated: len(usage.Windows) > len(windows)}
	return value
}
