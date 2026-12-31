package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type memorySource struct {
	mu             sync.Mutex
	sessions       []session.Record
	terminals      map[string][]terminal.Record
	delay          map[string]time.Duration
	loads          int
	sessionErr     error
	sessionStarted chan struct{}
	sessionRelease chan struct{}
	pidSamples     map[string]observability.PIDSample
	pidErr         error
	pidDelay       time.Duration
	pidLoads       int
	pidStarted     chan struct{}
	pidRelease     chan struct{}
}

type queuedPIDSource struct {
	*memorySource
	blockedPrefix int
	latency       time.Duration
	callMu        sync.Mutex
	calls         map[string]int
}

// inventorySource deliberately exposes only the required inventory contract.
// Tests using it cannot accidentally start optional PID or integration work.
type inventorySource struct {
	source *memorySource
}

type headlessInventorySource struct{ Source }

func (s headlessInventorySource) ListTerminals(ctx context.Context, owner, id string) ([]terminal.Record, int, string, error) {
	if id == "headless" {
		return nil, 0, "", errors.New("headless terminal inventory must not be queried")
	}
	return s.Source.ListTerminals(ctx, owner, id)
}

func TestHeadlessWorkspaceProjectsMetadataWithoutTerminalInventory(t *testing.T) {
	selection := session.AgentSelection{Kind: "codex", Model: "model", Effort: "high"}
	source := &memorySource{sessions: []session.Record{
		{ID: "headless", LaunchMode: session.LaunchHeadless, Title: "Release checks", RepositoryPath: "group/project", AgentSelection: &selection, AgentSelectionRevision: 3, ViewRevision: 9, Status: session.StateReady},
		{ID: "interactive", Status: session.StateReady},
	}, terminals: map[string][]terminal.Record{"interactive": {{ID: "tab", SessionID: "interactive"}}}}
	manager := &Manager{source: headlessInventorySource{Source: &inventorySource{source: source}}}
	snapshot, err := manager.load(t.Context(), "owner", Snapshot{})
	if err != nil || snapshot.SourceHealth["runtime"] != "healthy" || len(snapshot.Terminals["headless"]) != 0 || snapshot.Terminals["headless"] == nil || len(snapshot.Terminals["interactive"]) != 1 {
		t.Fatalf("inventory=%+v err=%v", snapshot, err)
	}
	for _, r := range snapshot.Sessions {
		if r.ID == "headless" && (r.LaunchMode != session.LaunchHeadless || r.Title != "Release checks" || r.DisplayTitle != "Release checks" || r.RepositoryPath != "group/project" || r.AgentSelectionRevision != 3 || r.ViewRevision != 9 || *r.AgentSelection != selection) {
			t.Fatalf("headless projection=%+v", r)
		}
		if r.ID == "interactive" && r.LaunchMode != session.LaunchInteractive {
			t.Fatalf("historical default=%+v", r)
		}
	}
}

func (s *inventorySource) ListSessions(ctx context.Context, ownerID string) ([]session.Record, error) {
	return s.source.ListSessions(ctx, ownerID)
}

func (s *inventorySource) ListTerminals(ctx context.Context, ownerID, sessionID string) ([]terminal.Record, int, string, error) {
	return s.source.ListTerminals(ctx, ownerID, sessionID)
}

type integrationSource struct {
	*memorySource
	status  IntegrationStatus
	started chan struct{}
	release chan struct{}
}

func (s *integrationSource) IntegrationStatus(ctx context.Context, _ string) (IntegrationStatus, error) {
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
		return s.status, nil
	case <-ctx.Done():
		return IntegrationStatus{}, ctx.Err()
	}
}

func (s *queuedPIDSource) LatestPIDSample(ctx context.Context, id string) (*observability.PIDSample, error) {
	s.callMu.Lock()
	s.calls[id]++
	s.callMu.Unlock()
	index, _ := strconv.Atoi(id)
	if index < s.blockedPrefix {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.latency > 0 {
		timer := time.NewTimer(s.latency)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.memorySource.LatestPIDSample(ctx, id)
}

func (s *memorySource) LatestPIDSample(ctx context.Context, id string) (*observability.PIDSample, error) {
	s.mu.Lock()
	delay := s.pidDelay
	s.pidLoads++
	started, release := s.pidStarted, s.pidRelease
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
			return nil, ctx.Err()
		}
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pidErr != nil {
		return nil, s.pidErr
	}
	sample, found := s.pidSamples[id]
	if !found {
		return nil, nil
	}
	return &sample, nil
}

func (s *memorySource) ListSessions(ctx context.Context, _ string) ([]session.Record, error) {
	s.mu.Lock()
	s.loads++
	started, release, err := s.sessionStarted, s.sessionRelease, s.sessionErr
	records := append([]session.Record(nil), s.sessions...)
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
			return nil, ctx.Err()
		}
	}
	return records, err
}
func (s *memorySource) ListTerminals(ctx context.Context, _ string, id string) ([]terminal.Record, int, string, error) {
	s.mu.Lock()
	delay := s.delay[id]
	s.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, 0, "", ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]terminal.Record(nil), s.terminals[id]...), 8, "", nil
}

func nextMessage(t *testing.T, subscription *Subscription) Message {
	t.Helper()
	// A degraded sandbox is deliberately isolated behind a three-second
	// per-source deadline. Give that bounded failure enough time to become a
	// health transition without making successful tests sleep.
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	payload, err := subscription.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var message Message
	if err = json.Unmarshal(payload, &message); err != nil {
		t.Fatal(err)
	}
	return message
}

func TestSnapshotIsAtomicAndExcludesProcessSecrets(t *testing.T) {
	now := time.Now().UTC()
	source := &memorySource{
		sessions: []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, InitialTerminal: &session.InitialTerminalIntent{OperationID: "initial", Title: "Codex", Argv: []string{"codex", "initial-secret"}, Environment: []string{"INITIAL_TOKEN=secret"}, WorkingDir: "/workspace/private"}, CreatedAt: now, UpdatedAt: now}},
		terminals: map[string][]terminal.Record{"sandbox": {
			{ID: "tab", OwnerID: "owner", SessionID: "sandbox", Title: "Codex", Argv: []string{"codex", "secret"}, Environment: []string{"TOKEN=secret"}, WorkingDir: "/workspace/repo", State: terminal.StateRunning, DisplayState: terminal.DisplayLive, RuntimeIncarnation: "runtime", CreatedAt: now},
		}},
		pidSamples: map[string]observability.PIDSample{"sandbox": {SandboxID: "sandbox", RuntimeIncarnation: "runtime", ObservedAt: now, PIDsCurrent: 146, PIDsMax: int64Pointer(512)}},
	}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	subscription, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	var frames []string
	var snapshotID string
	var snapshotBoundary uint64
	var observedAt map[string]any
	for {
		payload, err := subscription.Next(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, string(payload))
		var message Message
		if json.Unmarshal(payload, &message) != nil {
			t.Fatal("invalid message")
		}
		if message.Type == "snapshot.begin" {
			snapshotID, snapshotBoundary = message.SnapshotID, message.SnapshotBoundary
			data, _ := message.Data.(map[string]any)
			observedAt, _ = data["source_observed_at"].(map[string]any)
		}
		if message.SnapshotID == "" || message.SnapshotID != snapshotID || message.SnapshotBoundary != snapshotBoundary {
			t.Fatalf("snapshot frame was not bound to one boundary: %+v", message)
		}
		if message.Type == "snapshot.end" {
			break
		}
	}
	if observedAt["mongodb"] == nil || observedAt["runtime"] == nil {
		t.Fatalf("snapshot lacks independent source observation timestamps: %+v", observedAt)
	}
	joined := strings.Join(frames, "")
	for _, secret := range []string{"TOKEN=secret", "INITIAL_TOKEN=secret", "initial-secret", "/workspace/private", "\"secret\"", "working_dir", "argv", "environment"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("workspace projection leaked %q: %s", secret, joined)
		}
	}
	if !strings.Contains(joined, "snapshot.begin") || !strings.Contains(joined, "snapshot.end") || !strings.Contains(joined, "\"tab\"") {
		t.Fatalf("incomplete snapshot: %s", joined)
	}
	if !strings.Contains(joined, "\"pids_current\":146") {
		message := nextMessage(t, subscription)
		payload, _ := json.Marshal(message)
		if message.Kind != "pid_sample" || !strings.Contains(string(payload), "\"pids_current\":146") {
			t.Fatalf("PID delta was not published independently: %s", payload)
		}
	}
}

func TestDeletionBlockerAndCorrelationSurviveSerializedWorkspaceStream(t *testing.T) {
	source := &memorySource{sessions: []session.Record{{
		ID: "deleting-sandbox", Status: session.StateDeleting,
		DeletionPhase: "delete_resources", DeletionError: "service_volume_remove_failed", OperationID: "delete-operation",
	}}, terminals: map[string][]terminal.Record{}}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	subscription, err := manager.Subscribe(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	var frames strings.Builder
	for {
		payload, err := subscription.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		frames.Write(payload)
		var message Message
		if json.Unmarshal(payload, &message) != nil {
			t.Fatal("invalid stream message")
		}
		if message.Type == "snapshot.end" {
			break
		}
	}
	for _, field := range []string{`"deletion_phase":"delete_resources"`, `"deletion_error":"service_volume_remove_failed"`, `"operation_id":"delete-operation"`} {
		if !strings.Contains(frames.String(), field) {
			t.Fatalf("workspace dropped deletion diagnostic %s: %s", field, frames.String())
		}
	}
	// A changed blocker must produce a live delta, not just appear after reload.
	source.mu.Lock()
	source.sessions[0].DeletionError = "service_network_remove_failed"
	source.mu.Unlock()
	manager.Invalidate("owner")
	for {
		payload, err := subscription.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var message Message
		if json.Unmarshal(payload, &message) != nil {
			t.Fatal("invalid delta")
		}
		if message.Type == "resource.upsert" && message.Kind == "session" {
			if !strings.Contains(string(payload), `"deletion_error":"service_network_remove_failed"`) || !strings.Contains(string(payload), `"operation_id":"delete-operation"`) {
				t.Fatalf("blocker delta lost: %s", payload)
			}
			break
		}
	}
}

func TestSlowPIDMetricsDoNotSuppressHealthyTerminalInventory(t *testing.T) {
	now := time.Now().UTC()
	source := &memorySource{
		terminals: map[string][]terminal.Record{},
		pidDelay:  time.Hour,
	}
	const sandboxCount = 24
	for index := range sandboxCount {
		sandboxID := fmt.Sprintf("sandbox-%d", index)
		source.sessions = append(source.sessions, session.Record{ID: sandboxID, OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now})
		source.terminals[sandboxID] = []terminal.Record{{ID: fmt.Sprintf("tab-%d", index), OwnerID: "owner", SessionID: sandboxID, State: terminal.StateRunning}}
	}
	manager, err := NewManager(t.Context(), source, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	snapshot, err := manager.load(t.Context(), "owner", Snapshot{})
	if err != nil {
		t.Fatal(err)
	}
	visible := 0
	for _, tabs := range snapshot.Terminals {
		visible += len(tabs)
	}
	if visible != sandboxCount {
		t.Fatalf("optional PID reads suppressed terminal inventory: got %d tabs, want %d", visible, sandboxCount)
	}
	if snapshot.SourceHealth["runtime"] != "healthy" {
		t.Fatalf("slow metrics degraded runtime inventory: %q", snapshot.SourceHealth["runtime"])
	}
	if snapshot.SourceHealth["metrics"] != "degraded" {
		t.Fatalf("metrics health=%q, want pending/degraded", snapshot.SourceHealth["metrics"])
	}
}

func TestFinitePIDLatencyEventuallyPublishes(t *testing.T) {
	for _, delay := range []time.Duration{0, 200 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			now := time.Now().UTC()
			source := &memorySource{
				sessions:   []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now}},
				terminals:  map[string][]terminal.Record{"sandbox": {{ID: "tab", OwnerID: "owner", SessionID: "sandbox", State: terminal.StateRunning}}},
				pidSamples: map[string]observability.PIDSample{"sandbox": {SandboxID: "sandbox", ObservedAt: now, PIDsCurrent: 146, PIDsMax: int64Pointer(512)}},
				pidDelay:   delay,
			}
			cfg := DefaultConfig()
			cfg.RefreshEvery = 150 * time.Millisecond
			manager, err := NewManager(t.Context(), source, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			subscription, err := manager.Subscribe(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			defer subscription.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			for {
				payload, err := subscription.Next(ctx)
				if err != nil {
					t.Fatalf("healthy PID source (%s latency) never published: %v", delay, err)
				}
				var message Message
				if err := json.Unmarshal(payload, &message); err != nil {
					t.Fatal(err)
				}
				if message.Kind == "pid_sample" {
					return
				}
			}
		})
	}
}

func TestPIDQueueEventuallyPublishesEveryHealthySandbox(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		count, blocked int
		latency        time.Duration
	}{
		{name: "eight stalled before healthy", count: 9, blocked: 8},
		{name: "multiple finite worker groups", count: 32, latency: 800 * time.Millisecond},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now().UTC()
				source := &queuedPIDSource{
					memorySource:  &memorySource{terminals: map[string][]terminal.Record{}, pidSamples: map[string]observability.PIDSample{}},
					blockedPrefix: scenario.blocked,
					latency:       scenario.latency,
					calls:         map[string]int{},
				}
				for index := range scenario.count {
					id := strconv.Itoa(index)
					source.sessions = append(source.sessions, session.Record{ID: id, OwnerID: "owner", Status: session.StateReady, CreatedAt: now})
					source.terminals[id] = []terminal.Record{{ID: "tab-" + id, SessionID: id, OwnerID: "owner", State: terminal.StateRunning}}
					source.pidSamples[id] = observability.PIDSample{SandboxID: id, ObservedAt: now, PIDsCurrent: 42}
				}
				manager, err := NewManager(t.Context(), source, Config{RefreshEvery: 100 * time.Millisecond, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
				if err != nil {
					t.Fatal(err)
				}
				defer manager.Close()
				subscription, err := manager.Subscribe(t.Context(), "owner")
				if err != nil {
					t.Fatal(err)
				}
				defer subscription.Close()
				target := strconv.Itoa(scenario.count - 1)
				ctx, cancel := context.WithTimeout(t.Context(), 6500*time.Millisecond)
				defer cancel()
				for {
					payload, nextErr := subscription.Next(ctx)
					if nextErr != nil {
						source.callMu.Lock()
						calls := fmt.Sprint(source.calls)
						source.callMu.Unlock()
						t.Fatalf("healthy PID sample %s was starved; calls=%s: %v", target, calls, nextErr)
					}
					var event Message
					if json.Unmarshal(payload, &event) == nil && event.Kind == "pid_sample" && event.ID == target {
						return
					}
				}
			})
		})
	}
}

func TestPIDRefreshOverlapIsDeduplicatedAndCloseWaits(t *testing.T) {
	now := time.Now().UTC()
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	source := &memorySource{
		sessions:   []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now}},
		terminals:  map[string][]terminal.Record{"sandbox": {}},
		pidSamples: map[string]observability.PIDSample{"sandbox": {SandboxID: "sandbox", ObservedAt: now, PIDsCurrent: 1}},
		pidStarted: started,
		pidRelease: release,
	}
	manager, err := NewManager(t.Context(), source, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("PID refresh did not start")
	}
	manager.Invalidate("owner")
	manager.Invalidate("owner")
	time.Sleep(50 * time.Millisecond)
	source.mu.Lock()
	loads := source.pidLoads
	source.mu.Unlock()
	if loads != 1 {
		t.Fatalf("overlapping refresh started %d PID reads, want 1", loads)
	}
	closed := make(chan struct{})
	go func() { manager.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("manager close did not cancel and join PID refresh")
	}
}

func TestPIDFailureRetainsLastSampleAndOnlyDegradesMetrics(t *testing.T) {
	now := time.Now().UTC()
	source := &memorySource{
		sessions:   []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now}},
		terminals:  map[string][]terminal.Record{"sandbox": {{ID: "tab", OwnerID: "owner", SessionID: "sandbox", State: terminal.StateRunning}}},
		pidSamples: map[string]observability.PIDSample{"sandbox": {SandboxID: "sandbox", ObservedAt: now, PIDsCurrent: 7}},
	}
	manager, err := NewManager(t.Context(), source, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for {
		payload, err := subscription.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var message Message
		if json.Unmarshal(payload, &message) == nil && message.Kind == "pid_sample" {
			break
		}
	}
	source.mu.Lock()
	source.pidErr = errors.New("metrics unavailable")
	source.mu.Unlock()
	manager.Invalidate("owner")
	for {
		payload, err := subscription.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var message Message
		if json.Unmarshal(payload, &message) == nil && message.Type == "source.health" && message.Kind == "metrics" {
			data, _ := message.Data.(map[string]any)
			if data["status"] == "degraded" {
				break
			}
		}
	}
	manager.mu.Lock()
	snapshot := cloneSnapshot(manager.owners["owner"].snapshot)
	manager.mu.Unlock()
	if snapshot.PIDSamples["sandbox"].PIDsCurrent != 7 {
		t.Fatalf("metrics failure discarded last sample: %+v", snapshot.PIDSamples)
	}
	if snapshot.SourceHealth["runtime"] != "healthy" || snapshot.SourceHealth["metrics"] != "degraded" {
		t.Fatalf("metrics failure affected wrong source: %+v", snapshot.SourceHealth)
	}
}

// A read that confirms no current sample (PIDHistory.Latest returns nil once
// the last one left the history window) retires the cached sample. Otherwise a
// healthy neighbor keeps the shared metrics deadline fresh and the browser
// plots the retired count at the current time.
func TestPIDSampleWithoutCurrentObservationIsRemovedBesideHealthyNeighbor(t *testing.T) {
	now := time.Now().UTC()
	source := &memorySource{
		sessions: []session.Record{
			{ID: "expired", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now},
			{ID: "quiet", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now},
		},
		terminals: map[string][]terminal.Record{
			"expired": {{ID: "tab-expired", OwnerID: "owner", SessionID: "expired", State: terminal.StateRunning}},
			"quiet":   {{ID: "tab-quiet", OwnerID: "owner", SessionID: "quiet", State: terminal.StateRunning}},
		},
		pidSamples: map[string]observability.PIDSample{
			"expired": {SandboxID: "expired", ObservedAt: now, PIDsCurrent: 100},
			"quiet":   {SandboxID: "quiet", ObservedAt: now, PIDsCurrent: 7},
		},
	}
	manager, err := NewManager(t.Context(), source, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	for seen := map[string]bool{}; !seen["expired"] || !seen["quiet"]; {
		if message := nextMessage(t, subscription); message.Kind == "pid_sample" {
			seen[message.ID] = true
		}
	}
	source.mu.Lock()
	delete(source.pidSamples, "expired")
	source.pidSamples["quiet"] = observability.PIDSample{SandboxID: "quiet", ObservedAt: now.Add(5 * time.Second), PIDsCurrent: 7}
	source.mu.Unlock()
	manager.Invalidate("owner")
	for {
		message := nextMessage(t, subscription)
		if message.Kind == "pid_sample" && message.Type == "resource.remove" && message.ID == "expired" {
			break
		}
		if message.Kind == "pid_sample" && message.ID == "quiet" {
			t.Fatalf("an unchanged count was republished: %+v", message)
		}
	}
	manager.mu.Lock()
	snapshot := cloneSnapshot(manager.owners["owner"].snapshot)
	manager.mu.Unlock()
	if _, found := snapshot.PIDSamples["expired"]; found {
		t.Fatalf("retired sample stayed in the projection: %+v", snapshot.PIDSamples)
	}
	if snapshot.PIDSamples["quiet"].PIDsCurrent != 7 || snapshot.SourceHealth["metrics"] != "healthy" {
		t.Fatalf("healthy quiet neighbor was not preserved: %+v %+v", snapshot.PIDSamples, snapshot.SourceHealth)
	}
}

func TestInventoryCannotRestoreRetiredPIDSample(t *testing.T) {
	observed := time.Now().UTC()
	// Metrics retired "expired" after this inventory refresh copied its sample.
	current := Snapshot{
		Sessions:         []Session{{ID: "expired", Status: session.StateReady}, {ID: "quiet", Status: session.StateReady}},
		PIDSamples:       map[string]observability.PIDSample{"quiet": {SandboxID: "quiet", ObservedAt: observed, PIDsCurrent: 7}},
		SourceHealth:     map[string]string{"metrics": "healthy"},
		SourceObservedAt: map[string]time.Time{"metrics": observed},
	}
	next := Snapshot{
		Sessions: []Session{{ID: "expired", Status: session.StateReady}, {ID: "quiet", Status: session.StateReady}},
		PIDSamples: map[string]observability.PIDSample{
			"expired": {SandboxID: "expired", ObservedAt: observed.Add(-4 * time.Hour), PIDsCurrent: 100},
			"quiet":   {SandboxID: "quiet", ObservedAt: observed, PIDsCurrent: 7},
		},
		SourceHealth:     map[string]string{},
		SourceObservedAt: map[string]time.Time{},
	}
	mergeCurrentMetrics(current, &next)
	if _, found := next.PIDSamples["expired"]; found || next.PIDSamples["quiet"].PIDsCurrent != 7 {
		t.Fatalf("inventory restored a retired sample: %+v", next.PIDSamples)
	}
}

func TestInventoryCannotRollBackNewerPIDSample(t *testing.T) {
	oldAt := time.Now().UTC().Add(-time.Minute)
	newAt := oldAt.Add(time.Minute)
	current := Snapshot{
		Sessions:         []Session{{ID: "sandbox", Status: session.StateReady}},
		PIDSamples:       map[string]observability.PIDSample{"sandbox": {SandboxID: "sandbox", ObservedAt: newAt, PIDsCurrent: 22}},
		SourceHealth:     map[string]string{"metrics": "healthy"},
		SourceObservedAt: map[string]time.Time{"metrics": newAt},
	}
	next := Snapshot{
		Sessions:         []Session{{ID: "sandbox", Status: session.StateReady}},
		PIDSamples:       map[string]observability.PIDSample{"sandbox": {SandboxID: "sandbox", ObservedAt: oldAt, PIDsCurrent: 11}},
		SourceHealth:     map[string]string{"metrics": "degraded"},
		SourceObservedAt: map[string]time.Time{"metrics": oldAt},
	}
	mergeCurrentMetrics(current, &next)
	if next.PIDSamples["sandbox"].PIDsCurrent != 22 || !next.SourceObservedAt["metrics"].Equal(newAt) {
		t.Fatalf("stale inventory rolled metrics back: %+v", next)
	}
}

func int64Pointer(value int64) *int64 { return &value }

func TestInvalidationPublishesOrderedDeltaAfterSnapshot(t *testing.T) {
	now := time.Now().UTC()
	source := &memorySource{sessions: []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateProvisioning, CreatedAt: now, UpdatedAt: now}}, terminals: map[string][]terminal.Record{"sandbox": {}}}
	manager, _ := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 3})
	defer manager.Close()
	first, _ := manager.Subscribe(context.Background(), "owner")
	defer first.Close()
	var end Message
	for {
		payload, _ := first.Next(context.Background())
		json.Unmarshal(payload, &end)
		if end.Type == "snapshot.end" {
			break
		}
	}
	source.mu.Lock()
	source.sessions[0].Status = session.StateReady
	source.sessions[0].UpdatedAt = now.Add(time.Second)
	source.mu.Unlock()
	manager.Invalidate("owner")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var delta Message
	var payload []byte
	var err error
	for {
		payload, err = first.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if json.Unmarshal(payload, &delta) == nil && delta.Type != "source.health" && delta.Type != "heartbeat" {
			break
		}
	}
	if delta.Type != "resource.upsert" || delta.Sequence == 0 {
		t.Fatalf("unexpected delta: %s", payload)
	}
	second, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if begin := nextMessage(t, second); begin.Type != "snapshot.begin" {
		t.Fatalf("subscription did not start with a snapshot: %+v", begin)
	}
	source.mu.Lock()
	source.sessions = nil
	source.mu.Unlock()
	manager.Invalidate("owner")
	var snapshotEnd Message
	for {
		snapshotEnd = nextMessage(t, second)
		if snapshotEnd.Type == "snapshot.end" {
			break
		}
	}
	var removed Message
	for {
		payload, err = second.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		json.Unmarshal(payload, &removed)
		if removed.Type != "heartbeat" && removed.Type != "source.health" {
			break
		}
	}
	if removed.Type != "resource.remove" || removed.ID != "sandbox" || removed.Sequence <= snapshotEnd.SnapshotBoundary {
		t.Fatalf("unexpected removal: %s", payload)
	}
}

func TestConnectionLimitFailsClosed(t *testing.T) {
	source := &memorySource{terminals: map[string][]terminal.Record{}}
	manager, _ := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
	defer manager.Close()
	one, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if _, err = manager.Subscribe(context.Background(), "owner"); err != ErrCapacity {
		t.Fatalf("error=%v want capacity", err)
	}
}

func TestSubscribersShareOneOwnerProjectionLoad(t *testing.T) {
	source := &memorySource{terminals: map[string][]terminal.Record{}}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	first, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	for nextMessage(t, first).Type != "snapshot.end" {
	}
	second, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for nextMessage(t, second).Type != "snapshot.end" {
	}
	source.mu.Lock()
	loads := source.loads
	source.mu.Unlock()
	if loads != 1 {
		t.Fatalf("two subscribers caused %d source loads; want one shared projection", loads)
	}
	stats := manager.Stats()
	if stats.SourceReadsTotal != 1 || stats.Connections != 2 {
		t.Fatalf("workspace diagnostics do not describe the shared projection: %+v", stats)
	}
}

func TestConcurrentFirstSubscribersShareOneLoad(t *testing.T) {
	source := &memorySource{terminals: map[string][]terminal.Record{}, sessionStarted: make(chan struct{}, 1), sessionRelease: make(chan struct{})}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 64, MaxOwnerConnections: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	const subscribers = 32
	start := make(chan struct{})
	results := make(chan error, subscribers)
	var subscriptionsMu sync.Mutex
	var subscriptions []*Subscription
	for range subscribers {
		go func() {
			<-start
			subscription, subscribeErr := manager.Subscribe(t.Context(), "owner")
			if subscribeErr == nil {
				subscriptionsMu.Lock()
				subscriptions = append(subscriptions, subscription)
				subscriptionsMu.Unlock()
			}
			results <- subscribeErr
		}()
	}
	close(start)
	<-source.sessionStarted
	close(source.sessionRelease)
	for range subscribers {
		if subscribeErr := <-results; subscribeErr != nil {
			t.Fatal(subscribeErr)
		}
	}
	for _, subscription := range subscriptions {
		subscription.Close()
	}
	source.mu.Lock()
	loads := source.loads
	source.mu.Unlock()
	if loads != 1 {
		t.Fatalf("concurrent first subscriptions caused %d loads; want one", loads)
	}
}

func TestInvalidationJoinsInitialLoadAndRefreshesAfterIt(t *testing.T) {
	source := &memorySource{terminals: map[string][]terminal.Record{}, sessionStarted: make(chan struct{}, 2), sessionRelease: make(chan struct{})}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	result := make(chan error, 1)
	go func() {
		subscription, subscribeErr := manager.Subscribe(t.Context(), "owner")
		if subscription != nil {
			subscription.Close()
		}
		result <- subscribeErr
	}()
	<-source.sessionStarted
	manager.Invalidate("owner")
	close(source.sessionRelease)
	if subscribeErr := <-result; subscribeErr != nil {
		t.Fatal(subscribeErr)
	}
	deadline := time.After(time.Second)
	for {
		source.mu.Lock()
		loads := source.loads
		source.mu.Unlock()
		if loads == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("dirty initial load was not refreshed; loads=%d", loads)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestInitialLoadErrorIsSharedAndCanRetry(t *testing.T) {
	source := &memorySource{terminals: map[string][]terminal.Record{}, sessionErr: errors.New("source unavailable")}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if _, err = manager.Subscribe(t.Context(), "owner"); err == nil {
		t.Fatal("initial source failure was acknowledged")
	}
	source.mu.Lock()
	source.sessionErr = nil
	source.mu.Unlock()
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	subscription.Close()
}

func TestTenSandboxesWithEightTabsFitByteBoundedInitialSnapshot(t *testing.T) {
	now := time.Now().UTC()
	source := &memorySource{terminals: map[string][]terminal.Record{}}
	for sandboxIndex := 0; sandboxIndex < 10; sandboxIndex++ {
		sessionID := fmt.Sprintf("sandbox-%d", sandboxIndex)
		source.sessions = append(source.sessions, session.Record{ID: sessionID, OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now})
		for tabIndex := 0; tabIndex < 8; tabIndex++ {
			source.terminals[sessionID] = append(source.terminals[sessionID], terminal.Record{ID: fmt.Sprintf("tab-%d-%d", sandboxIndex, tabIndex), OwnerID: "owner", SessionID: sessionID, Title: "Terminal", State: terminal.StateRunning, DisplayState: terminal.DisplayLive, CreatedAt: now})
		}
	}
	manager, _ := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
	defer manager.Close()
	subscription, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	sessions, terminals := 0, 0
	for {
		message := nextMessage(t, subscription)
		if message.Type == "snapshot.chunk" && message.Kind == "session" {
			sessions++
		}
		if message.Type == "snapshot.chunk" && message.Kind == "terminal" {
			terminals++
		}
		if message.Type == "snapshot.end" {
			break
		}
	}
	if sessions != 10 || terminals != 80 {
		t.Fatalf("large initial snapshot incomplete: sessions=%d terminals=%d", sessions, terminals)
	}
}

func TestInitialSnapshotLargerThanLiveQueueStreamsToFastConsumer(t *testing.T) {
	source := &memorySource{terminals: map[string][]terminal.Record{}}
	for index := 0; index < 700; index++ {
		source.sessions = append(source.sessions, session.Record{ID: fmt.Sprintf("sandbox-%04d", index), OwnerID: "owner", Status: session.StateReady})
	}
	manager, err := NewManager(context.Background(), source, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	subscription, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	frames := 0
	for {
		message := nextMessage(t, subscription)
		frames++
		if message.Type == "snapshot.end" {
			break
		}
	}
	if frames <= 2048 {
		t.Fatalf("test snapshot used only %d frames; want more than live queue capacity", frames)
	}
}

func TestLargeInitialSnapshotUsesSharedLazyPublication(t *testing.T) {
	fixture := &memorySource{terminals: map[string][]terminal.Record{}}
	for index := 0; index < 5000; index++ {
		fixture.sessions = append(fixture.sessions, session.Record{ID: fmt.Sprintf("sandbox-%05d", index), OwnerID: "owner", Status: session.StateReady})
	}
	source := &inventorySource{source: fixture}
	config := DefaultConfig()
	config.RefreshEvery = time.Hour
	config.HeartbeatEvery = time.Hour
	manager, err := NewManager(t.Context(), source, config)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	first, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.mu.Lock()
	firstBytes := 0
	for _, frame := range first.initial {
		firstBytes += len(frame.Payload)
	}
	shared := first.snapshot
	first.mu.Unlock()
	second.mu.Lock()
	secondShared := second.snapshot
	second.mu.Unlock()
	if firstBytes > config.ClientQueueBytes {
		t.Fatalf("eager initial bytes = %d, queue limit = %d", firstBytes, config.ClientQueueBytes)
	}
	if shared == nil || shared != secondShared {
		t.Fatal("subscribers did not share one immutable snapshot publication")
	}
	seen := 0
	for {
		message := nextMessage(t, first)
		if message.Type == "snapshot.chunk" && message.Kind == "session" {
			seen++
		}
		if message.Type == "snapshot.end" {
			break
		}
	}
	if seen != len(fixture.sessions) {
		t.Fatalf("received sessions = %d, want %d", seen, len(fixture.sessions))
	}
}

func TestSnapshotPublicationChangesOnlyAfterOrderedPIDEvent(t *testing.T) {
	pidStarted := make(chan struct{}, 1)
	pidRelease := make(chan struct{})
	source := &memorySource{
		sessions:   []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady}},
		terminals:  map[string][]terminal.Record{"sandbox": {}},
		pidSamples: map[string]observability.PIDSample{},
		pidStarted: pidStarted,
		pidRelease: pidRelease,
	}
	config := DefaultConfig()
	config.RefreshEvery = time.Hour
	config.HeartbeatEvery = time.Hour
	manager, err := NewManager(t.Context(), source, config)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	first, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	select {
	case <-pidStarted:
	case <-t.Context().Done():
		t.Fatal("PID refresh did not start")
	}
	second, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.mu.Lock()
	publication := first.snapshot
	first.mu.Unlock()
	second.mu.Lock()
	secondPublication := second.snapshot
	second.mu.Unlock()
	if publication == nil || publication != secondPublication {
		t.Fatal("subscriptions at one revision did not share the publication")
	}
	for nextMessage(t, first).Type != "snapshot.end" {
	}
	close(pidRelease)
	for {
		message := nextMessage(t, first)
		if message.Type == "source.health" && message.Kind == "metrics" {
			break
		}
	}
	third, err := manager.Subscribe(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	third.mu.Lock()
	thirdPublication := third.snapshot
	third.mu.Unlock()
	if thirdPublication == nil || thirdPublication == publication {
		t.Fatal("ordered PID event did not create a new immutable publication")
	}
}

func TestHungSandboxDoesNotHideHealthyWorkspaceResources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		source := &memorySource{
			sessions: []session.Record{
				{ID: "healthy", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now},
				{ID: "hung", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now},
			},
			terminals: map[string][]terminal.Record{
				"healthy": {{ID: "tab", OwnerID: "owner", SessionID: "healthy", Title: "Terminal", State: terminal.StateRunning, DisplayState: terminal.DisplayLive, CreatedAt: now}},
			},
			delay: map[string]time.Duration{"hung": 10 * time.Second},
		}
		manager, _ := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
		defer manager.Close()
		started := time.Now()
		subscription, err := manager.Subscribe(context.Background(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		defer subscription.Close()
		foundTab, degraded := false, false
		for {
			message := nextMessage(t, subscription)
			if message.Kind == "terminal" && message.ID == "tab" {
				foundTab = true
			}
			if message.Type == "snapshot.begin" {
				data, _ := message.Data.(map[string]any)
				health, _ := data["source_health"].(map[string]any)
				degraded = health["runtime"] == "degraded"
			}
			if message.Type == "snapshot.end" {
				break
			}
		}
		if !foundTab || !degraded || time.Since(started) > 4*time.Second {
			t.Fatalf("healthy resources were blocked by a hung sandbox: found=%v degraded=%v elapsed=%s", foundTab, degraded, time.Since(started))
		}
	})
}

func TestIntegrationVerificationPublishesWithoutBlockingWorkspaceInventory(t *testing.T) {
	now := time.Now().UTC()
	freshUntil, accessExpires := now.Add(2*time.Minute), now.Add(time.Hour)
	source := &integrationSource{
		memorySource: &memorySource{sessions: []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now}}, terminals: map[string][]terminal.Record{"sandbox": {}}},
		status:       IntegrationStatus{GitLab: true, Codex: CodexConnectionStatus{State: "connected", Generation: "generation", FreshUntil: &freshUntil, AccessExpiresAt: &accessExpires, FreshForMS: 120_000}},
		started:      make(chan struct{}, 1), release: make(chan struct{}),
	}
	manager, err := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	subscription, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		payload, nextErr := subscription.Next(ctx)
		cancel()
		if nextErr != nil {
			t.Fatalf("inventory waited for integration verification: %v", nextErr)
		}
		var message Message
		if json.Unmarshal(payload, &message) != nil {
			t.Fatal("invalid workspace frame")
		}
		if message.Type == "snapshot.end" {
			break
		}
	}
	select {
	case <-source.started:
	case <-time.After(time.Second):
		t.Fatal("integration verification did not start")
	}
	close(source.release)
	for {
		message := nextMessage(t, subscription)
		if message.Kind == "integrations" {
			encoded, _ := json.Marshal(message.Data)
			var status IntegrationStatus
			_ = json.Unmarshal(encoded, &status)
			if status.Codex.State != "connected" || status.Codex.Generation != "generation" {
				t.Fatalf("integration status = %+v", status)
			}
			break
		}
	}
}

func TestCachedIntegrationFreshnessIsRecomputedForEveryDelivery(t *testing.T) {
	now := time.Now().UTC()
	freshUntil, accessExpires := now.Add(-time.Second), now.Add(time.Hour)
	stale := &IntegrationStatus{Codex: CodexConnectionStatus{
		State: "connected", Generation: "generation", Revision: 7,
		FreshUntil: &freshUntil, AccessExpiresAt: &accessExpires, FreshForMS: 120_000,
	}}
	message := integrationMessageForDelivery(Message{Type: "snapshot.chunk", Kind: "integrations", ID: "owner", Data: stale}, now)
	delivered, ok := message.Data.(*IntegrationStatus)
	if !ok || delivered.Codex.State != "unavailable" || delivered.Codex.Reason != "verification_stale" || delivered.Codex.FreshForMS != 0 {
		t.Fatalf("expired cached integration was renewed at delivery: %#v", message.Data)
	}
	if stale.Codex.State != "connected" || stale.Codex.FreshForMS != 120_000 {
		t.Fatalf("delivery mutated authoritative cached state: %+v", stale.Codex)
	}

	manager, err := NewManager(context.Background(), &memorySource{}, Config{RefreshEvery: time.Hour, HeartbeatEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	manager.mu.Lock()
	owner := manager.ensureOwnerLocked("owner")
	owner.loaded = true
	owner.snapshot.Integrations = stale
	manager.mu.Unlock()
	subscription, err := manager.Subscribe(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	for {
		frame := nextMessage(t, subscription)
		if frame.Kind == "integrations" {
			encoded, _ := json.Marshal(frame.Data)
			var status IntegrationStatus
			if json.Unmarshal(encoded, &status) != nil || status.Codex.State != "unavailable" || status.Codex.FreshForMS != 0 {
				t.Fatalf("new subscription received renewed cached status: %+v", status)
			}
		}
		if frame.Type == "snapshot.end" {
			break
		}
	}
}

func TestTransientSandboxFailurePreservesItsLastCommittedTabs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		source := &memorySource{
			sessions:  []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now}},
			terminals: map[string][]terminal.Record{"sandbox": {{ID: "tab", OwnerID: "owner", SessionID: "sandbox", Title: "Terminal", State: terminal.StateRunning, DisplayState: terminal.DisplayLive, CreatedAt: now}}},
			delay:     map[string]time.Duration{},
		}
		manager, _ := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 2 << 20, MaxConnections: 1})
		defer manager.Close()
		subscription, _ := manager.Subscribe(context.Background(), "owner")
		defer subscription.Close()
		for nextMessage(t, subscription).Type != "snapshot.end" {
		}
		source.mu.Lock()
		source.delay["sandbox"] = 10 * time.Second
		source.terminals["sandbox"] = nil
		source.mu.Unlock()
		manager.Invalidate("owner")
		for {
			message := nextMessage(t, subscription)
			if message.Type == "resource.remove" && message.ID == "tab" {
				t.Fatal("a transient source failure was published as terminal deletion")
			}
			if message.Type == "source.health" && message.Kind == "runtime" {
				data, _ := message.Data.(map[string]any)
				if data["status"] != "degraded" {
					t.Fatalf("unexpected health transition: %+v", message)
				}
				break
			}
		}
	})
}

func TestSlowSubscriberIsClosedWithoutBlockingAnotherSubscriber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().UTC()
		source := &memorySource{sessions: []session.Record{{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, CreatedAt: now, UpdatedAt: now}}, terminals: map[string][]terminal.Record{"sandbox": {}}}
		manager, _ := NewManager(context.Background(), source, Config{RefreshEvery: time.Hour, ClientQueueBytes: 16 << 10, MaxConnections: 2})
		defer manager.Close()
		slow, _ := manager.Subscribe(context.Background(), "owner")
		defer slow.Close()
		fast, _ := manager.Subscribe(context.Background(), "owner")
		defer fast.Close()
		for nextMessage(t, fast).Type != "snapshot.end" {
		}
		for index := 0; index < 100; index++ {
			source.mu.Lock()
			source.sessions[0].Failure = strings.Repeat("x", 512) + string(rune('a'+index%26))
			source.sessions[0].UpdatedAt = now.Add(time.Duration(index+1) * time.Second)
			source.mu.Unlock()
			manager.Invalidate("owner")
			// Consume all delivery frames through this update. Health frames are
			// also emitted on refresh; reading one arbitrary frame per mutation
			// would make this supposedly fast subscriber accumulate a backlog.
			for {
				message := nextMessage(t, fast)
				if message.Type != "resource.upsert" || message.Kind != "session" || message.ID != "sandbox" {
					continue
				}
				encoded, err := json.Marshal(message.Data)
				if err != nil {
					t.Fatal(err)
				}
				var updated Session
				if err := json.Unmarshal(encoded, &updated); err != nil {
					t.Fatal(err)
				}
				if updated.UpdatedAt.Equal(now.Add(time.Duration(index+1) * time.Second)) {
					break
				}
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		for {
			if _, err := slow.Next(ctx); err != nil {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("slow subscriber was not closed: %v", err)
				}
				break
			}
		}
		if stats := manager.Stats(); stats.Connections != 1 || stats.SlowClientsTotal != 1 {
			t.Fatalf("slow subscriber must be isolated from fast subscriber: %+v", stats)
		}
	})
}

func TestProjectTerminalRetainsDurableTitleVersion(t *testing.T) {
	now := time.Date(2026, 9, 24, 1, 0, 0, 0, time.UTC)
	projected := projectTerminal(terminal.Record{
		ID: "tab", SessionID: "sandbox", Title: "Renamed",
		TitleRevision: 7, TitleUpdatedAt: &now,
	})
	encoded, err := json.Marshal(projected)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatal(err)
	}
	if body["title_revision"] != float64(7) || body["title_updated_at"] != now.Format(time.RFC3339Nano) {
		t.Fatalf("workspace lost title ordering metadata: %s", encoded)
	}
}

func TestConversationListInvalidationIsCoalescedAndOwnerScoped(t *testing.T) {
	source := &memorySource{}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.HeartbeatEvery, cfg.CoalesceEvery = time.Hour, time.Hour, time.Hour
	manager, err := NewManager(t.Context(), source, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	subscriptions := make(map[string]*Subscription)
	boundaries := make(map[string]uint64)
	for _, owner := range []string{"first", "second"} {
		subscription, err := manager.Subscribe(t.Context(), owner)
		if err != nil {
			t.Fatal(err)
		}
		defer subscription.Close()
		subscriptions[owner] = subscription
		for {
			message := nextMessage(t, subscription)
			if message.Type == "snapshot.end" {
				boundaries[owner] = message.Sequence
				break
			}
		}
	}

	reads := manager.Stats().SourceReadsTotal
	manager.InvalidateConversations("first", "one")
	manager.InvalidateConversations("first", "one")
	manager.mu.Lock()
	manager.dispatchPendingLocked("first", manager.owners["first"])
	firstSequence := manager.owners["first"].sequence
	secondSequence := manager.owners["second"].sequence
	manager.mu.Unlock()

	message := nextMessage(t, subscriptions["first"])
	if message.Type != "resource.upsert" || message.Kind != "conversation_list" || message.ID != "one" ||
		message.Data != nil || firstSequence != boundaries["first"]+1 || secondSequence != boundaries["second"] {
		t.Fatalf("unexpected invalidation: %+v, first sequence %d, second sequence %d", message, firstSequence, secondSequence)
	}
	if current := manager.Stats().SourceReadsTotal; current != reads {
		t.Fatalf("workspace source reads: %d before invalidation, %d after", reads, current)
	}
}
