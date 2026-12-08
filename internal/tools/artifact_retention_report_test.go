package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// captureRetentionLogs collects the JSON log lines of one test.
func captureRetentionLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &output
}

// retentionLogLines returns the decoded lines of one event.
func retentionLogLines(t *testing.T, output *bytes.Buffer, event string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var line map[string]any
		if raw == "" || json.Unmarshal([]byte(raw), &line) != nil {
			continue
		}
		if line["event"] == event {
			lines = append(lines, line)
		}
	}
	return lines
}

// retainUntil runs retention steps, without waiting out the backoff after a
// deferred step, until the pass completes or the steps run out.
func retainUntil(t *testing.T, worker *Worker, repository *retentionTestRepository, steps int) {
	t.Helper()
	for range steps {
		repository.mu.Lock()
		done := repository.pass.Completed >= repository.pass.Requested
		repository.mu.Unlock()
		if done {
			return
		}
		worker.retentionMu.Lock()
		worker.retentionNotBefore = time.Time{}
		worker.retentionMu.Unlock()
		if _, err := worker.retainOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRetentionPassReportCountsEachCandidateOnce stops a step in the middle
// of its page with an eviction whose outcome is unknown, after it kept two
// candidates. The next step reads the same page again. The completed pass
// must count those two once, count the unknown attempt as failed, and log
// that attempt as an eviction with an unknown outcome before the committed
// one.
func TestRetentionPassReportCountsEachCandidateOnce(t *testing.T) {
	output := captureRetentionLogs(t)
	a, b, c := retentionTestArtifact("a", "1"), retentionTestArtifact("b", "2"), retentionTestArtifact("c", "3")
	repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{a, b, c},
		roots: RetentionRoots{Keys: map[string]string{"a": "session", "b": "profile_ready"}, ConsumersCurrent: true}, evictErrs: []error{errors.New("reply lost")}}
	worker := retentionTestWorker(t, repository, &retentionTestEngineBuilder{})
	retainUntil(t, worker, repository, 5)
	passes := retentionLogLines(t, output, "artifact_retention_pass")
	var completed map[string]any
	for _, line := range passes {
		if line["outcome"] == "completed" {
			completed = line
		}
	}
	if completed == nil {
		t.Fatalf("the pass did not complete: %v", passes)
	}
	want := map[string]float64{"examined": 3, "kept": 2, "kept_session": 1, "kept_profile_ready": 1, "evicted": 1, "failed": 1}
	for field, value := range want {
		if completed[field] != value {
			t.Fatalf("%s = %v, want %v: %v", field, completed[field], value, completed)
		}
	}
	var outcomes []string
	for _, line := range retentionLogLines(t, output, "artifact_eviction") {
		outcomes = append(outcomes, line["outcome"].(string))
	}
	if strings.Join(outcomes, ",") != "unknown,committed" {
		t.Fatalf("eviction lines = %v", outcomes)
	}
}

// TestRetentionStepDeadlineIsNamedAtTheFailingStage ends the step's own
// budget inside an Engine observation, inside a Mongo read of the roots and
// inside the interrupted-eviction observation, and checks that each deferral
// is logged as step_deadline with its stage. A cancellation of the worker and
// a timeout of a single Docker call keep the reason of their stage.
func TestRetentionStepDeadlineIsNamedAtTheFailingStage(t *testing.T) {
	block := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	interrupted := retentionTestArtifact("i", "9")
	for name, c := range map[string]struct {
		setup  func(*retentionTestRepository, *retentionTestEngineBuilder, context.CancelFunc)
		budget time.Duration
		reason string
		stage  string
	}{
		"containers": {setup: func(_ *retentionTestRepository, b *retentionTestEngineBuilder, _ context.CancelFunc) {
			b.containersHook = block
		}, reason: "step_deadline", stage: "engine_unknown"},
		"roots": {setup: func(r *retentionTestRepository, _ *retentionTestEngineBuilder, _ context.CancelFunc) {
			r.rootsHook = block
		}, reason: "step_deadline", stage: "roots_unknown"},
		"interrupted": {setup: func(r *retentionTestRepository, b *retentionTestEngineBuilder, _ context.CancelFunc) {
			r.interrupted = &interrupted
			b.absentHook = block
		}, reason: "step_deadline", stage: "engine_unknown"},
		"worker_canceled": {setup: func(_ *retentionTestRepository, b *retentionTestEngineBuilder, cancel context.CancelFunc) {
			b.containersHook = func(ctx context.Context) error {
				cancel()
				return block(ctx)
			}
		}, budget: time.Hour, reason: "engine_unknown"},
		"docker_timeout": {setup: func(_ *retentionTestRepository, b *retentionTestEngineBuilder, _ context.CancelFunc) {
			b.containersErr = context.DeadlineExceeded
		}, budget: time.Hour, reason: "engine_unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			output := captureRetentionLogs(t)
			repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("a", "1")}, roots: RetentionRoots{ConsumersCurrent: true}}
			builder := &retentionTestEngineBuilder{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.setup(repository, builder, cancel)
			worker := retentionTestWorker(t, repository, builder)
			worker.retentionStepBudget = 50 * time.Millisecond
			if c.budget != 0 {
				worker.retentionStepBudget = c.budget
			}
			_, _ = worker.retainOne(ctx)
			deferred := retentionLogLines(t, output, "artifact_retention_pass")
			if len(deferred) != 1 || deferred[0]["reason_code"] != c.reason || c.stage != "" && deferred[0]["stage"] != c.stage || c.stage == "" && deferred[0]["stage"] != nil {
				t.Fatalf("deferrals = %v, want reason %s stage %q", deferred, c.reason, c.stage)
			}
			if len(repository.evicted) != 0 || len(repository.resolved) != 0 {
				t.Fatalf("a step past its budget wrote: evicted=%v resolved=%v", repository.evicted, repository.resolved)
			}
		})
	}
}

// TestInterruptedEvictionThatCannotBeObservedDoesNotHoldThePass keeps the
// observation of an interrupted eviction of this Engine failing. The record
// must take one step, which reopens its cleanup under the existing bounded
// budget without recording a removal, and the pass must then go on over the
// ready candidates and complete.
func TestInterruptedEvictionThatCannotBeObservedDoesNotHoldThePass(t *testing.T) {
	output := captureRetentionLogs(t)
	interrupted := retentionTestArtifact("i", "9")
	repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, interrupted: &interrupted, candidates: []Artifact{retentionTestArtifact("a", "1")}, roots: RetentionRoots{ConsumersCurrent: true}}
	worker := retentionTestWorker(t, repository, &retentionTestEngineBuilder{absentErr: errors.New("image inspect failed")})
	retainUntil(t, worker, repository, 5)
	if repository.pass.Completed != 1 || len(repository.evicted) != 1 || len(repository.resolved) != 1 || repository.resolved[0] {
		t.Fatalf("pass=%+v evicted=%v resolved=%v", repository.pass, repository.evicted, repository.resolved)
	}
	lines := retentionLogLines(t, output, "artifact_eviction")
	if len(lines) != 2 || lines[0]["outcome"] != "cleanup_reopened" || lines[0]["observation"] != "unknown" || lines[1]["outcome"] != "committed" {
		t.Fatalf("eviction lines = %v", lines)
	}
}

type cleanupStorageRepository struct {
	*retentionTestRepository
	StorageRepository
	changeWrites int
}

func (r *cleanupStorageRepository) RecordStorageChange(context.Context) error {
	r.changeWrites++
	return nil
}

// TestCleanupLogsTheConfirmedRemovalOfAnEviction completes the cleanup of an
// eviction and of an ordinary failure. Only the eviction logs its release as
// removed, with the reason it was evicted for. Neither triggers storage work.
func TestCleanupLogsTheConfirmedRemovalOfAnEviction(t *testing.T) {
	output := captureRetentionLogs(t)
	evicting := retentionTestArtifact("e", "5")
	evicting.Status, evicting.CleanupPending = ArtifactFailed, true
	evicting.Eviction = &ArtifactEviction{Phase: EvictionRemoving, Reason: "manual", Generation: evicting.Generation, AttemptID: evicting.Attempt.ID}
	ordinary := retentionTestArtifact("o", "6")
	ordinary.Status, ordinary.CleanupPending = ArtifactFailed, true
	for _, a := range []Artifact{evicting, ordinary} {
		requests := &storageTestRepository{}
		repository := &cleanupStorageRepository{
			retentionTestRepository: &retentionTestRepository{cleanup: &a},
			StorageRepository:       requests,
		}
		collector := &storageTestCollector{started: make(chan struct{}, 1), release: make(chan struct{})}
		close(collector.release)
		worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, &retentionTestEngineBuilder{}, WorkerConfig{
			Service: ServiceConfig{BaseImage: "base", Platform: "linux/amd64"},
			Storage: collector,
		})
		if err != nil {
			t.Fatal(err)
		}
		if handled, err := worker.cleanupOne(t.Context()); !handled || err != nil {
			t.Fatalf("cleanup %s = %v %v", a.BuildKey, handled, err)
		}
		if requests.requested != 0 || repository.changeWrites != 0 || collector.calls.Load() != 0 {
			t.Fatalf("cleanup %s triggered storage work: requests=%d changes=%d calls=%d", a.BuildKey, requests.requested, repository.changeWrites, collector.calls.Load())
		}
	}
	lines := retentionLogLines(t, output, "artifact_eviction")
	if len(lines) != 1 || lines[0]["outcome"] != "removed" || lines[0]["reason_code"] != "manual" {
		t.Fatalf("eviction lines = %v", lines)
	}
}
