package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type scopedFailureSource struct {
	Source
	mu     sync.Mutex
	failed map[string]bool
}

func (s *scopedFailureSource) ListTerminals(ctx context.Context, owner, id string) ([]terminal.Record, int, string, error) {
	s.mu.Lock()
	failed := s.failed[id]
	s.mu.Unlock()
	if failed {
		return nil, 0, "", errors.New("temporary inventory fault")
	}
	return s.Source.ListTerminals(ctx, owner, id)
}

func TestScopedRecoveryKeepsOtherFailedScopesDegraded(t *testing.T) {
	source := &scopedFailureSource{Source: &inventorySource{source: &memorySource{sessions: []session.Record{{ID: "a", Status: session.StateReady}, {ID: "b", Status: session.StateReady}, {ID: "headless", Status: session.StateReady, LaunchMode: session.LaunchHeadless}}}}, failed: map[string]bool{"a": true, "b": true}}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.ActivityEvery, cfg.HeartbeatEvery = time.Hour, time.Hour, time.Hour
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
	for _, step := range []struct {
		id     string
		failed bool
		health string
	}{{"a", false, "degraded"}, {"b", false, "healthy"}, {"a", true, "degraded"}, {"b", false, "degraded"}, {"a", false, "healthy"}} {
		source.mu.Lock()
		source.failed[step.id] = step.failed
		source.mu.Unlock()
		m.mu.Lock()
		m.startSessionLocked("owner", m.owners["owner"], step.id)
		m.mu.Unlock()
		m.loads.Wait()
		m.mu.Lock()
		owner := m.owners["owner"]
		health, fresh := owner.snapshot.SourceHealth["runtime"], m.freshnessLocked(owner)["runtime"]
		m.mu.Unlock()
		if health != step.health || (fresh > 0) != (health == "healthy") {
			t.Fatalf("scope %s failed=%t: health=%s freshness=%d", step.id, step.failed, health, fresh)
		}
	}
}

func TestTrafficCountsEverySourceRead(t *testing.T) {
	previous := slog.Default()
	var output bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	defer slog.SetDefault(previous)
	diagnostics.FlushTraffic(nil)
	output.Reset()
	release := make(chan struct{})
	close(release)
	source := &integrationSource{memorySource: &memorySource{sessions: []session.Record{{ID: "s", Status: session.StateReady}}}, release: release}
	cfg := DefaultConfig()
	cfg.RefreshEvery, cfg.ActivityEvery, cfg.HeartbeatEvery = time.Hour, time.Hour, time.Hour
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
	m.mu.Lock()
	owner := m.owners["owner"]
	m.startSessionLocked("owner", owner, "s")
	m.startIntegrationsLocked("owner", owner)
	m.mu.Unlock()
	m.loads.Wait()
	m.mu.Lock()
	m.startLoadLocked("owner", owner, triggerTimer)
	m.mu.Unlock()
	m.loads.Wait()
	reads := m.Stats().SourceReadsTotal
	if reads != 10 {
		t.Fatalf("source boundary calls=%d, want10", reads)
	}
	diagnostics.FlushTraffic(nil)
	decoder := json.NewDecoder(&output)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == "workspace_stream_stats" {
			if event["source_reads"] != float64(reads) {
				t.Fatalf("exported source_reads=%v, actual=%d", event["source_reads"], reads)
			}
			return
		}
	}
	t.Fatal("traffic event missing")
}

func TestFrameTrafficCountsCompletedWritesWithoutReparsing(t *testing.T) {
	previous := slog.Default()
	var output bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	defer slog.SetDefault(previous)
	diagnostics.FlushTraffic(nil)
	output.Reset()
	frame := encodeFrame(Message{Type: "resource.upsert", Kind: "terminal", Data: map[string]string{"title": "Unicode🙂"}})
	// Encoding alone is not a network write. One encoding may serve two clients.
	_ = encodeFrame(Message{Type: "resource.remove", Kind: "session", ID: "unwritten"})
	m := &Manager{}
	first, second := &Subscription{manager: m}, &Subscription{manager: m}
	first.ObserveFrameWrite(frame, len(frame.Payload)+7)
	second.ObserveFrameWrite(frame, len(frame.Payload))
	diagnostics.FlushTraffic(nil)
	var event map[string]any
	if err := json.NewDecoder(&output).Decode(&event); err != nil {
		t.Fatal(err)
	}
	if event["frames_sent"] != float64(2) || event["frames_resource_upsert"] != float64(2) || event["frames_kind_terminal"] != float64(2) || event["bytes_sent"] != float64(2*len(frame.Payload)+7) || event["frames_resource_remove"] != nil {
		t.Fatalf("completed-write accounting=%v", event)
	}
}
