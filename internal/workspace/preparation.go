package workspace

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

var errSourceDisabled = errors.New("workspace source is not configured")

type ProfileSource interface {
	EnvironmentProfiles(context.Context, string) ([]environment.Profile, time.Time, error)
}

type PreparationSource interface {
	PreparationStatus(context.Context) (tools.PreparationStatus, error)
}

type profileLoad struct{}
type preparationLoad struct{}

// Profiles and builder health have independent read deadlines. They neither
// hold up the terminal inventory nor each other, and all subscribers for an
// owner share one in-flight read and the same ordered publication.
func (m *Manager) startProfilesLocked(ownerID string, owner *ownerProjection) {
	source, ok := m.source.(ProfileSource)
	if !ok || !owner.loaded || (len(owner.clients) == 0 && owner.bootstrapping == 0) || m.closed || m.ctx.Err() != nil {
		return
	}
	if owner.profiles != nil {
		owner.profilesDirty = true
		return
	}
	operation := &profileLoad{}
	owner.profiles = operation
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		m.observeSourceRead()
		diagnostics.CountTraffic("workspace_stream_stats", "profile_reads", 1)
		profiles, observedAt, err := source.EnvironmentProfiles(ctx, ownerID)
		cancel()

		m.mu.Lock()
		defer m.mu.Unlock()
		owner := m.owners[ownerID]
		if owner == nil || owner.profiles != operation {
			return
		}
		owner.profilesAttempted = true
		if errors.Is(err, errSourceDisabled) {
			m.publishMobileHealthLocked(owner, owner.snapshot)
		} else {
			next := cloneSnapshot(owner.snapshot)
			if err == nil {
				next.EnvironmentProfiles = profiles
				next.SourceHealth["profiles"] = "healthy"
				next.SourceObservedAt["profiles"] = observedAt
			} else {
				next.SourceHealth["profiles"] = "degraded"
			}
			m.publishLocked(ownerID, owner, next)
		}
		restart := owner.profilesDirty
		owner.profilesDirty = false
		owner.profiles = nil
		if restart {
			m.startProfilesLocked(ownerID, owner)
		}
	}()
}

func (m *Manager) startPreparationLocked(ownerID string, owner *ownerProjection) {
	source, ok := m.source.(PreparationSource)
	if !ok || !owner.loaded || (len(owner.clients) == 0 && owner.bootstrapping == 0) || m.closed || m.ctx.Err() != nil {
		return
	}
	if owner.preparation != nil {
		owner.preparationDirty = true
		return
	}
	operation := &preparationLoad{}
	owner.preparation = operation
	m.loads.Add(1)
	go func() {
		defer m.loads.Done()
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		m.observeSourceRead()
		diagnostics.CountTraffic("workspace_stream_stats", "preparation_reads", 1)
		status, err := source.PreparationStatus(ctx)
		cancel()

		m.mu.Lock()
		defer m.mu.Unlock()
		owner := m.owners[ownerID]
		if owner == nil || owner.preparation != operation {
			return
		}
		if !errors.Is(err, errSourceDisabled) {
			next := cloneSnapshot(owner.snapshot)
			if err == nil {
				m.publishPreparationSettingsLocked(owner, status)
				next.Preparation = &status
				next.SourceHealth["preparation"] = "healthy"
				next.SourceObservedAt["preparation"] = status.ObservedAt
			} else {
				next.SourceHealth["preparation"] = "degraded"
			}
			m.publishLocked(ownerID, owner, next)
		}
		restart := owner.preparationDirty
		owner.preparationDirty = false
		owner.preparation = nil
		if restart {
			m.startPreparationLocked(ownerID, owner)
		}
	}()
}

// Inventory refreshes start before optional reads finish. Preserve the latest
// independently published profile/queue facts instead of rolling them back to
// the inventory refresh's older snapshot.
func mergeCurrentPreparation(current Snapshot, next *Snapshot) {
	next.EnvironmentProfiles = current.EnvironmentProfiles
	next.Preparation = current.Preparation
	for _, source := range []string{"profiles", "preparation"} {
		if status, ok := current.SourceHealth[source]; ok {
			next.SourceHealth[source] = status
		}
		if observed, ok := current.SourceObservedAt[source]; ok {
			next.SourceObservedAt[source] = observed
		}
	}
}
