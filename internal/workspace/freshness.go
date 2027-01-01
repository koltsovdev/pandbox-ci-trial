package workspace

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
)

// Sources whose health the owner projection keeps a freshness deadline for.
var freshnessSources = []string{"runtime", "preparation", "metrics", "integrations"}

const (
	// inventoryFreshRefreshes full refresh periods keep inventory sources fresh.
	inventoryFreshRefreshes = 2
	// activityFreshTicks activity periods keep active preparation fresh.
	activityFreshTicks = 3
	// Allow half a collection interval for jitter before declaring metrics stale.
	metricsFreshness = observability.DiagnosticCollectionInterval * 3 / 2
)

func (m *Manager) freshnessLocked(owner *ownerProjection) map[string]int64 {
	return remainingFreshness(owner.sourceExpires, m.cfg.Now())
}

func remainingFreshness(deadlines map[string]time.Time, now time.Time) map[string]int64 {
	result := map[string]int64{}
	for source, deadline := range deadlines {
		result[source] = max(int64(0), deadline.Sub(now).Milliseconds())
	}
	return result
}

func cloneDeadlines(values map[string]time.Time) map[string]time.Time {
	result := map[string]time.Time{}
	for k, v := range values {
		result[k] = v
	}
	return result
}

// updateFreshnessLocked moves each source deadline only when the next
// projection carries a new observation or health for that source.
func (m *Manager) updateFreshnessLocked(owner *ownerProjection, next Snapshot) {
	if owner.sourceExpires == nil {
		owner.sourceExpires = map[string]time.Time{}
	}
	for _, source := range freshnessSources {
		if deadline, changed := m.sourceDeadline(&owner.snapshot, &next, source); changed {
			owner.sourceExpires[source] = deadline
		}
	}
}

func (m *Manager) sourceDeadline(current, next *Snapshot, source string) (time.Time, bool) {
	observed := next.SourceObservedAt[source]
	if observed.IsZero() {
		return time.Time{}, false
	}
	if next.SourceHealth[source] != "healthy" {
		return m.cfg.Now(), true
	}
	if observed.Equal(current.SourceObservedAt[source]) && next.SourceHealth[source] == current.SourceHealth[source] {
		return time.Time{}, false
	}
	return m.cfg.Now().Add(m.freshnessRemaining(next, source, observed)), true
}

// freshnessRemaining ages a healthy observation; Codex integrations carry
// their own authoritative freshness bound instead.
func (m *Manager) freshnessRemaining(next *Snapshot, source string, observed time.Time) time.Duration {
	if source == "integrations" && next.Integrations != nil && next.Integrations.Codex.FreshUntil != nil {
		return max(time.Duration(0), next.Integrations.Codex.FreshUntil.Sub(m.cfg.Now()))
	}
	ttl := inventoryFreshRefreshes * m.cfg.RefreshEvery
	switch {
	case source == "metrics":
		ttl = metricsFreshness
	case source == "preparation" && preparationActive(*next):
		ttl = activityFreshTicks * m.cfg.ActivityEvery
	}
	return min(ttl, max(time.Duration(0), ttl-m.cfg.Now().Sub(observed)))
}

func (m *Manager) heartbeatLocked(owner *ownerProjection) {
	m.refreshMobileCodexLocked(owner)
	m.notifyDueSettingsLocked(owner)
	frame := encodeFrame(Message{Type: "heartbeat", FreshForMS: m.freshnessLocked(owner)})
	// A mobile heartbeat is encoded when it leaves the queue.
	mobileClock := Frame{Type: "heartbeat", audience: audienceMobile, mobileClock: true, trafficType: frameTrafficType("heartbeat")}
	for client := range owner.clients {
		queued := frame
		if client.audience == audienceMobile {
			queued = mobileClock
		}
		if !client.enqueueLocked(queued, m.cfg.ClientQueueBytes) {
			m.dropClientLocked(owner, client, true)
		}
	}
}
