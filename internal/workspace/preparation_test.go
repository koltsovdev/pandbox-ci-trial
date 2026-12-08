package workspace

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type preparationTestSource struct {
	*inventorySource
	mu             sync.Mutex
	profiles       []environment.Profile
	status         tools.PreparationStatus
	profileErr     error
	queueErr       error
	profileReads   int
	queueReads     int
	profileStarted chan struct{}
	profileRelease chan struct{}
}

func (s *preparationTestSource) EnvironmentProfiles(ctx context.Context, _ string) ([]environment.Profile, time.Time, error) {
	s.mu.Lock()
	s.profileReads++
	profiles, err := append([]environment.Profile(nil), s.profiles...), s.profileErr
	started, release := s.profileStarted, s.profileRelease
	s.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, time.Time{}, ctx.Err()
		}
	}
	return profiles, time.Now().UTC(), err
}

func (s *preparationTestSource) PreparationStatus(context.Context) (tools.PreparationStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queueReads++
	return s.status, s.queueErr
}

func newPreparationManager(t *testing.T, source *preparationTestSource) *Manager {
	t.Helper()
	manager, err := NewManager(t.Context(), source, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	return manager
}

func waitPreparationSnapshot(t *testing.T, manager *Manager, condition func(Snapshot) bool) Snapshot {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		manager.mu.Lock()
		owner := manager.owners["owner"]
		var snapshot Snapshot
		if owner != nil {
			snapshot = cloneSnapshot(owner.snapshot)
		}
		manager.mu.Unlock()
		if condition(snapshot) {
			return snapshot
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("preparation publication did not arrive")
	return Snapshot{}
}

func TestSlowProfilesDoNotBlockInventoryOrQueueAndReadsAreShared(t *testing.T) {
	source := &preparationTestSource{inventorySource: &inventorySource{source: &memorySource{}}, profiles: []environment.Profile{{ID: "default", Revision: 1}}, status: tools.PreparationStatus{ObservedAt: time.Now().UTC()}, profileStarted: make(chan struct{}, 8), profileRelease: make(chan struct{})}
	manager := newPreparationManager(t, source)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(source.profileRelease) }) })
	first, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	for nextMessage(t, first).Type != "snapshot.end" {
	}
	select {
	case <-source.profileStarted:
	case <-time.After(time.Second):
		t.Fatal("profile read did not start")
	}
	waitPreparationSnapshot(t, manager, func(s Snapshot) bool { return s.Preparation != nil })
	second, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for nextMessage(t, second).Type != "snapshot.end" {
	}
	manager.mu.Lock()
	for range 3 {
		manager.startProfilesLocked("owner", manager.owners["owner"])
	}
	manager.mu.Unlock()
	source.mu.Lock()
	reads := source.profileReads
	source.mu.Unlock()
	if reads != 1 {
		t.Fatalf("concurrent subscriber reads=%d; want one shared read", reads)
	}
	release.Do(func() { close(source.profileRelease) })
	waitPreparationSnapshot(t, manager, func(s Snapshot) bool { return len(s.EnvironmentProfiles) == 1 })
	select {
	case <-source.profileStarted:
	case <-time.After(time.Second):
		t.Fatal("coalesced refresh did not run")
	}
	source.mu.Lock()
	reads = source.profileReads
	source.mu.Unlock()
	if reads != 2 {
		t.Fatalf("coalesced reads=%d; want exactly two", reads)
	}
}

func TestPreparationReadFailureRetainsFactsAndArchivePublishesRemoval(t *testing.T) {
	source := &preparationTestSource{inventorySource: &inventorySource{source: &memorySource{}}, profiles: []environment.Profile{{ID: "profile-a", Revision: 3}}, status: tools.PreparationStatus{ObservedAt: time.Now().UTC()}}
	manager := newPreparationManager(t, source)
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	before := waitPreparationSnapshot(t, manager, func(s Snapshot) bool { return len(s.EnvironmentProfiles) == 1 && s.Preparation != nil })
	source.mu.Lock()
	source.profileErr, source.queueErr = errors.New("profiles offline"), errors.New("queue offline")
	source.mu.Unlock()
	manager.startRefresh("owner")
	after := waitPreparationSnapshot(t, manager, func(s Snapshot) bool {
		return s.SourceHealth["profiles"] == "degraded" && s.SourceHealth["preparation"] == "degraded"
	})
	if len(after.EnvironmentProfiles) != 1 || after.EnvironmentProfiles[0].Revision != 3 || after.Preparation == nil || !after.SourceObservedAt["profiles"].Equal(before.SourceObservedAt["profiles"]) || !after.SourceObservedAt["preparation"].Equal(before.SourceObservedAt["preparation"]) {
		t.Fatalf("failed read lost existing facts or refreshed their freshness: %+v", after)
	}
	source.mu.Lock()
	source.profiles = nil
	source.profileErr, source.queueErr = nil, nil
	source.mu.Unlock()
	manager.startRefresh("owner")
	waitPreparationSnapshot(t, manager, func(s Snapshot) bool {
		return s.SourceHealth["profiles"] == "healthy" && len(s.EnvironmentProfiles) == 0
	})
	for {
		message := nextMessage(t, subscription)
		if message.Type == "resource.remove" && message.Kind == "environment_profile" {
			if message.ID != "profile-a" {
				t.Fatalf("removed wrong profile: %+v", message)
			}
			break
		}
	}
}

func TestInventoryCannotRollBackIndependentlyPublishedPreparation(t *testing.T) {
	observed := time.Now().UTC()
	current := Snapshot{EnvironmentProfiles: []environment.Profile{{ID: "profile-a", Revision: 7}}, Preparation: &tools.PreparationStatus{ObservedAt: observed}, SourceHealth: map[string]string{"profiles": "healthy", "preparation": "degraded"}, SourceObservedAt: map[string]time.Time{"profiles": observed, "preparation": observed}}
	next := Snapshot{EnvironmentProfiles: []environment.Profile{{ID: "profile-a", Revision: 1}}, SourceHealth: map[string]string{}, SourceObservedAt: map[string]time.Time{}}
	mergeCurrentMetrics(current, &next)
	if next.EnvironmentProfiles[0].Revision != 7 || next.Preparation == nil || next.SourceHealth["preparation"] != "degraded" || !next.SourceObservedAt["profiles"].Equal(observed) {
		t.Fatalf("inventory rolled back newer optional source publication: %+v", next)
	}
}

func TestPreparationWorkspaceProjectionCarriesTheDesiredBuildKey(t *testing.T) {
	profile := environment.Profile{Desired: &environment.Resolution{WorkspaceBuildKey: "desired", BuildInputDigest: "private"}}
	projection := wireProjection(profile).(map[string]any)
	if desired := projection["desired"].(map[string]any); desired["workspace_build_key"] != "desired" || desired["build_input_digest"] != nil {
		t.Fatalf("compact profile cannot join the exact queue row: %+v", desired)
	}
}
