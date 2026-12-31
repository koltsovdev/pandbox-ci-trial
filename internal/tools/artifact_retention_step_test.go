package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// TestRetentionStepIsExclusiveAndSkippedWhenBusy holds one retention step at
// its candidate read and starts a build meanwhile. A second retention step
// skips the busy pass without touching its cursor or statistics. The requested
// follow-up pass still runs after the held pass completes.
func TestRetentionStepIsExclusiveAndSkippedWhenBusy(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var calls, overlaps atomic.Int32
	held := retentionTestArtifact("h-held", "2")
	repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("a-unheld", "1"), held},
		roots: RetentionRoots{Keys: map[string]string{held.BuildKey: "session"}, ConsumersCurrent: true}}
	repository.candidatesHook = func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return
		}
		select {
		case <-release:
		default:
			// A second step entered while the first one is held.
			overlaps.Add(1)
		}
	}
	worker := retentionTestWorker(t, repository, &retentionTestEngineBuilder{})
	first := make(chan error, 1)
	go func() { _, err := worker.retainOne(context.Background()); first <- err }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first slot never reached retention")
	}
	if err := repository.RequestArtifactRetention(t.Context()); err != nil {
		t.Fatal(err)
	}
	repository.mu.Lock()
	before := len(repository.slotEvents)
	repository.mu.Unlock()
	second := make(chan error, 1)
	go func() {
		if _, err := worker.retainOne(context.Background()); err != nil {
			second <- err
			return
		}
		second <- worker.BuildOne(context.Background())
	}()
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second slot: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second slot waited for the busy retention step")
	}
	repository.mu.Lock()
	secondSlot := slices.Clone(repository.slotEvents[before:])
	repository.mu.Unlock()
	if overlaps.Load() != 0 || !slices.Equal(secondSlot, []string{"claim"}) {
		t.Fatalf("overlapping steps=%d; the second pass did %v while retention was held, want claim", overlaps.Load(), secondSlot)
	}
	select {
	case <-first:
		t.Fatal("the first step was not held while the second slot ran")
	default:
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first slot: %v", err)
	}

	for range 8 {
		if _, err := worker.retainOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if len(repository.evicted) != 1 || repository.evicted[0] != "a-unheld" {
		t.Fatalf("evicted = %v", repository.evicted)
	}
	if repository.pass.Requested != 2 || repository.pass.Completed != 2 {
		t.Fatalf("the pass requested during the held step was lost: %+v", repository.pass)
	}
}

// TestRetentionStopsWhenOwnershipIsLostDuringObservation lets the worker pass
// its initial ownership write, holds an Engine observation, hands the worker
// state to another instance (or makes ownership unconfirmable) and releases
// the observation. The step must neither evict, nor resolve an interrupted
// eviction, nor advance or complete the pass.
func TestRetentionStopsWhenOwnershipIsLostDuringObservation(t *testing.T) {
	for name, lose := range map[string]func(*retentionTestRepository, *Worker){
		"taken_over":    func(r *retentionTestRepository, _ *Worker) { r.owner = "other-worker" },
		"heartbeat":     func(_ *retentionTestRepository, w *Worker) { w.retentionOwnershipLost.Store(true) },
		"unconfirmable": func(r *retentionTestRepository, _ *Worker) { r.ownershipErr = errors.New("primary unavailable") },
	} {
		t.Run(name+"/eviction", func(t *testing.T) {
			repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("a", "1")}, roots: RetentionRoots{ConsumersCurrent: true}}
			builder := &retentionTestEngineBuilder{}
			worker := retentionTestWorker(t, repository, builder)
			repository.owner = worker.id
			builder.containersHook = func(context.Context) error {
				repository.mu.Lock()
				defer repository.mu.Unlock()
				lose(repository, worker)
				return nil
			}
			_, _ = worker.retainOne(t.Context())
			if len(repository.evicted) != 0 || repository.pass.Completed != 0 || repository.pass.Cursor != "" {
				t.Fatalf("a step without ownership changed state: evicted=%v pass=%+v", repository.evicted, repository.pass)
			}
		})
		t.Run(name+"/interrupted", func(t *testing.T) {
			interrupted := retentionTestArtifact("i", "9")
			repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, interrupted: &interrupted, roots: RetentionRoots{ConsumersCurrent: true}}
			builder := &retentionTestEngineBuilder{absent: true}
			worker := retentionTestWorker(t, repository, builder)
			repository.owner = worker.id
			builder.absentHook = func(context.Context) error {
				repository.mu.Lock()
				defer repository.mu.Unlock()
				lose(repository, worker)
				return nil
			}
			_, _ = worker.retainOne(t.Context())
			if len(repository.resolved) != 0 {
				t.Fatalf("a step without ownership resolved an interrupted eviction: %v", repository.resolved)
			}
		})
	}
	// Control: with ownership kept the same step evicts.
	repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("a", "1")}, roots: RetentionRoots{ConsumersCurrent: true}}
	worker := retentionTestWorker(t, repository, &retentionTestEngineBuilder{})
	repository.owner = worker.id
	_, _ = worker.retainOne(t.Context())
	if len(repository.evicted) != 1 {
		t.Fatalf("control step evicted %v", repository.evicted)
	}
}

// TestRetentionStepHasItsOwnObservationBudget holds the container inventory
// until the step budget ends. The step returns promptly without an eviction,
// leaves the pass open for a later attempt, and the same preparation slot
// goes on to ordinary work.
func TestRetentionStepHasItsOwnObservationBudget(t *testing.T) {
	repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("a", "1")}, roots: RetentionRoots{ConsumersCurrent: true}}
	builder := &retentionTestEngineBuilder{containersHook: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	worker := retentionTestWorker(t, repository, builder)
	worker.retentionStepBudget = 50 * time.Millisecond
	started := time.Now()
	if _, err := worker.retainOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := worker.BuildOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the step outlived its budget: %v", elapsed)
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if len(repository.evicted) != 0 || repository.pass.Completed != 0 || repository.claims != 1 {
		t.Fatalf("evicted=%v pass=%+v claims=%d", repository.evicted, repository.pass, repository.claims)
	}
}

// busyWorkRepository keeps every other kind of work permanently due: a
// capability retry, a verification, a cleanup and a queued build are always
// there, and each of them consumes the turn it gets. It records the kind of
// work every turn did.
type busyWorkRepository struct {
	retentionTestRepository
	turnWork []string
}

func (r *busyWorkRepository) did(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.turnWork = append(r.turnWork, kind)
}
func (r *busyWorkRepository) ArtifactCleanupCandidate(ctx context.Context) (Artifact, bool, error) {
	r.did("cleanup")
	return r.retentionTestRepository.ArtifactCleanupCandidate(ctx)
}
func (r *busyWorkRepository) ClaimToolUnit(ctx context.Context, demand map[string]environment.PreparationOrder, phase, worker string, now time.Time, lease time.Duration) (ToolUnitJob, bool, error) {
	r.did("build")
	return r.retentionTestRepository.ClaimToolUnit(ctx, demand, phase, worker, now, lease)
}

// TestRetentionProgressesUnderContinuousCompetingWork keeps queued builds and
// cleanup due while retention traverses three pages. Each maintenance pass
// advances retention while each build pass claims queued work.
func TestRetentionProgressesUnderContinuousCompetingWork(t *testing.T) {
	repository := &busyWorkRepository{retentionTestRepository: retentionTestRepository{pass: RetentionPass{Requested: 1}, roots: RetentionRoots{Keys: map[string]string{}, ConsumersCurrent: true}}}
	pending := retentionTestArtifact("cleanup", "c")
	pending.Status, pending.CleanupPending = ArtifactFailed, true
	repository.cleanup = &pending
	unheld := 0
	for i := range 2*retentionPageSize + 10 {
		a := retentionTestArtifact(fmt.Sprintf("candidate-%03d", i), "1")
		if i%5 == 0 {
			unheld++
		} else {
			repository.roots.Keys[a.BuildKey] = "session"
		}
		repository.candidates = append(repository.candidates, a)
	}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, &retentionTestEngineBuilder{}, WorkerConfig{Service: ServiceConfig{BaseImage: "base", Platform: "linux/amd64"}, UnitVolumes: true, Mise: fixedMiseInput{}})
	if err != nil {
		t.Fatal(err)
	}
	// A step evicts at most one candidate, and the pass ends with a step per
	// page, so the pass needs at most unheld + pages steps.
	steps := unheld + 3
	for pass := 0; repository.pass.Completed == 0 && pass < steps; pass++ {
		worker.MaintainArtifacts(t.Context())
		_ = worker.BuildOne(t.Context())
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.pass.Completed != 1 || len(repository.evicted) != unheld {
		t.Fatalf("retention did not release its unheld artifacts: %+v with %d of %d evicted", repository.pass, len(repository.evicted), unheld)
	}
	for i := 0; i < len(repository.turnWork); i += 2 {
		if i+1 >= len(repository.turnWork) || repository.turnWork[i] != "cleanup" || repository.turnWork[i+1] != "build" {
			t.Fatalf("maintenance displaced a queued build: %v", repository.turnWork)
		}
	}
}
