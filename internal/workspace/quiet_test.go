package workspace

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestQuietBudgetUsesProductionSerialization(t *testing.T) {
	var clock atomic.Pointer[time.Time]
	now := time.Now()
	clock.Store(&now)
	cfg := DefaultConfig()
	cfg.RefreshEvery = time.Hour
	cfg.HeartbeatEvery = time.Hour
	cfg.ActivityEvery = time.Hour
	cfg.Now = func() time.Time { return *clock.Load() }
	m, err := NewManager(t.Context(), &inventorySource{source: &memorySource{}}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	sub, err := m.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	for nextMessage(t, sub).Type != "snapshot.end" {
	}
	m.mu.Lock()
	owner := m.owners["owner"]
	snapshot := cloneSnapshot(owner.snapshot)
	snapshot.Sessions = []Session{{ID: "s", Status: session.StateReady}}
	snapshot.Terminals["s"] = []Terminal{{ID: "t", SessionID: "s", Agent: &terminal.AgentMetadata{Activity: "idle", Revision: 1, ObservedAt: &now}}}
	snapshot.EnvironmentProfiles = []environment.Profile{{ID: "p", Revision: 1, Preparation: &environment.Preparation{State: "ready", ObservedAt: now}}}
	snapshot.Preparation = &tools.PreparationStatus{ObservedAt: now}
	snapshot.PIDSamples["s"] = observability.PIDSample{SandboxID: "s", PIDsCurrent: 12, ObservedAt: now}
	m.publishLocked("owner", owner, snapshot)
	m.mu.Unlock()
	for len(sub.queue) > 0 {
		nextMessage(t, sub)
	}
	bytes := 0
	for tick := 1; tick <= 12; tick++ {
		now := now.Add(time.Duration(tick) * 5 * time.Second)
		clock.Store(&now)
		m.mu.Lock()
		next := cloneSnapshot(owner.snapshot)
		next.EnvironmentProfiles[0].Preparation = &environment.Preparation{State: "ready", ObservedAt: now}
		next.Preparation = &tools.PreparationStatus{ObservedAt: now}
		agent := *next.Terminals["s"][0].Agent
		agent.Revision++
		agent.ObservedAt = &now
		next.Terminals["s"][0].Agent = &agent
		sample := next.PIDSamples["s"]
		sample.ObservedAt = now
		next.PIDSamples["s"] = sample
		for _, source := range []string{"runtime", "metrics", "preparation"} {
			next.SourceHealth[source] = "healthy"
			next.SourceObservedAt[source] = now
		}
		// Bootstrap source health transitions are outside the quiet budget.
		if tick == 1 {
			owner.snapshot.SourceHealth = next.SourceHealth
		}
		m.publishLocked("owner", owner, next)
		m.heartbeatLocked(owner)
		m.mu.Unlock()
		for len(sub.queue) > 0 {
			payload, err := sub.Next(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var frame Message
			if json.Unmarshal(payload, &frame) != nil || frame.Type != "heartbeat" {
				t.Fatalf("quiet frame: %s", payload)
			}
			if frame.Sequence != 0 || frame.Epoch != "" {
				t.Fatalf("heartbeat changed cursor: %s", payload)
			}
			bytes += len(payload)
		}
	}
	if bytes > 2048 {
		t.Fatalf("quiet traffic=%d bytes/min, want <=2048", bytes)
	}
}

func TestWorkspaceStreamPIDFreshnessAtDiagnosticCadence(t *testing.T) {
	observed := time.Now().UTC()
	var clock atomic.Pointer[time.Time]
	now := observed.Add(2 * time.Second)
	clock.Store(&now)
	source := &memorySource{
		sessions: []session.Record{{ID: "s", OwnerID: "owner", Status: session.StateReady}},
		pidSamples: map[string]observability.PIDSample{
			"s": {SandboxID: "s", PIDsCurrent: 12, ObservedAt: observed},
		},
	}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.HeartbeatEvery = time.Hour, time.Hour
	cfg.Now = func() time.Time { return *clock.Load() }
	manager, err := NewManager(t.Context(), source, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	sub, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	awaitSample := func() {
		t.Helper()
		for nextMessage(t, sub).Kind != "pid_sample" {
		}
	}
	checkHeartbeat := func(elapsed time.Duration, wantMS int64) {
		t.Helper()
		at := observed.Add(elapsed)
		clock.Store(&at)
		manager.mu.Lock()
		manager.heartbeatLocked(manager.owners["owner"])
		manager.mu.Unlock()
		for {
			frame := nextMessage(t, sub)
			if frame.Type != "heartbeat" {
				continue
			}
			if got, ok := frame.FreshForMS["metrics"]; !ok || got != wantMS {
				t.Fatalf("stream metrics freshness at %s: got %v, want %d ms", elapsed, frame.FreshForMS, wantMS)
			}
			return
		}
	}

	awaitSample()
	checkHeartbeat(2*time.Second, 43_000)
	checkHeartbeat(29*time.Second, 16_000)
	nextAt := observed.Add(30 * time.Second)
	clock.Store(&nextAt)
	source.mu.Lock()
	source.pidSamples["s"] = observability.PIDSample{SandboxID: "s", PIDsCurrent: 13, ObservedAt: nextAt}
	source.mu.Unlock()
	manager.refreshActivity()
	awaitSample()
	checkHeartbeat(30*time.Second, 45_000)
	checkHeartbeat(74*time.Second, 1_000)
	checkHeartbeat(75*time.Second, 0)
}

func TestReturnDuringRetentionRequiresFreshSnapshot(t *testing.T) {
	source := &memorySource{sessions: []session.Record{{ID: "s", Status: session.StateReady}}, terminals: map[string][]terminal.Record{"s": {{ID: "before", SessionID: "s"}}}}
	cfg := DefaultConfig()
	cfg.RefreshEvery = time.Hour
	cfg.ActivityEvery = time.Hour
	m, err := NewManager(t.Context(), &inventorySource{source: source}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	sub, err := m.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	for nextMessage(t, sub).Type != "snapshot.end" {
	}
	sub.Close()
	source.mu.Lock()
	source.terminals["s"] = []terminal.Record{{ID: "after", SessionID: "s"}}
	source.mu.Unlock()
	m.Invalidate("owner")
	fresh, err := m.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	found := false
	for {
		frame := nextMessage(t, fresh)
		if frame.Kind == "terminal" {
			data, _ := json.Marshal(frame.Data)
			var item Terminal
			_ = json.Unmarshal(data, &item)
			found = item.ID == "after"
		}
		if frame.Type == "snapshot.end" {
			break
		}
	}
	if !found {
		t.Fatal("snapshot did not read changes made without subscribers")
	}
}

func TestCleanupResultReachesWorkspaceWithoutInsuranceRefresh(t *testing.T) {
	stopped := time.Now().UTC().Add(-10 * time.Second)
	record := terminal.Record{ID: "stopping", SessionID: "session", Generation: 1, RuntimeIncarnation: "incarnation", State: terminal.StateStopping, EndReason: terminal.EndTerminationUnconfirmed, StopRequestedAt: &stopped, CloseOperationID: "close"}
	source := &memorySource{sessions: []session.Record{{ID: "session", Status: session.StateReady}}, terminals: map[string][]terminal.Record{"session": {record}}}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.HeartbeatEvery, cfg.ActivityEvery = time.Hour, time.Hour, time.Hour
	manager, err := NewManager(t.Context(), &inventorySource{source: source}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	sub, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	for nextMessage(t, sub).Type != "snapshot.end" {
	}
	source.mu.Lock()
	source.terminals["session"][0].CleanupStatus = "unconfirmed"
	source.terminals["session"][0].CleanupReason = "cgroup_populated"
	source.mu.Unlock()
	manager.InvalidateSession("owner", "session")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		data, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("cleanup result did not reach Workspace before insurance refresh: %v", err)
		}
		var frame Message
		if err := json.Unmarshal(data, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Kind != "terminal" || frame.Type != "resource.upsert" {
			continue
		}
		value := frame.Data.(map[string]any)
		if value["cleanup_status"] != "unconfirmed" || value["cleanup_reason"] != "cgroup_populated" || value["stop_requested_at"] == nil || value["close_operation_id"] != "close" {
			t.Fatalf("cleanup result lost on the UI wire: %s", data)
		}
		break
	}
}

// A Ready profile whose service image is still downloading keeps refreshing;
// available and blocked images do not change on their own, and an unknown
// image changes only once a live Worker observes it.
func TestServiceImagesKeepPreparationRefreshing(t *testing.T) {
	ready := environment.Profile{ID: "p", Status: "ready"}
	for _, worker := range []string{"ready", "unavailable", ""} {
		for state, want := range map[string]bool{
			tools.ServiceImagePulling: true, tools.ServiceImageWaitingForDownload: true, tools.ServiceImageWaiting: true,
			tools.ServiceImageUnknown: worker == "ready", tools.ServiceImageAvailable: false, tools.ServiceImageBlocked: false,
		} {
			profile := ready
			profile.ServiceImages = []environment.ServiceImageStatus{{ID: "mongo", State: state}}
			var queue *tools.PreparationStatus
			if worker != "" {
				queue = &tools.PreparationStatus{WorkerState: worker}
			}
			if got := preparationActive(Snapshot{EnvironmentProfiles: []environment.Profile{profile}, Preparation: queue}); got != want {
				t.Errorf("Worker %q, profile with a %s image: active=%t, want %t", worker, state, got, want)
			}
			if queue == nil {
				continue
			}
			withImages := *queue
			withImages.ServiceImages = profile.ServiceImages
			if got := preparationActive(Snapshot{EnvironmentProfiles: []environment.Profile{ready}, Preparation: &withImages}); got != want {
				t.Errorf("Worker %q, queue with a %s image: active=%t, want %t", worker, state, got, want)
			}
		}
	}
}
