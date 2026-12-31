package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
)

const retentionTestEngine = "engine-a"

func retentionTestLocal(seed string) artifact.LocalImage {
	return artifact.LocalImage{EngineID: retentionTestEngine, ImageID: "sha256:" + strings.Repeat(seed, 64), Platform: "linux/amd64"}
}

func retentionTestArtifact(key, seed string) Artifact {
	local := retentionTestLocal(seed)
	attempt := strings.Repeat(seed, 64)
	return Artifact{BuildKey: key, Status: ArtifactReady, Generation: 1, Platform: "linux/amd64", LocalImage: local, UpdatedAt: time.Now().Add(-2 * ArtifactRetentionDelay),
		Attempt: &MaterializationAttempt{ID: attempt, Locator: "pandbox-artifact:" + attempt, EngineID: retentionTestEngine, Finished: true, Dispatched: true, Candidate: &local}}
}

type retentionTestRepository struct {
	workerRepositoryStub
	unitProfileRepository
	mu sync.Mutex
	// owner, when set, is the only worker instance that owns the state.
	owner        string
	ownershipErr error
	// candidatesHook runs before the candidate read, outside the lock.
	candidatesHook func()
	releases       []Release
	artifacts      map[string]Artifact
	// slotEvents records the order of cleanup reads and ordinary claims.
	slotEvents []string
	pass       RetentionPass
	candidates []Artifact
	roots      RetentionRoots
	rootsErr   error
	// rootsHook runs before the root read, outside the lock.
	rootsHook     func(context.Context) error
	ownershipLost bool
	evicted       []string
	// evictErrs fail the next eviction compare-and-sets, one each.
	evictErrs   []error
	confirmed   []string
	events      []string
	cleanup     *Artifact
	claims      int
	interrupted *Artifact
	resolved    []bool
	release     Release
	worker      WorkerState
}

var _ retentionRepository = (*retentionTestRepository)(nil)

func (r *retentionTestRepository) RetentionPass(context.Context) (RetentionPass, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pass, nil
}
func (r *retentionTestRepository) RequestArtifactRetention(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pass.Requested++
	return nil
}
func (r *retentionTestRepository) AdvanceRetentionPass(_ context.Context, id string, revision int64, cursor string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ownedBy(id) {
		return ErrWorkerOwnership
	}
	r.pass.Pass, r.pass.Cursor = revision, cursor
	return nil
}
func (r *retentionTestRepository) CompleteRetentionPass(_ context.Context, id string, revision int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ownedBy(id) {
		return ErrWorkerOwnership
	}
	r.pass.Completed, r.pass.Cursor, r.pass.Pass = max(r.pass.Completed, revision), "", 0
	return nil
}
func (r *retentionTestRepository) ArtifactRetentionCandidates(_ context.Context, after string, limit int) ([]Artifact, error) {
	if r.candidatesHook != nil {
		r.candidatesHook()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []Artifact
	for _, a := range r.candidates {
		if a.BuildKey > after && len(result) < limit {
			result = append(result, a)
		}
	}
	return result, nil
}
func (r *retentionTestRepository) InterruptedEviction(_ context.Context, local artifact.LocalImage) (Artifact, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.interrupted == nil || r.interrupted.Attempt.EngineID != local.EngineID || r.interrupted.Platform != local.Platform {
		return Artifact{}, false, nil
	}
	return *r.interrupted, true, nil
}
func (r *retentionTestRepository) ArtifactRetentionRoots(ctx context.Context) (RetentionRoots, error) {
	if r.rootsHook != nil {
		if err := r.rootsHook(ctx); err != nil {
			return RetentionRoots{}, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rootsErr != nil {
		return RetentionRoots{}, r.rootsErr
	}
	roots := NewRetentionRoots()
	for k, v := range r.roots.Keys {
		roots.Keys[k] = v
	}
	for k, v := range r.roots.Images {
		roots.Images[k] = v
	}
	roots.ConsumersCurrent = r.roots.ConsumersCurrent
	return roots, nil
}
func (r *retentionTestRepository) EvictArtifact(_ context.Context, a Artifact, _ string, _ time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.evictErrs) > 0 {
		err := r.evictErrs[0]
		r.evictErrs = r.evictErrs[1:]
		return false, err
	}
	r.evicted = append(r.evicted, a.BuildKey)
	// The released artifact is no longer a ready candidate.
	r.candidates = slices.DeleteFunc(r.candidates, func(c Artifact) bool { return c.BuildKey == a.BuildKey })
	return true, nil
}
func (r *retentionTestRepository) RetentionOwnershipCurrent(_ context.Context, id string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ownershipErr != nil {
		return false, r.ownershipErr
	}
	return r.ownedBy(id), nil
}

// ownedBy must be called with the lock held.
func (r *retentionTestRepository) ownedBy(id string) bool {
	return !r.ownershipLost && (r.owner == "" || r.owner == id)
}
func (r *retentionTestRepository) SearchReleases(_ context.Context, tool, _ string, page, _ int) ([]Release, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []Release
	for _, release := range r.releases {
		if release.Tool == tool && page == 1 {
			result = append(result, release)
		}
	}
	return result, false, nil
}
func (r *retentionTestRepository) RecentToolVersions(context.Context, string, string, []string, int) ([]string, error) {
	return nil, nil
}
func (r *retentionTestRepository) ResolveInterruptedEviction(_ context.Context, _ Artifact, absent bool) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolved = append(r.resolved, absent)
	r.interrupted = nil
	return true, nil
}
func (r *retentionTestRepository) ConfirmArtifact(_ context.Context, ref artifact.Ref) (ConfirmOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.confirmed = append(r.confirmed, ref.BuildKey)
	r.events = append(r.events, "confirm:"+ref.BuildKey)
	return ArtifactConfirmed, nil
}
func (r *retentionTestRepository) Artifact(_ context.Context, key string) (Artifact, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.artifacts != nil {
		a, ok := r.artifacts[key]
		if !ok {
			return Artifact{}, session.ErrToolUnavailable
		}
		return a, nil
	}
	a := retentionTestArtifact(key, "c")
	return a, nil
}
func (r *retentionTestRepository) ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error) {
	d := environment.Definition{}
	return []environment.Profile{{ID: "requested", Definition: d, UnitDesired: &environment.Resolution{
		Composition: &environment.ToolComposition{Definition: d.PublicationDefinition(), Keys: []string{"requested"}},
	}}}, nil
}

func (r *retentionTestRepository) ClaimToolUnit(context.Context, map[string]environment.PreparationOrder, string, string, time.Time, time.Duration) (ToolUnitJob, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.claims++
	r.slotEvents = append(r.slotEvents, "claim")
	return ToolUnitJob{}, false, nil
}
func (r *retentionTestRepository) ArtifactCleanupCandidate(context.Context) (Artifact, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.slotEvents = append(r.slotEvents, "maintenance")
	if r.cleanup == nil {
		return Artifact{}, false, nil
	}
	return *r.cleanup, true, nil
}
func (r *retentionTestRepository) DeferArtifactCleanup(context.Context, string, int64, int64, time.Duration, string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return true, nil
}
func (r *retentionTestRepository) CompleteArtifactCleanup(context.Context, string, int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Keep a cleanup candidate pending forever: a flood of released images.
	return true, nil
}
func (r *retentionTestRepository) BlockArtifactCleanup(context.Context, Artifact, string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return true, nil
}
func (r *retentionTestRepository) WorkerState(context.Context) (WorkerState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.worker, nil
}
func (r *retentionTestRepository) RecordWorkerState(context.Context, WorkerState) error { return nil }
func (r *retentionTestRepository) CompleteReconcile(context.Context, string, int64, time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return nil
}
func (r *retentionTestRepository) CatalogState(context.Context, string, ServiceConfig) (CatalogState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.releases) > 0 {
		state := CatalogState{Tool: "codex", LatestVersion: r.releases[0].Version, ValidUntil: time.Now().Add(time.Hour)}
		for _, release := range r.releases {
			state.Stable = append(state.Stable, release.Version)
		}
		return state, nil
	}
	return CatalogState{Tool: "codex", LatestVersion: r.release.Version, Stable: []string{r.release.Version}, ValidUntil: time.Now().Add(time.Hour)}, nil
}
func (r *retentionTestRepository) Release(_ context.Context, _ string, version string) (Release, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, release := range r.releases {
		if release.Version == version {
			return release, nil
		}
	}
	return r.release, nil
}

type retentionTestEngineBuilder struct {
	unitBuilder
	builderStub
	// containersHook and absentHook run during the observation; a hook may
	// block until ctx ends and return its error.
	containersHook func(context.Context) error
	absentHook     func(context.Context) error
	containers     map[string]bool
	containersErr  error
	absent         bool
	absentErr      error
	cleanups       int
}

func (retentionTestEngineBuilder) engineIdentity(context.Context) (artifact.LocalImage, error) {
	return artifact.LocalImage{EngineID: retentionTestEngine, Platform: "linux/amd64"}, nil
}
func (b *retentionTestEngineBuilder) ContainerImages(ctx context.Context) (map[string]bool, error) {
	if b.containersHook != nil {
		if err := b.containersHook(ctx); err != nil {
			return nil, err
		}
	}
	return b.containers, b.containersErr
}
func (b *retentionTestEngineBuilder) AttemptLocatorAbsent(ctx context.Context, _ Artifact) (bool, error) {
	if b.absentHook != nil {
		if err := b.absentHook(ctx); err != nil {
			return false, err
		}
	}
	return b.absent, b.absentErr
}
func (b *retentionTestEngineBuilder) CleanupArtifactResources(context.Context, Artifact) error {
	b.cleanups++
	return nil
}

func retentionTestWorker(t *testing.T, repository *retentionTestRepository, builder *retentionTestEngineBuilder) *Worker {
	t.Helper()
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, builder, WorkerConfig{Service: ServiceConfig{BaseImage: "base", Platform: "linux/amd64"}, UnitVolumes: true, Mise: fixedMiseInput{}})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// TestRetentionEvictsOnlyUnheldReadyArtifacts keeps one candidate held by
// each kind of root the collector evaluates itself and evicts the only one
// nothing holds.
func TestRetentionEvictsOnlyUnheldReadyArtifacts(t *testing.T) {
	release := Release{Tool: "codex", Version: "1.0.0", SourceIdentity: "npm", SourceURL: "https://example.invalid", Integrity: "sha512"}
	warmKey := BuildKey(release, ServiceConfig{BaseImage: "base", Platform: "linux/amd64", RecipeRevision: CurrentRecipeRevision})
	unheld := retentionTestArtifact("a-unheld", "1")
	session := retentionTestArtifact("b-session", "2")
	stopped := retentionTestArtifact("c-stopped-container", "3")
	warm := retentionTestArtifact(warmKey, "4")
	foreign := retentionTestArtifact("e-other-engine", "5")
	foreign.Attempt.EngineID = "engine-b"
	noAttempt := retentionTestArtifact("f-no-attempt", "6")
	noAttempt.Attempt = nil
	recent := retentionTestArtifact("g-recent", "7")
	taken := time.Now()
	recent.TakenAt = &taken
	binding := retentionTestArtifact("h-binding", "8")
	repository := &retentionTestRepository{release: release, pass: RetentionPass{Requested: 1},
		candidates: []Artifact{unheld, session, stopped, foreign, noAttempt, recent, binding, warm},
		roots:      RetentionRoots{Keys: map[string]string{"b-session": "session"}, Images: map[string]string{retentionTestLocal("8").ImageID: "integration_binding"}, ConsumersCurrent: true}}
	builder := &retentionTestEngineBuilder{containers: map[string]bool{stopped.LocalImage.ImageID: true}}
	worker := retentionTestWorker(t, repository, builder)
	for range 10 {
		if _, err := worker.retainOne(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(repository.evicted) != 1 || repository.evicted[0] != "a-unheld" {
		t.Fatalf("evicted = %v", repository.evicted)
	}
	if repository.pass.Completed != 1 {
		t.Fatalf("pass not completed: %+v", repository.pass)
	}
}

// TestRetentionEvictsNothingWhenRootsOrEngineAreUnknown checks every reason
// that leaves the roots unknown.
func TestRetentionEvictsNothingWhenRootsOrEngineAreUnknown(t *testing.T) {
	for name, setup := range map[string]func(*retentionTestRepository, *retentionTestEngineBuilder){
		"engine": func(_ *retentionTestRepository, b *retentionTestEngineBuilder) {
			b.containersErr = errors.New("timeout")
		},
		"roots":     func(r *retentionTestRepository, _ *retentionTestEngineBuilder) { r.rootsErr = errors.New("mongo") },
		"consumers": func(r *retentionTestRepository, _ *retentionTestEngineBuilder) { r.roots.ConsumersCurrent = false },
		"ownership": func(r *retentionTestRepository, _ *retentionTestEngineBuilder) { r.ownershipLost = true },
	} {
		t.Run(name, func(t *testing.T) {
			repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("a", "1")}, roots: RetentionRoots{ConsumersCurrent: true}}
			builder := &retentionTestEngineBuilder{}
			setup(repository, builder)
			worker := retentionTestWorker(t, repository, builder)
			_, _ = worker.retainOne(t.Context())
			if len(repository.evicted) != 0 || repository.pass.Completed != 0 {
				t.Fatalf("evicted %v, pass %+v", repository.evicted, repository.pass)
			}
		})
	}
	// An unsupported MongoDB topology stops the pass with its own visible
	// reason; the worker keeps serving preparation.
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	topology := &retentionTestRepository{pass: RetentionPass{Requested: 1}, candidates: []Artifact{retentionTestArtifact("t", "1")}, roots: RetentionRoots{ConsumersCurrent: true}, rootsErr: fmt.Errorf("observe: %w", ErrRetentionTopology)}
	_, _ = retentionTestWorker(t, topology, &retentionTestEngineBuilder{}).retainOne(t.Context())
	slog.SetDefault(previous)
	if len(topology.evicted) != 0 || topology.pass.Completed != 0 || !strings.Contains(output.String(), `"reason_code":"mongo_topology_unsupported"`) {
		t.Fatalf("evicted %v, pass %+v, log %s", topology.evicted, topology.pass, output.String())
	}
	// A timeout while checking an interrupted eviction is not proof of
	// absence: the release is never recorded, and the cleanup of the same
	// attempt is reopened instead.
	interrupted := retentionTestArtifact("i", "9")
	repository := &retentionTestRepository{pass: RetentionPass{Requested: 1}, interrupted: &interrupted, roots: RetentionRoots{ConsumersCurrent: true}}
	worker := retentionTestWorker(t, repository, &retentionTestEngineBuilder{absentErr: context.DeadlineExceeded})
	_, _ = worker.retainOne(t.Context())
	if !slices.Equal(repository.resolved, []bool{false}) {
		t.Fatalf("a timeout was taken as an observation: %v", repository.resolved)
	}
	// The step's own budget ending during the observation forbids any write.
	interrupted = retentionTestArtifact("i", "9")
	repository = &retentionTestRepository{pass: RetentionPass{Requested: 1}, interrupted: &interrupted, roots: RetentionRoots{ConsumersCurrent: true}}
	worker = retentionTestWorker(t, repository, &retentionTestEngineBuilder{absentHook: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}})
	worker.retentionStepBudget = 20 * time.Millisecond
	_, _ = worker.retainOne(t.Context())
	if len(repository.resolved) != 0 {
		t.Fatalf("resolved after the step budget ended: %v", repository.resolved)
	}
}
