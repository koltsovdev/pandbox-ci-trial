package workspace

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

const trafficEvent = "workspace_stream_stats"

// Invalidation causes and refresh triggers are the complete label allowlist
// of workspace_stream_stats. They name an application owner, never an owner,
// resource, path or payload value.
const (
	CauseMutation       = "mutation"
	CauseLifecycle      = "lifecycle"
	CauseRecap          = "recap"
	CauseTerminal       = "terminal"
	causeTerminalScope  = "terminal_scope"
	causeIntegrations   = "integrations"
	triggerSubscription = "subscription"
	triggerTimer        = "timer"
	triggerPending      = "pending"
)

// InvalidateFrom returns an owner invalidator attributed to one allowlisted
// cause. An unknown cause is counted as a mutation instead of becoming a label.
func (m *Manager) InvalidateFrom(cause string) func(string) {
	switch cause {
	case CauseLifecycle, CauseRecap, CauseTerminal:
	default:
		cause = CauseMutation
	}
	return func(ownerID string) { m.invalidateScope(ownerID, "", cause) }
}

// publishTraffic closes one minute window: it snapshots Manager gauges and
// per-client write maxima under the lock, then exports the shared totals.
func (m *Manager) publishTraffic() {
	m.mu.Lock()
	gauges := m.trafficGaugesLocked()
	m.resetClientWindowsLocked()
	m.mu.Unlock()
	diagnostics.FlushTraffic(gauges)
}

func (m *Manager) trafficGaugesLocked() map[string]int64 {
	idle := int64(0)
	for _, owner := range m.owners {
		if len(owner.clients) == 0 {
			idle++
		}
	}
	return map[string]int64{"subscribers": int64(m.connections), "owners_without_subscribers": idle, "slow_clients_total": int64(m.slowClients), "max_client_frames": m.maxClientFrames, "max_client_bytes": m.maxClientBytes}
}

func (m *Manager) resetClientWindowsLocked() {
	for _, owner := range m.owners {
		for client := range owner.clients {
			client.writtenFrames = 0
			client.writtenBytes = 0
		}
	}
	m.maxClientFrames = 0
	m.maxClientBytes = 0
}

// ObserveWrite records completed server writes, independently of publications
// and browser receipt. Window maxima remain available after a client detaches.
func (s *Subscription) ObserveWrite(bytes int) {
	m := s.manager
	m.mu.Lock()
	defer m.mu.Unlock()
	s.writtenFrames++
	s.writtenBytes += int64(bytes)
	m.maxClientFrames = max(m.maxClientFrames, s.writtenFrames)
	m.maxClientBytes = max(m.maxClientBytes, s.writtenBytes)
}

func (m *Manager) observeSourceRead() {
	m.sourceReads.Add(1)
	diagnostics.CountTraffic(trafficEvent, "source_reads", 1)
}

func countInvalidation(cause string, coalesced bool) {
	diagnostics.CountTraffic(trafficEvent, "invalidations_"+cause, 1)
	if coalesced {
		diagnostics.CountTraffic(trafficEvent, "invalidations_coalesced", 1)
	}
}

func countRefresh(trigger string) {
	diagnostics.CountTraffic(trafficEvent, "refreshes", 1)
	diagnostics.CountTraffic(trafficEvent, "refreshes_"+trigger, 1)
}

// countCoalescedRefresh records a refresh request absorbed by a load that is
// already running or pending, so it costs no additional source read.
func countCoalescedRefresh() {
	diagnostics.CountTraffic(trafficEvent, "refreshes_coalesced", 1)
}

// observeRefreshDuration keeps the slowest projection read of the window on
// the Manager clock; field is refresh_max_ms or refresh_terminal_max_ms.
func (m *Manager) observeRefreshDuration(field string, started time.Time) {
	diagnostics.MaximumTraffic(trafficEvent, field, m.cfg.Now().Sub(started).Milliseconds())
}
