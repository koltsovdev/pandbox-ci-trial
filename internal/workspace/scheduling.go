package workspace

import (
	"maps"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// NotifyOwnerView signals a saved revision to current subscribers. Clients
// also read the settings after each snapshot to cover gaps in delivery.
func (m *Manager) NotifyOwnerView(ownerID string, revision int64) {
	m.notifyOwnerSetting(ownerID, ownerViewSignal(revision))
}

// NotifySessionGroups signals a saved group list to browsers and devices.
func (m *Manager) NotifySessionGroups(ownerID string, revision int64) {
	m.notifyOwnerSetting(ownerID, sessionGroupsSignal(revision))
}

func (m *Manager) notifyOwnerSetting(ownerID string, signal mobileResource) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.owners[ownerID]
	if owner == nil || len(owner.clients) == 0 {
		return
	}
	m.broadcastLocked(owner, Message{Type: "resource.upsert", Kind: signal.kind, ID: signal.id, Data: signal.data})
	m.broadcastMobileLocked(owner, func(sequence uint64) (Frame, error) {
		return encodeMobileUpsert(sequence, signal)
	})
}

// InvalidateConversations wakes browsers watching this sandbox after a
// durable conversation or link change. Reconnecting browsers reread the
// selected list after the replacement snapshot, including missed changes.
// The same flush rereads only this sandbox's sidebar mode and activity.
func (m *Manager) InvalidateConversations(ownerID, sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	owner := m.owners[ownerID]
	if owner == nil || !owner.detached.IsZero() {
		return
	}
	if owner.conversationChanges == nil {
		owner.conversationChanges = make(map[string]struct{})
	}
	owner.conversationChanges[sessionID] = struct{}{}
	if owner.flushAt.IsZero() {
		owner.flushAt = m.cfg.Now().Add(m.cfg.CoalesceEvery)
	}
}

// InvalidateConversationActivity marks one sandbox after a confirmed
// conversation save that changed only its activity, such as a turn's output.
// It takes no Manager lock: the activity tick reads every marked sandbox of
// an owner in one batch, and a mark made during that read waits for the
// next tick. The conversation list is not invalidated.
func (m *Manager) InvalidateConversationActivity(ownerID, sessionID string) {
	if sessionID != "" {
		m.activity.mark(ownerID, sessionID)
	}
}

// RefreshSession rereads one sandbox's sidebar metadata with the next flush,
// for a change the owner made and looks at: how far a conversation is read.
// Neither the conversation list nor the inventory is read for it.
func (m *Manager) RefreshSession(ownerID, sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner := m.owners[ownerID]; owner != nil && owner.detached.IsZero() && sessionID != "" {
		m.requeueSessionSummaryLocked(owner, sessionID)
	}
}

type activityMarks struct {
	mu     sync.Mutex
	owners map[string]map[string]struct{}
}

func (a *activityMarks) mark(ownerID, sessionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.owners == nil {
		a.owners = make(map[string]map[string]struct{})
	}
	if a.owners[ownerID] == nil {
		a.owners[ownerID] = make(map[string]struct{})
	}
	a.owners[ownerID][sessionID] = struct{}{}
}

func (a *activityMarks) take() map[string]map[string]struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	marks := a.owners
	a.owners = nil
	return marks
}

const scopeIntegrations = "@integrations"

func (m *Manager) InvalidateIntegrations(ownerID string) {
	m.invalidateScope(ownerID, scopeIntegrations, causeIntegrations)
}

// flushInvalidations retires owners past idle retention and dispatches every
// due pending scope. Both run under one Manager lock acquisition.
func (m *Manager) flushInvalidations() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, owner := range m.owners {
		if m.retireIdleOwnerLocked(id, owner) {
			continue
		}
		if m.pendingDueLocked(owner) {
			m.dispatchPendingLocked(id, owner)
		}
	}
}

func (m *Manager) retireIdleOwnerLocked(id string, owner *ownerProjection) bool {
	if owner.detached.IsZero() || m.cfg.Now().Sub(owner.detached) < m.cfg.IdleRetention {
		return false
	}
	delete(m.owners, id)
	return true
}

func (m *Manager) pendingDueLocked(owner *ownerProjection) bool {
	if owner.flushAt.IsZero() || m.cfg.Now().Before(owner.flushAt) {
		return false
	}
	return len(owner.clients) > 0 || owner.bootstrapping > 0
}

func (m *Manager) dispatchPendingLocked(id string, owner *ownerProjection) {
	scopes := owner.pending
	owner.pending = nil
	owner.flushAt = time.Time{}
	summaries := owner.summaryChanges
	owner.summaryChanges = nil
	for sessionID := range owner.conversationChanges {
		m.broadcastLocked(owner, Message{Type: "resource.upsert", Kind: "conversation_list", ID: sessionID})
		m.broadcastMobileSignalLocked(owner, sessionID)
		if summaries == nil {
			summaries = make(map[string]struct{})
		}
		summaries[sessionID] = struct{}{}
	}
	owner.conversationChanges = nil
	if _, full := scopes[""]; full {
		// The full load rereads every sandbox's conversation metadata.
		m.dispatchFullLocked(id, owner, scopes)
		if owner.load == nil {
			owner.summaryChanges = summaries // full load itself was requeued
		} else if owner.load.summaryFallback == nil {
			owner.load.summaryFallback = summaries
		} else {
			maps.Copy(owner.load.summaryFallback, summaries)
		}
		return
	}
	m.refreshSessionSummariesLocked(id, owner, summaries)
	for sessionID := range scopes {
		if sessionID == scopeIntegrations {
			m.startIntegrationsLocked(id, owner)
		} else {
			m.startSessionLocked(id, owner, sessionID)
		}
	}
}

// dispatchFullLocked waits for in-flight scoped reads: a full refresh would
// otherwise race their fenced results. The full scope subsumes every other one.
func (m *Manager) dispatchFullLocked(id string, owner *ownerProjection, scopes map[string]struct{}) {
	if len(owner.sessionLoads) > 0 {
		owner.pending = scopes
		owner.flushAt = m.cfg.Now().Add(m.cfg.CoalesceEvery)
		return
	}
	m.startProfilesLocked(id, owner)
	m.startPreparationLocked(id, owner)
	if owner.load == nil {
		m.startLoadLocked(id, owner, triggerPending)
	} else {
		owner.dirty = true
		countCoalescedRefresh()
	}
}

func (m *Manager) refreshActivity() {
	marks := m.activity.take()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readActivityMarksLocked(m.addDueUnreadLocked(marks))
	m.startCatalogsLocked()
	for id, owner := range m.owners {
		if len(owner.clients) == 0 {
			continue
		}
		m.startMetricsLocked(id, owner)
		m.retrySessionModesLocked(id, owner)
		if preparationActive(owner.snapshot) {
			m.startProfilesLocked(id, owner)
			m.startPreparationLocked(id, owner)
		}
	}
}

// readActivityMarksLocked reads the sidebar metadata of every marked sandbox
// of a watched owner in one batch per owner. Marks of unwatched owners are
// dropped: their next subscription loads the full inventory. An owner whose
// first subscription is still loading is watched already.
func (m *Manager) readActivityMarksLocked(marks map[string]map[string]struct{}) {
	for id, changed := range marks {
		if owner := m.owners[id]; owner != nil && (len(owner.clients) > 0 || owner.bootstrapping > 0) && owner.detached.IsZero() {
			m.refreshSessionSummariesLocked(id, owner, changed)
		}
	}
}

func preparationActive(snapshot Snapshot) bool {
	q := snapshot.Preparation
	if q != nil && (q.ActiveCount+q.QueuedCount+q.RetryCount > 0) {
		return true
	}
	// Unknown changes only once the live Worker observes the image; while it
	// is unavailable, nothing can change and the profiles stay quiet.
	live := q != nil && q.WorkerState == "ready"
	if q != nil && serviceImagesChanging(q.ServiceImages, live) {
		return true
	}
	for _, p := range snapshot.EnvironmentProfiles {
		if p.Status != "ready" && p.Status != "failed" || serviceImagesChanging(p.ServiceImages, live) {
			return true
		}
	}
	return false
}

// A Ready profile can still show a service image downloading or waiting to
// retry. Keep its display fresh until each image is available or blocked.
func serviceImagesChanging(images []environment.ServiceImageStatus, workerLive bool) bool {
	for _, image := range images {
		switch image.State {
		case tools.ServiceImageAvailable, tools.ServiceImageBlocked:
		case tools.ServiceImageUnknown:
			if workerLive {
				return true
			}
		default:
			return true
		}
	}
	return false
}

func (m *Manager) markDetachedLocked(owner *ownerProjection) {
	if len(owner.clients) == 0 && owner.bootstrapping == 0 {
		owner.detached = m.cfg.Now()
		owner.pending = nil
		owner.summaryChanges = nil
		owner.flushAt = time.Time{}
		owner.dirty = false
	}
}
