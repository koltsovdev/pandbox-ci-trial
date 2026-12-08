package tools

import (
	"context"
	"errors"
	"testing"
	"time"
)

// manualTestRepository adds owner requests to the retention fake.
type manualTestRepository struct {
	*retentionTestRepository
	requested   *Artifact
	decisions   []string
	evictions   []string
	evictDelay  []time.Duration
	refuseEvict bool
	holds       map[string]string
}

func (r *manualTestRepository) ManualEvictionCandidate(context.Context) (Artifact, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requested == nil {
		return Artifact{}, false, nil
	}
	return *r.requested, true, nil
}
func (r *manualTestRepository) DecideManualEviction(_ context.Context, a Artifact, state, reason string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decisions = append(r.decisions, a.BuildKey+":"+state+":"+reason)
	r.requested = nil
	return true, nil
}
func (r *manualTestRepository) RecordRetentionHolds(_ context.Context, kept []Artifact) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holds == nil {
		r.holds = map[string]string{}
	}
	for _, a := range kept {
		r.holds[a.BuildKey] = a.RetentionHold.Reason
	}
	return nil
}
func (r *manualTestRepository) EvictArtifact(_ context.Context, a Artifact, reason string, delay time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuseEvict {
		return false, nil
	}
	r.evictions = append(r.evictions, a.BuildKey+":"+reason)
	r.evictDelay = append(r.evictDelay, delay)
	r.requested = nil
	return true, nil
}

func manualTestWorker(t *testing.T, requested Artifact, roots RetentionRoots, builder *retentionTestEngineBuilder) (*Worker, *manualTestRepository) {
	t.Helper()
	repository := &manualTestRepository{retentionTestRepository: &retentionTestRepository{pass: RetentionPass{Requested: 1}, roots: roots}, requested: &requested}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, builder, WorkerConfig{Service: ServiceConfig{BaseImage: "base", Platform: "linux/amd64"}})
	if err != nil {
		t.Fatal(err)
	}
	return worker, repository
}

// TestManualEvictionSkipsOnlyTheChurnDelay requests the release of a
// generation confirmed a moment ago. Nothing holds it, so it is evicted with
// the reason "manual" and no delay; the same generation held by a session, a
// container or a running operation is kept with that reason instead.
func TestManualEvictionSkipsOnlyTheChurnDelay(t *testing.T) {
	recent := retentionTestArtifact("a-recent", "1")
	now := time.Now()
	recent.TakenAt, recent.UpdatedAt = &now, now
	worker, repository := manualTestWorker(t, recent, RetentionRoots{ConsumersCurrent: true}, &retentionTestEngineBuilder{})
	if _, err := worker.retainOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(repository.evictions) != 1 || repository.evictions[0] != "a-recent:manual" || repository.evictDelay[0] != 0 || len(repository.decisions) != 0 {
		t.Fatalf("evictions=%v delays=%v decisions=%v", repository.evictions, repository.evictDelay, repository.decisions)
	}

	for name, setup := range map[string]func(*Artifact, *RetentionRoots, *retentionTestEngineBuilder){
		"session": func(a *Artifact, r *RetentionRoots, _ *retentionTestEngineBuilder) {
			r.Keys = map[string]string{a.BuildKey: "session"}
		},
		"container": func(a *Artifact, _ *RetentionRoots, b *retentionTestEngineBuilder) {
			b.containers = map[string]bool{a.LocalImage.ImageID: true}
		},
		"operation": func(a *Artifact, _ *RetentionRoots, _ *retentionTestEngineBuilder) { a.VerificationRequested = true },
	} {
		t.Run(name, func(t *testing.T) {
			a := retentionTestArtifact("b-held", "2")
			roots := RetentionRoots{ConsumersCurrent: true}
			builder := &retentionTestEngineBuilder{}
			setup(&a, &roots, builder)
			worker, repository := manualTestWorker(t, a, roots, builder)
			if _, err := worker.retainOne(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(repository.evictions) != 0 || len(repository.decisions) != 1 || repository.decisions[0] != "b-held:held:"+name {
				t.Fatalf("evictions=%v decisions=%v", repository.evictions, repository.decisions)
			}
		})
	}
}

// TestManualEvictionUnknownOrChangedIsNotRemoval covers the outcomes that are
// not a removal: unknown roots and a lost ownership leave the request pending
// without a decision; a compare-and-set that no longer matches records the
// request as changed.
func TestManualEvictionUnknownOrChangedIsNotRemoval(t *testing.T) {
	a := retentionTestArtifact("a", "1")

	worker, repository := manualTestWorker(t, a, RetentionRoots{ConsumersCurrent: true}, &retentionTestEngineBuilder{})
	repository.rootsErr = errors.New("primary unavailable")
	_, _ = worker.retainOne(t.Context())
	if len(repository.evictions) != 0 || len(repository.decisions) != 0 || repository.requested == nil {
		t.Fatalf("unknown roots: evictions=%v decisions=%v", repository.evictions, repository.decisions)
	}

	worker, repository = manualTestWorker(t, a, RetentionRoots{ConsumersCurrent: true}, &retentionTestEngineBuilder{})
	repository.owner = worker.id
	builder := worker.builder.(*retentionTestEngineBuilder)
	builder.containersHook = func(context.Context) error {
		repository.mu.Lock()
		defer repository.mu.Unlock()
		repository.owner = "other-worker"
		return nil
	}
	_, _ = worker.retainOne(t.Context())
	if len(repository.evictions) != 0 || len(repository.decisions) != 0 {
		t.Fatalf("lost ownership: evictions=%v decisions=%v", repository.evictions, repository.decisions)
	}

	worker, repository = manualTestWorker(t, a, RetentionRoots{ConsumersCurrent: true}, &retentionTestEngineBuilder{})
	repository.refuseEvict = true
	if _, err := worker.retainOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(repository.decisions) != 1 || repository.decisions[0] != "a:changed:changed" {
		t.Fatalf("changed: decisions=%v", repository.decisions)
	}
}

// TestRetentionRecordsWhyItKeptCandidates runs an ordinary pass and checks the
// reasons stored for the owner's view.
func TestRetentionRecordsWhyItKeptCandidates(t *testing.T) {
	held := retentionTestArtifact("a-held", "1")
	recent := retentionTestArtifact("b-recent", "2")
	recent.UpdatedAt = time.Now()
	worker, repository := manualTestWorker(t, Artifact{}, RetentionRoots{Keys: map[string]string{"a-held": "profile_ready"}, ConsumersCurrent: true}, &retentionTestEngineBuilder{})
	repository.requested = nil
	repository.candidates = []Artifact{held, recent}
	if _, err := worker.retainOne(t.Context()); err != nil {
		t.Fatal(err)
	}
	if repository.holds["a-held"] != "profile_ready" || repository.holds["b-recent"] != "recent" || len(repository.evictions) != 0 {
		t.Fatalf("holds=%v evictions=%v", repository.holds, repository.evictions)
	}
}
