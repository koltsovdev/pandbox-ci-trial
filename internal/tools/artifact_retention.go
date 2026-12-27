package tools

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

// Artifact retention releases ready images that no root holds any more.
//
// Protocol. A consumer stores its root (a session, a profile Desired, a
// reconcile target, an integration binding) and then confirms the exact
// artifact generation, which increments take_seq; only then does it use the
// image. The collector reads candidates with their take_seq, then reads all
// roots, then commits an eviction with a compare-and-set that requires the
// same take_seq. Either the collector's root read follows the consumer's root
// write and sees it, or the consumer's confirmation changes take_seq and the
// eviction fails, or the eviction wins and the confirmation is refused before
// the image is used. The commit turns the artifact into a failed artifact
// with pending cleanup, so the existing cleanup removes only the attempt's own
// tag and aliases and records the release. A released artifact is prepared
// again only when a root asks for it.

// RetentionConsumerProtocol is the consumer protocol a manager must announce,
// with a live lease, before the collector may evict anything.
const RetentionConsumerProtocol = 1

// ArtifactRetentionDelay keeps an artifact that became ready or was confirmed
// recently. It is a delay against churn, not the safety argument.
const ArtifactRetentionDelay = 30 * time.Minute

const retentionPageSize = 64

// ErrRetentionTopology is returned by a store whose topology cannot prove
// that a root read follows every acknowledged root write: anything other than
// a single MongoDB node read from its primary. The pass stops with the
// visible reason mongo_topology_unsupported; nothing else in V1 is affected.
var ErrRetentionTopology = errors.New("artifact retention requires a single-node MongoDB read from its primary")

// RetentionRoots maps build keys and image identities held by durable roots
// to the first reason that holds them.
type RetentionRoots struct {
	Keys             map[string]string
	Images           map[string]string
	ConsumersCurrent bool
}

func NewRetentionRoots() RetentionRoots {
	return RetentionRoots{Keys: map[string]string{}, Images: map[string]string{}}
}

func (r RetentionRoots) AddKey(key, reason string) {
	if key != "" && r.Keys[key] == "" {
		r.Keys[key] = reason
	}
}

func (r RetentionRoots) AddImage(image, reason string) {
	if image != "" && r.Images[image] == "" {
		r.Images[image] = reason
	}
}

// Holds reports the root that holds a, by its build key, its image or its
// attempt locator.
func (r RetentionRoots) Holds(a Artifact) (string, bool) {
	if reason := r.Keys[a.BuildKey]; reason != "" {
		return reason, true
	}
	if reason := r.Images[a.LocalImage.ImageID]; reason != "" {
		return reason, true
	}
	if a.Attempt != nil {
		if reason := r.Images[a.Attempt.Locator]; reason != "" {
			return reason, true
		}
	}
	return "", false
}

// RetentionPass is the durable pass request stored with the worker state.
type RetentionPass struct {
	Requested int64  `bson:"retention_requested"`
	Completed int64  `bson:"retention_completed"`
	Pass      int64  `bson:"retention_pass"`
	Cursor    string `bson:"retention_cursor"`
}

// RetentionRepository is the store a worker needs for retention. A store
// that implements it asserts so at compile time; a worker whose store does
// not implement it never evicts.
type RetentionRepository = retentionRepository

type retentionRepository interface {
	RetentionPass(context.Context) (RetentionPass, error)
	RequestArtifactRetention(context.Context) error
	AdvanceRetentionPass(context.Context, string, int64, string) error
	CompleteRetentionPass(context.Context, string, int64) error
	ArtifactRetentionCandidates(context.Context, string, int) ([]Artifact, error)
	InterruptedEviction(context.Context, artifact.LocalImage) (Artifact, bool, error)
	ArtifactRetentionRoots(context.Context) (RetentionRoots, error)
	EvictArtifact(context.Context, Artifact, string, time.Duration) (bool, error)
	ResolveInterruptedEviction(context.Context, Artifact, bool) (bool, error)
	RetentionOwnershipCurrent(context.Context, string) (bool, error)
}

// manualEvictionRepository is the optional store support for owner requests
// to release one ready generation, and for recording why a pass kept one.
type manualEvictionRepository interface {
	ManualEvictionCandidate(context.Context) (Artifact, bool, error)
	DecideManualEviction(context.Context, Artifact, string, string) (bool, error)
	RecordRetentionHolds(context.Context, []Artifact) error
}

type retentionEngine interface {
	engineIdentity(context.Context) (artifact.LocalImage, error)
	ContainerImages(context.Context) (map[string]bool, error)
	AttemptLocatorAbsent(context.Context, Artifact) (bool, error)
}

// retentionStats counts one pass; it is logged when the pass completes. The
// counts are kept in memory by the worker that runs the pass: after a restart
// they cover only the steps since the pass resumed from its stored cursor. A
// candidate is counted once the cursor has durably moved past it, so a page
// read again after a step that stopped in its middle is not counted twice.
// evicted counts committed evictions and failed counts eviction attempts
// whose compare-and-set outcome is unknown; such an attempt, if it applied,
// is neither evicted nor kept here, and its later removal is logged by the
// cleanup.
type retentionStats struct {
	revision  int64
	started   time.Time
	examined  int
	evicted   int
	recovered int
	failed    int
	kept      map[string]int
}

// requestRetention asks for a pass. A failure is logged: the next trigger or
// restart asks again, and nothing waits for it.
func (w *Worker) requestRetention(ctx context.Context, trigger string) {
	repository, ok := w.repository.(retentionRepository)
	if !ok {
		return
	}
	if err := repository.RequestArtifactRetention(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("Artifact retention request was not recorded", "event", "artifact_retention_request", "outcome", "failed", "trigger", trigger, "error", err)
	}
}

// errRetentionStepBudget is the cause of a step context whose own budget
// ended. It tells the exhaustion of that budget apart from a cancellation of
// the worker and from a timeout of a single Docker or Mongo call.
var errRetentionStepBudget = errors.New("artifact retention step budget exhausted")

// retentionDeferred defers the pass with backoff. reason names the stage that
// failed; when the step's own budget has ended by then, the reason is
// step_deadline and the stage is logged beside it.
func (w *Worker) retentionDeferred(ctx context.Context, reason string, err error) {
	w.retentionMu.Lock()
	w.retentionFailures++
	delay := min(time.Second*time.Duration(1<<min(w.retentionFailures, 8)), 5*time.Minute)
	w.retentionNotBefore = w.now().Add(delay)
	w.retentionMu.Unlock()
	attrs := []any{"event", "artifact_retention_pass", "outcome", "deferred", "reason_code", reason, "retry_after_ms", delay.Milliseconds()}
	if errors.Is(context.Cause(ctx), errRetentionStepBudget) {
		attrs = []any{"event", "artifact_retention_pass", "outcome", "deferred", "reason_code", "step_deadline", "stage", reason, "retry_after_ms", delay.Milliseconds()}
	}
	if err != nil {
		attrs = append(attrs, "error", err)
	}
	slog.Warn("Artifact retention deferred", attrs...)
}

// RetentionStepBudget bounds one retention step, Engine observations
// included. A budget that expires before the eviction compare-and-set
// forbids a new eviction attempt in that step; the pass is retried with
// backoff. A timeout proves neither an absent image nor a complete root set,
// and it does not prove that an eviction already sent was not applied: such
// an eviction may have been stored without a reply, and its cleanup then
// follows from the stored state.
const RetentionStepBudget = 30 * time.Second

// retainOne performs one bounded retention step: it resolves one interrupted
// eviction of this Engine, decides one owner request, or examines one page
// of candidates and evicts at most one.
func (w *Worker) retainOne(ctx context.Context) (bool, error) {
	repository, ok := w.repository.(retentionRepository)
	if !ok {
		return false, nil
	}
	engine, ok := w.builder.(retentionEngine)
	if !ok {
		return false, nil
	}
	// One step at a time per worker. A busy step is skipped, so the other
	// preparation slots go on with ordinary work instead of waiting.
	if !w.retentionStep.TryLock() {
		return false, nil
	}
	defer w.retentionStep.Unlock()
	if w.retentionOwnershipLost.Load() {
		return false, nil
	}
	w.retentionMu.Lock()
	waiting := w.now().Before(w.retentionNotBefore)
	w.retentionMu.Unlock()
	if waiting {
		return false, nil
	}
	budget := w.retentionStepBudget
	if budget <= 0 {
		budget = RetentionStepBudget
	}
	ctx, cancel := context.WithTimeoutCause(ctx, budget, errRetentionStepBudget)
	defer cancel()
	pass, err := repository.RetentionPass(ctx)
	if err != nil {
		w.retentionDeferred(ctx, "pass_state_unknown", err)
		return false, nil
	}
	if pass.Requested <= pass.Completed {
		return false, nil
	}
	revision, cursor := pass.Requested, pass.Cursor
	if pass.Pass != revision {
		cursor = ""
	}
	// The step starts with a write fenced by live worker ownership. The reads
	// below take time, so ownership is confirmed again before each
	// state-changing retention write (retentionStillOwned).
	if err := repository.AdvanceRetentionPass(ctx, w.id, revision, cursor); err != nil {
		if errors.Is(err, ErrWorkerOwnership) {
			return false, nil
		}
		w.retentionDeferred(ctx, "pass_state_unknown", err)
		return false, nil
	}
	stats := w.retentionStatsFor(revision)
	local, err := engine.engineIdentity(ctx)
	if err != nil {
		w.retentionDeferred(ctx, "engine_unknown", err)
		return false, nil
	}
	// Only an interrupted eviction of this Engine and platform is resolved
	// here; the store does not return one of another Engine, so such a record
	// never hides a later one of this Engine.
	if interrupted, found, err := repository.InterruptedEviction(ctx, local); err != nil {
		w.retentionDeferred(ctx, "roots_unknown", err)
		return false, nil
	} else if found {
		return w.resolveInterrupted(ctx, repository, engine, interrupted, stats), nil
	}
	manual, _ := repository.(manualEvictionRepository)
	if manual != nil {
		requested, found, err := manual.ManualEvictionCandidate(ctx)
		if err != nil {
			w.retentionDeferred(ctx, "roots_unknown", err)
			return false, nil
		}
		if found {
			return w.evictManually(ctx, repository, manual, engine, requested, local), nil
		}
	}
	return w.retainPage(ctx, repository, manual, engine, local, revision, cursor, stats), nil
}

// retainPage examines the page of candidates after cursor and evicts at most
// one. The kept candidates are counted only after the cursor has durably
// moved past them.
func (w *Worker) retainPage(ctx context.Context, repository retentionRepository, manual manualEvictionRepository, engine retentionEngine, local artifact.LocalImage, revision int64, cursor string, stats *retentionStats) bool {
	candidates, err := repository.ArtifactRetentionCandidates(ctx, cursor, retentionPageSize)
	if err != nil {
		w.retentionDeferred(ctx, "roots_unknown", err)
		return false
	}
	// Roots are read after the candidates and their take_seq.
	roots, ok := w.readRetentionRoots(ctx, repository, engine)
	if !ok {
		return false
	}
	now := w.now()
	var kept []Artifact
	defer func() {
		if !w.retentionOwnershipLost.Load() {
			w.recordRetentionHolds(ctx, manual, kept)
		}
	}()
	advanced := func(cursor string) bool {
		if err := repository.AdvanceRetentionPass(ctx, w.id, revision, cursor); err != nil {
			if !errors.Is(err, ErrWorkerOwnership) {
				w.retentionDeferred(ctx, "pass_state_unknown", err)
			}
			return false
		}
		stats.count(kept)
		return true
	}
	for _, candidate := range candidates {
		reason := retentionKeepReason(candidate, roots, local, now)
		if reason == "" {
			if !w.retentionStillOwned(ctx, repository) {
				return false
			}
			evicted, err := repository.EvictArtifact(ctx, candidate, "unreferenced", ArtifactRetentionDelay)
			if err != nil {
				stats.failed++
				w.logEviction(candidate, "unknown", "unreferenced")
				w.retentionDeferred(ctx, "eviction_unknown", err)
				return false
			}
			if evicted {
				stats.examined++
				stats.evicted++
				w.logEviction(candidate, "committed", "unreferenced")
				if advanced(candidate.BuildKey) {
					w.retentionRecovered()
				}
				return true
			}
			reason = "changed"
		}
		cursor = candidate.BuildKey
		candidate.RetentionHold = &RetentionHold{Reason: reason, Generation: candidate.Generation, ObservedAt: now}
		kept = append(kept, candidate)
	}
	if len(candidates) == retentionPageSize {
		if !advanced(cursor) {
			return false
		}
		w.retentionRecovered()
		return true
	}
	if err := repository.CompleteRetentionPass(ctx, w.id, revision); err != nil {
		if !errors.Is(err, ErrWorkerOwnership) {
			w.retentionDeferred(ctx, "pass_state_unknown", err)
		}
		return false
	}
	stats.count(kept)
	w.retentionRecovered()
	w.logRetentionPass(stats)
	return true
}

// count adds the candidates a step kept once the cursor has moved past them.
func (s *retentionStats) count(kept []Artifact) {
	for _, a := range kept {
		s.examined++
		s.kept[a.RetentionHold.Reason]++
	}
}

// resolveInterrupted finishes an eviction whose cleanup completion was lost.
// Only a confirmed absent locator records the release; anything else reopens
// cleanup of the same attempt, an observation that failed included. The
// existing cleanup then owns the record with its bounded budget, so one
// record whose observation keeps failing takes one step and never holds the
// pass; a cleanup that ends blocked is resumed by a Retry. A step whose own
// budget ended cannot write and is retried.
func (w *Worker) resolveInterrupted(ctx context.Context, repository retentionRepository, engine retentionEngine, interrupted Artifact, stats *retentionStats) bool {
	absent, observeErr := engine.AttemptLocatorAbsent(ctx, interrupted)
	if observeErr != nil {
		// A timeout or an unavailable Engine is not proof of absence.
		absent = false
		if ctx.Err() != nil {
			w.retentionDeferred(ctx, "engine_unknown", observeErr)
			return false
		}
	}
	if !w.retentionStillOwned(ctx, repository) {
		return false
	}
	resolved, err := repository.ResolveInterruptedEviction(ctx, interrupted, absent)
	if err != nil {
		w.retentionDeferred(ctx, "pass_state_unknown", err)
		return false
	}
	if resolved {
		stats.recovered++
		outcome := "cleanup_reopened"
		if absent {
			outcome = "removed"
		}
		var attrs []any
		if observeErr != nil {
			attrs = append(attrs, "observation", "unknown", "error", observeErr)
		}
		w.logEviction(interrupted, outcome, "interrupted_eviction", attrs...)
	}
	w.retentionRecovered()
	return true
}

// readRetentionRoots reads every root after the candidates: the durable
// roots, the consumer announcement and containers of the Engine. Any failure
// leaves the roots unknown and defers the pass.
func (w *Worker) readRetentionRoots(ctx context.Context, repository retentionRepository, engine retentionEngine) (RetentionRoots, bool) {
	roots, err := repository.ArtifactRetentionRoots(ctx)
	if errors.Is(err, ErrRetentionTopology) {
		w.retentionDeferred(ctx, "mongo_topology_unsupported", err)
		return RetentionRoots{}, false
	}
	if err != nil {
		w.retentionDeferred(ctx, "roots_unknown", err)
		return RetentionRoots{}, false
	}
	if !roots.ConsumersCurrent {
		w.retentionDeferred(ctx, "consumer_protocol_unknown", nil)
		return RetentionRoots{}, false
	}
	containers, err := engine.ContainerImages(ctx)
	if err != nil {
		w.retentionDeferred(ctx, "engine_unknown", err)
		return RetentionRoots{}, false
	}
	for image := range containers {
		roots.AddImage(image, "container")
	}
	return roots, true
}

// retentionStillOwned is checked after the reads a decision rests on and
// right before a state-changing retention write. It confirms, without
// acquiring anything, that the step budget is not spent, that the heartbeat
// has not observed a loss and that the worker state still names this live
// worker. It is a separate read: the artifact compare-and-set that follows
// does not include it, so a takeover in between is not excluded. Consumers
// stay safe regardless, through root, confirmation and take_seq.
func (w *Worker) retentionStillOwned(ctx context.Context, repository retentionRepository) bool {
	if err := ctx.Err(); err != nil {
		w.retentionDeferred(ctx, "pass_state_unknown", err)
		return false
	}
	if w.retentionOwnershipLost.Load() {
		return false
	}
	owned, err := repository.RetentionOwnershipCurrent(ctx, w.id)
	if err != nil {
		w.retentionDeferred(ctx, "pass_state_unknown", err)
		return false
	}
	return owned
}

// retentionKeepReason returns why a ready candidate stays, or "" when only
// the eviction compare-and-set decides.
func retentionKeepReason(a Artifact, roots RetentionRoots, local artifact.LocalImage, now time.Time) string {
	if reason := retentionHoldReason(a, roots, local); reason != "" {
		return reason
	}
	if now.Sub(a.UpdatedAt) < ArtifactRetentionDelay || a.TakenAt != nil && now.Sub(*a.TakenAt) < ArtifactRetentionDelay {
		return "recent"
	}
	return ""
}

// retentionHoldReason is every reason to keep a candidate except the delay
// against churn: a root, an operation, another Engine or no owned attempt.
func retentionHoldReason(a Artifact, roots RetentionRoots, local artifact.LocalImage) string {
	switch {
	case a.Attempt == nil || a.Attempt.Candidate == nil || a.LocalImage.Validate() != nil:
		// Without an owned attempt V1 has no tag of its own to remove.
		return "no_attempt"
	case a.Attempt.EngineID != local.EngineID || a.LocalImage.EngineID != local.EngineID || a.Platform != local.Platform:
		return "other_engine"
	case a.CleanupPending || a.VerificationRequested || a.CapabilityRetryPending:
		return "operation"
	}
	if reason, held := roots.Holds(a); held {
		return reason
	}
	return ""
}

// evictManually decides one owner request. The request read is the candidate
// read with its take_seq; every root is read after it, ownership is confirmed
// right before the compare-and-set, and only the delay against churn is
// skipped. A held or changed candidate records the decision; an unknown root
// or Engine leaves the request pending for a later step.
func (w *Worker) evictManually(ctx context.Context, repository retentionRepository, manual manualEvictionRepository, engine retentionEngine, a Artifact, local artifact.LocalImage) bool {
	roots, ok := w.readRetentionRoots(ctx, repository, engine)
	if !ok {
		return false
	}
	if !w.retentionStillOwned(ctx, repository) {
		return false
	}
	if reason := retentionHoldReason(a, roots, local); reason != "" {
		if _, err := manual.DecideManualEviction(ctx, a, ManualEvictionHeld, reason); err != nil {
			w.retentionDeferred(ctx, "pass_state_unknown", err)
			return false
		}
		w.logManualDecision(a, ManualEvictionHeld, reason)
		w.retentionRecovered()
		return true
	}
	evicted, err := repository.EvictArtifact(ctx, a, "manual", 0)
	if err != nil {
		w.logEviction(a, "unknown", "manual")
		w.retentionDeferred(ctx, "eviction_unknown", err)
		return false
	}
	if evicted {
		w.logEviction(a, "committed", "manual")
	} else {
		// A consumer confirmed it, an operation started or the generation
		// changed since the request was read.
		if _, err := manual.DecideManualEviction(ctx, a, ManualEvictionChanged, "changed"); err != nil {
			w.retentionDeferred(ctx, "pass_state_unknown", err)
			return false
		}
		w.logManualDecision(a, ManualEvictionChanged, "changed")
	}
	w.retentionRecovered()
	return true
}

// logManualDecision logs an owner request the collector did not execute.
func (w *Worker) logManualDecision(a Artifact, state, reason string) {
	slog.Info("Manual image removal kept the image", "event", "artifact_manual_eviction", "outcome", state, "reason_code", reason, "worker_id", w.id, "artifact_key", diagnostics.ID(a.BuildKey), "artifact_generation", a.Generation, "image_id", diagnostics.ID(a.LocalImage.ImageID))
}

// recordRetentionHolds stores why a pass kept its candidates, for the owner's
// view. It is best effort: a failure only leaves an older reason visible.
func (w *Worker) recordRetentionHolds(ctx context.Context, manual manualEvictionRepository, kept []Artifact) {
	if manual == nil || len(kept) == 0 || ctx.Err() != nil {
		return
	}
	if err := manual.RecordRetentionHolds(ctx, kept); err != nil && ctx.Err() == nil {
		slog.Warn("Artifact retention reasons were not recorded", "event", "artifact_retention_hold", "outcome", "failed", "error", err)
	}
}

func (w *Worker) retentionStatsFor(revision int64) *retentionStats {
	w.retentionMu.Lock()
	defer w.retentionMu.Unlock()
	if w.retentionStats == nil || w.retentionStats.revision != revision {
		w.retentionStats = &retentionStats{revision: revision, started: w.now(), kept: map[string]int{}}
	}
	return w.retentionStats
}

func (w *Worker) retentionRecovered() {
	w.retentionMu.Lock()
	w.retentionFailures = 0
	w.retentionMu.Unlock()
}

func (w *Worker) logRetentionPass(stats *retentionStats) {
	kept := 0
	attrs := []any{"event", "artifact_retention_pass", "outcome", "completed", "worker_id", w.id, "retention_revision", stats.revision, "duration_ms", w.now().Sub(stats.started).Milliseconds(), "examined", stats.examined, "evicted", stats.evicted, "recovered", stats.recovered, "failed", stats.failed}
	for _, reason := range slices.Sorted(maps.Keys(stats.kept)) {
		kept += stats.kept[reason]
		attrs = append(attrs, "kept_"+reason, stats.kept[reason])
	}
	attrs = append(attrs, "kept", kept)
	slog.Info("Artifact retention pass completed", attrs...)
}

// logEviction logs one step of a release: committed (the eviction
// compare-and-set applied), unknown (its outcome is unknown, so it is never
// counted as a removal), removed (the cleanup or an observation confirmed the
// tag gone) or cleanup_reopened.
func (w *Worker) logEviction(a Artifact, outcome, reason string, extra ...any) {
	attrs := []any{"event", "artifact_eviction", "outcome", outcome, "reason_code", reason, "worker_id", w.id, "artifact_key", diagnostics.ID(a.BuildKey), "artifact_kind", diagnostics.ID(first(a.Kind, "tool")), "tool", diagnostics.ID(a.Tool), "version", diagnostics.ID(a.Version), "artifact_generation", a.Generation, "base_image", diagnostics.ID(a.BaseImage), "image_id", diagnostics.ID(a.LocalImage.ImageID)}
	if a.Attempt != nil {
		attrs = append(attrs, "materialization_attempt_id", diagnostics.ID(a.Attempt.ID))
	}
	slog.Info("Artifact image released", append(attrs, extra...)...)
}
