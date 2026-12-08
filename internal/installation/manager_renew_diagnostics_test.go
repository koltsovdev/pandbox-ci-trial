package installation

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
)

func TestRenewLogsStartBeforeStoreCallAndOutcome(t *testing.T) {
	records := &recordingHandler{}
	repository := &scriptedRenewRepository{managerRepository: managerRepository{acquire: true}, records: records, hold: make(chan struct{}), entered: make(chan struct{})}
	manager, err := acquireWithTiming(context.Background(), repository, slog.New(records), 30*time.Second, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	scheduled := time.Now().Add(-1500 * time.Millisecond)
	result := make(chan bool, 1)
	go func() { result <- manager.renewAttempt(scheduled) }()
	// The repository call is blocked: a hung attempt must already be visible.
	<-repository.entered
	start := records.find(t, "manager_lease_renew_started")
	if records.has("manager_lease_renew_completed") {
		t.Fatal("completion logged before the repository call returned")
	}
	if delay := start.int(t, "scheduling_delay_ms"); delay < 1500 {
		t.Fatalf("scheduling_delay_ms = %d, want >= 1500", delay)
	}
	if remaining := start.int(t, "remaining_ms"); remaining <= 0 || remaining > 30_000 {
		t.Fatalf("start remaining_ms = %d", remaining)
	}
	for _, key := range []string{"started_at", "previous_not_after", "lease_revision", "manager_id"} {
		start.value(t, key)
	}
	time.Sleep(20 * time.Millisecond)
	close(repository.hold)
	if !<-result {
		t.Fatal("renewal failed")
	}
	done := records.find(t, "manager_lease_renew_completed")
	if done.level != slog.LevelInfo || done.str(t, "outcome") != "renewed" || !done.bool(t, "renewed") || !done.bool(t, "local_extension_accepted") {
		t.Fatalf("completion = %+v", done)
	}
	if duration := done.int(t, "duration_ms"); duration < 20 {
		t.Fatalf("duration_ms = %d, want the full blocked call", duration)
	}
	for _, key := range []string{"completed_at", "remaining_ms", "granted_not_after", "grant_revision"} {
		done.value(t, key)
	}
}

func TestRenewCompletionSeparatesStoreErrorRefusalAndLocalRejection(t *testing.T) {
	for name, test := range map[string]struct {
		script  func(*scriptedRenewRepository)
		outcome string
		renewed bool
		reason  string
	}{
		"store error":      {script: func(r *scriptedRenewRepository) { r.err = context.DeadlineExceeded }, outcome: "store_error"},
		"ownership lost":   {script: func(r *scriptedRenewRepository) { r.refuse = true }, outcome: "ownership_lost"},
		"wrong generation": {script: func(r *scriptedRenewRepository) { r.generation = 2 }, outcome: "local_check_rejected", renewed: true, reason: "generation_mismatch"},
		"stale revision":   {script: func(r *scriptedRenewRepository) { r.staleRevision = true }, outcome: "local_check_rejected", renewed: true, reason: "revision_not_newer"},
	} {
		t.Run(name, func(t *testing.T) {
			records := &recordingHandler{}
			repository := &scriptedRenewRepository{managerRepository: managerRepository{acquire: true}, records: records}
			manager, err := acquireWithTiming(context.Background(), repository, slog.New(records), 30*time.Second, 10*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			test.script(repository)
			if manager.renewOnce() {
				t.Fatal("renewal unexpectedly succeeded")
			}
			done := records.find(t, "manager_lease_renew_completed")
			if done.level != slog.LevelWarn || done.str(t, "outcome") != test.outcome || done.bool(t, "renewed") != test.renewed || done.bool(t, "local_extension_accepted") {
				t.Fatalf("completion = %+v", done)
			}
			if test.reason != "" && done.str(t, "rejection_reason") != test.reason {
				t.Fatalf("rejection_reason = %v, want %s", done.attrs["rejection_reason"], test.reason)
			}
			if _, ok := done.attrs["scheduling_delay_ms"]; ok {
				t.Fatal("an unscheduled attempt reported a scheduling delay")
			}
			_ = manager.Close()
		})
	}
}

func TestLeaseRejectionReportsLateResponse(t *testing.T) {
	now := time.Now()
	previous := leaseObservation{validUntil: now.Add(-time.Millisecond), authorityGeneration: 1, revision: 3}
	if reason := leaseRejection(false, previous, LeaseGrant{Generation: 1, Revision: 4}, now.Add(time.Second), now); reason != "local_lease_expired" {
		t.Fatalf("reason = %s", reason)
	}
	previous.validUntil = now.Add(time.Second)
	if reason := leaseRejection(false, previous, LeaseGrant{Generation: 1, Revision: 4}, now, now); reason != "grant_expired_on_arrival" {
		t.Fatalf("reason = %s", reason)
	}
}

type scriptedRenewRepository struct {
	managerRepository
	records       *recordingHandler
	hold          chan struct{}
	entered       chan struct{}
	enterOnce     sync.Once
	err           error
	refuse        bool
	generation    uint64
	staleRevision bool
}

func (r *scriptedRenewRepository) RenewManagerLock(ctx context.Context, holder string, ttl time.Duration) (LeaseGrant, bool, error) {
	if r.hold != nil {
		r.enterOnce.Do(func() {
			close(r.entered)
		})
		<-r.hold
	}
	if r.err != nil {
		return LeaseGrant{}, false, r.err
	}
	if r.refuse {
		return LeaseGrant{}, false, nil
	}
	grant, renewed, err := r.managerRepository.RenewManagerLock(ctx, holder, ttl)
	if r.generation != 0 {
		grant.Generation = r.generation
	}
	if r.staleRevision {
		grant.Revision = 1
	}
	return grant, renewed, err
}

type capturedRecord struct {
	level slog.Level
	attrs map[string]slog.Value
}

func (r capturedRecord) value(t *testing.T, key string) slog.Value {
	t.Helper()
	value, ok := r.attrs[key]
	if !ok {
		t.Fatalf("record lacks %s: %+v", key, r.attrs)
	}
	return value
}
func (r capturedRecord) int(t *testing.T, key string) int64  { return r.value(t, key).Int64() }
func (r capturedRecord) str(t *testing.T, key string) string { return r.value(t, key).String() }
func (r capturedRecord) bool(t *testing.T, key string) bool  { return r.value(t, key).Bool() }

type recordingHandler struct {
	mu      sync.Mutex
	records []capturedRecord
}

func (*recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler     { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler          { return h }
func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	captured := capturedRecord{level: record.Level, attrs: map[string]slog.Value{}}
	record.Attrs(func(attr slog.Attr) bool { captured.attrs[attr.Key] = attr.Value.Resolve(); return true })
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, captured)
	return nil
}
func (h *recordingHandler) has(event string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, record := range h.records {
		if record.attrs["event"].String() == event {
			return true
		}
	}
	return false
}
func (h *recordingHandler) find(t *testing.T, event string) capturedRecord {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, record := range h.records {
		if record.attrs["event"].String() == event {
			return record
		}
	}
	t.Fatalf("no %s record", event)
	return capturedRecord{}
}
