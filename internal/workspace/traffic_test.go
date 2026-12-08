package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

// clockSource advances the Manager clock inside each real source call, so a
// refresh duration is the sum of the source calls it actually made.
type clockSource struct {
	Source
	mu       sync.Mutex
	now      time.Time
	sessions time.Duration
	scoped   time.Duration
}

func (s *clockSource) Now() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

func (s *clockSource) advance(by time.Duration) {
	s.mu.Lock()
	s.now = s.now.Add(by)
	s.mu.Unlock()
}

func (s *clockSource) ListSessions(ctx context.Context, owner string) ([]session.Record, error) {
	s.advance(s.sessions)
	return s.Source.ListSessions(ctx, owner)
}

func (s *clockSource) ListTerminals(ctx context.Context, owner, id string) ([]terminal.Record, int, string, error) {
	s.advance(s.scoped)
	return s.Source.ListTerminals(ctx, owner, id)
}

func TestTrafficSeparatesRefreshCausesTriggersCoalescingAndDuration(t *testing.T) {
	previous := slog.Default()
	var output bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	defer slog.SetDefault(previous)
	diagnostics.FlushTraffic(nil)
	output.Reset()
	memory := &memorySource{sessions: []session.Record{{ID: "s", Status: session.StateReady}}}
	source := &clockSource{Source: &inventorySource{source: memory}, now: time.Unix(1_000_000, 0), sessions: 250 * time.Millisecond, scoped: 40 * time.Millisecond}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.ActivityEvery, cfg.HeartbeatEvery, cfg.Now = time.Hour, time.Hour, time.Hour, source.Now
	m, err := NewManager(t.Context(), source, cfg)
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
	m.loads.Wait()
	// Four causes inside one coalescing window become one pending refresh.
	m.InvalidateFrom(CauseRecap)("owner")
	m.InvalidateFrom(CauseLifecycle)("owner")
	m.InvalidateSession("owner", "s")
	m.InvalidateIntegrations("owner")
	source.advance(m.cfg.CoalesceEvery)
	m.flushInvalidations()
	m.loads.Wait()
	// A timer refresh that meets a running load is absorbed into its rerun.
	started, release := make(chan struct{}, 1), make(chan struct{})
	memory.mu.Lock()
	memory.sessionStarted, memory.sessionRelease = started, release
	memory.mu.Unlock()
	m.startRefresh("owner")
	<-started
	m.startRefresh("owner")
	close(release)
	m.loads.Wait()
	m.mu.Lock()
	m.startSessionLocked("owner", m.owners["owner"], "s")
	m.mu.Unlock()
	m.loads.Wait()
	reads := m.Stats().SourceReadsTotal
	diagnostics.FlushTraffic(nil)
	event := trafficEventFields(t, &output)
	want := map[string]float64{
		"invalidations_recap": 1, "invalidations_lifecycle": 1, "invalidations_terminal_scope": 1, "invalidations_integrations": 1, "invalidations_coalesced": 3,
		"refreshes": 3, "refreshes_subscription": 1, "refreshes_pending": 1, "refreshes_timer": 1, "refreshes_coalesced": 1, "refreshes_terminal": 1,
		// A full refresh read the session list plus one terminal inventory.
		"refresh_max_ms": 290, "refresh_terminal_max_ms": 40, "source_reads": float64(reads),
	}
	for name, value := range want {
		if event[name] != value {
			t.Fatalf("%s=%v, want %v in %v", name, event[name], value, event)
		}
	}
	if event["invalidations_mutation"] != nil {
		t.Fatalf("attributed invalidation counted as mutation: %v", event)
	}
}

func trafficEventFields(t *testing.T, output *bytes.Buffer) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(output)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == trafficEvent {
			return event
		}
	}
	t.Fatal("traffic event missing")
	return nil
}
