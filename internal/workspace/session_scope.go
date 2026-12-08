package workspace

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

// sessionInventoryTimeout bounds one scoped terminal inventory read.
const sessionInventoryTimeout = 3 * time.Second

// sessionInventory is the outcome of one scoped ListTerminals call, carried
// from the unlocked read to its fenced application.
type sessionInventory struct {
	records []terminal.Record
	limit   int
	cursor  string
	err     error
}

// startSessionLocked admits one scoped refresh and dispatches its read. A
// scope already loading, or racing a full load, is requeued for the next flush.
func (m *Manager) startSessionLocked(ownerID string, owner *ownerProjection, sessionID string) {
	if !m.admitSessionLocked(owner, sessionID) {
		return
	}
	diagnostics.CountTraffic(trafficEvent, "refreshes_terminal", 1)
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		result := m.readSessionInventory(ownerID, sessionID)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.applySessionInventoryLocked(ownerID, owner, sessionID, result)
	}()
}

func (m *Manager) admitSessionLocked(owner *ownerProjection, sessionID string) bool {
	if owner.sessionLoads == nil {
		owner.sessionLoads = map[string]bool{}
	}
	if owner.sessionLoads[sessionID] || owner.load != nil {
		if owner.pending == nil {
			owner.pending = map[string]struct{}{}
		}
		owner.pending[sessionID] = struct{}{}
		owner.flushAt = m.cfg.Now().Add(m.cfg.CoalesceEvery)
		return false
	}
	owner.sessionLoads[sessionID] = true
	return true
}

func (m *Manager) readSessionInventory(ownerID, sessionID string) sessionInventory {
	ctx, cancel := context.WithTimeout(m.ctx, sessionInventoryTimeout)
	defer cancel()
	m.observeSourceRead()
	started := m.cfg.Now()
	var result sessionInventory
	result.records, result.limit, result.cursor, result.err = m.source.ListTerminals(ctx, ownerID, sessionID)
	m.observeRefreshDuration("refresh_terminal_max_ms", started)
	return result
}

// applySessionInventoryLocked publishes a result only for the exact owner
// projection that dispatched it, while it has subscribers and the sandbox is
// still active. A detached or replaced owner discards the read.
func (m *Manager) applySessionInventoryLocked(ownerID string, owner *ownerProjection, sessionID string, result sessionInventory) {
	if m.owners[ownerID] != owner {
		return
	}
	delete(owner.sessionLoads, sessionID)
	if len(owner.clients) == 0 {
		return
	}
	next := cloneSnapshot(owner.snapshot)
	if !snapshotHasActiveSession(next, sessionID) {
		return
	}
	result.applyTo(&next, sessionID, m.cfg.Now())
	m.publishLocked(ownerID, owner, next)
}

// applyTo records per-scope runtime health: runtime stays degraded until every
// failed scope has been re-observed successfully.
func (r sessionInventory) applyTo(next *Snapshot, sessionID string, now time.Time) {
	if r.err != nil {
		markRuntimeScopeFailed(next, sessionID)
		return
	}
	delete(next.runtimeFailures, sessionID)
	if len(next.runtimeFailures) == 0 {
		next.SourceHealth["runtime"] = "healthy"
		next.SourceObservedAt["runtime"] = now
	}
	next.Terminals[sessionID] = openTerminals(r.records)
	next.TerminalLimits[sessionID] = r.limit
	next.TerminalCursors[sessionID] = r.cursor
}

func markRuntimeScopeFailed(next *Snapshot, sessionID string) {
	if next.runtimeFailures == nil {
		next.runtimeFailures = map[string]struct{}{}
	}
	next.runtimeFailures[sessionID] = struct{}{}
	next.SourceHealth["runtime"] = "degraded"
}

func openTerminals(records []terminal.Record) []Terminal {
	result := []Terminal{}
	for _, record := range records {
		if record.ClosedAt == nil {
			result = append(result, projectTerminal(record))
		}
	}
	return result
}
