package observability

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type pidHistoryRepository struct {
	mu      sync.Mutex
	samples []PIDSample
	stored  chan struct{}
}

func (r *pidHistoryRepository) UpsertSandboxPIDSample(_ context.Context, sample PIDSample) error {
	r.mu.Lock()
	for _, existing := range r.samples {
		if existing.SandboxID == sample.SandboxID && existing.RuntimeIncarnation == sample.RuntimeIncarnation && existing.ObservedBucket.Equal(sample.ObservedBucket) {
			r.mu.Unlock()
			select {
			case r.stored <- struct{}{}:
			default:
			}
			return nil
		}
	}
	r.samples = append(r.samples, sample)
	r.mu.Unlock()
	select {
	case r.stored <- struct{}{}:
	default:
	}
	return nil
}

func (r *pidHistoryRepository) ListSandboxPIDSamples(_ context.Context, sandboxID string, since time.Time, limit int) ([]PIDSample, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]PIDSample, 0, len(r.samples))
	for _, sample := range r.samples {
		if sample.SandboxID == sandboxID && !sample.ObservedAt.Before(since) {
			result = append(result, sample)
		}
	}
	if len(result) > limit {
		result = result[len(result)-limit:]
	}
	return result, nil
}

func (r *pidHistoryRepository) LatestSandboxPIDSample(_ context.Context, sandboxID string) (PIDSample, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for index := len(r.samples) - 1; index >= 0; index-- {
		if r.samples[index].SandboxID == sandboxID {
			return r.samples[index], true, nil
		}
	}
	return PIDSample{}, false, nil
}

func TestPIDHistoryPersistsOnlyVerifiedWorkspaceMetrics(t *testing.T) {
	repository := &pidHistoryRepository{stored: make(chan struct{}, 2)}
	history, err := NewPIDHistory(t.Context(), repository, "installation", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	now := time.Date(2026, 9, 15, 12, 0, 3, 0, time.UTC)
	history.now = func() time.Time { return now }
	current, events := int64(146), int64(2)
	sandbox := appRuntime.Sandbox{ContainerID: "container", SessionID: "sandbox", Role: appRuntime.RoleWorkspace}
	if !history.Observe(sandbox, "runtime", RuntimeMetrics{PIDsCurrent: &current, PIDsEventsMax: &events}, now) {
		t.Fatal("supported workspace metric was not admitted")
	}
	select {
	case <-repository.stored:
	case <-time.After(time.Second):
		t.Fatal("PID sample was not persisted")
	}
	samples, err := history.History(t.Context(), sandbox.SessionID, now.Add(-time.Minute))
	if err != nil || len(samples) != 1 {
		t.Fatalf("History() = (%+v, %v), want one sample", samples, err)
	}
	sample := samples[0]
	if sample.PIDsCurrent != 146 || !sample.PIDsUnlimited || sample.PIDsMax != nil || sample.PIDsEventsMax == nil || *sample.PIDsEventsMax != 2 || !sample.ObservedBucket.Equal(now.Truncate(PIDSampleInterval)) {
		t.Fatalf("stored PID sample = %+v", sample)
	}
	if history.Observe(appRuntime.Sandbox{ContainerID: "login", SessionID: "login", Role: appRuntime.RoleLogin}, "runtime", RuntimeMetrics{PIDsCurrent: &current}, now) {
		t.Fatal("login runtime produced a Sandbox PID sample")
	}
	if history.Observe(sandbox, "runtime", RuntimeMetrics{}, now) {
		t.Fatal("runtime without PID metrics produced a zero sample")
	}
}

func TestPIDHistoryUsesIncarnationScopedFiveSecondIdentity(t *testing.T) {
	repository := &pidHistoryRepository{stored: make(chan struct{}, 4)}
	history, _ := NewPIDHistory(t.Context(), repository, "installation", slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer history.Close()
	current, limit := int64(10), int64(512)
	sandbox := appRuntime.Sandbox{ContainerID: "container", SessionID: "sandbox", Role: appRuntime.RoleWorkspace}
	base := time.Date(2026, 9, 15, 12, 0, 1, 0, time.UTC)
	for _, observation := range []struct {
		incarnation string
		at          time.Time
	}{{"runtime-a", base}, {"runtime-a", base.Add(time.Second)}, {"runtime-b", base.Add(2 * time.Second)}} {
		history.Observe(sandbox, observation.incarnation, RuntimeMetrics{PIDsCurrent: &current, PIDsMax: &limit}, observation.at)
	}
	deadline := time.After(time.Second)
	for {
		repository.mu.Lock()
		count := len(repository.samples)
		repository.mu.Unlock()
		if count == 2 {
			break
		}
		select {
		case <-repository.stored:
		case <-deadline:
			t.Fatalf("stored sample count = %d, want 2", count)
		}
	}
}
