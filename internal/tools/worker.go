package tools

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
	runtimeagent "github.com/koltsovdev/pandbox/runtime-agent"
	"golang.org/x/mod/semver"
)

//go:embed codex_capability_probe_runner.mjs
var codexCapabilityProbeRunner []byte

// The generated build and archive-based reprobe use precisely this entrypoint.
const codexCapabilityShellRunner = `run_probe() { node codex_capability_probe_runner.mjs "$PANDBOX_PROBE_STAGE" "$PANDBOX_PROBE_IDENTITY" "$@"; };`

//go:embed codex_auth_consumer_probe.mjs
var codexAuthConsumerProbe []byte

//go:embed codex_auth_probe_result.mjs
var codexAuthProbeResult []byte

//go:embed codex_auth_tui_probe.mjs
var codexAuthTUIProbe []byte

//go:embed codex_auth_appserver_probe.mjs
var codexAuthAppServerProbe []byte

//go:embed codex_auth_owner_probe.mjs
var codexAuthOwnerProbe []byte

type WorkerRepository interface {
	PublishCoreMetadata(context.Context, string, []Release) error
	ClaimArtifact(context.Context, string, time.Duration) (Artifact, bool, error)
	AdvanceArtifact(context.Context, string, string, int64, string, string) (bool, error)
	FreezeArtifactBuildInput(context.Context, string, string, int64, []byte, string) (Artifact, bool, error)
	CompleteArtifact(context.Context, string, string, int64, string, string) (bool, error)
	FailArtifact(context.Context, string, string, int64, string) (bool, error)
	EnsureArtifact(context.Context, Artifact, int) (Artifact, bool, error)
}

type WorkerControlRepository interface {
	WorkerState(context.Context) (WorkerState, error)
	RecordWorkerState(context.Context, WorkerState) error
	SetReconcileTargets(context.Context, string, int64, []string, time.Time) error
	CompleteReconcile(context.Context, string, int64, []string, time.Time) error
	CatalogState(context.Context, string, ServiceConfig) (CatalogState, error)
	Release(context.Context, string, string) (Release, error)
	Artifact(context.Context, string) (Artifact, error)
}

type workerHeartbeatRepository interface {
	TouchWorkerHeartbeat(context.Context, string, string, time.Time) error
}

type ArtifactRetryRepository interface {
	RetryArtifact(context.Context, string, int64, string, int) (Artifact, error)
}

type ReleaseProvider interface {
	Tool() string
	Discover(context.Context) ([]Release, string, error)
}

type ArtifactBuilder interface {
	Build(context.Context, Artifact) (image, evidence string, err error)
}

type artifactCapabilityReprober interface {
	ReprobeCapabilities(context.Context, Artifact) (evidence string, err error)
}

type artifactCapabilityRetryRepository interface {
	ClaimArtifactCapabilityRetry(context.Context, string, time.Duration) (Artifact, bool, error)
	CompleteArtifactCapabilityRetry(context.Context, string, string, int64, string, time.Duration) (bool, error)
	DeferArtifactCapabilityRetry(context.Context, string, string, int64, time.Duration, string) (bool, error)
}

type BuilderPreflight interface {
	Preflight(context.Context) error
}

type ArtifactVerifier interface {
	VerifyArtifact(context.Context, Artifact) error
}

type ClassifiedError struct {
	Class   FailureClass
	Code    string
	Stage   string
	Message string
	Details string
	Err     error
}

func (e *ClassifiedError) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}
func (e *ClassifiedError) Unwrap() error { return e.Err }

type ArtifactInputPreparer interface {
	PrepareBuildInput(context.Context, Artifact) ([]byte, error)
}

type artifactCleanupRepository interface {
	ArtifactCleanupCandidate(context.Context) (Artifact, bool, error)
	DeferArtifactCleanup(context.Context, string, int64, int64, time.Duration, string) (bool, error)
	CompleteArtifactCleanup(context.Context, string, int64) (bool, error)
	// BlockArtifactCleanup ends retries after ArtifactCleanupMaxAttempts. It is
	// fenced by generation and the observed attempt count like Defer.
	BlockArtifactCleanup(context.Context, Artifact, string) (bool, error)
}

// ArtifactCleanupMaxAttempts bounds resource cleanup of one failed artifact.
const ArtifactCleanupMaxAttempts = 8

type artifactResourceCleaner interface {
	CleanupArtifactResources(context.Context, Artifact) error
}

type WorkerConfig struct {
	RefreshEvery        time.Duration
	PollEvery           time.Duration
	Lease               time.Duration
	BuildTimeout        time.Duration
	MaxQueued           int
	DiscoveryTimeout    time.Duration
	Service             ServiceConfig
	OperationalIdentity string
	EnvironmentProbe    func(context.Context, environment.ProbeRequest) (environment.ProbeResult, error)
	Mise                interface {
		Registry(context.Context) ([]MiseRegistryEntry, error)
		Versions(context.Context, MiseRegistryEntry) (MiseVersionSnapshot, error)
		FreezeInput(context.Context, []environment.Tool, string) (MiseFrozenInput, error)
	}
	ServiceImages interface {
		Materialize(context.Context, environment.Service, string) error
	}
	Browser interface {
		FreezeRecord(context.Context, environment.BrowserChoice, ComponentRelease) (environment.BrowserChoice, []byte, []byte, error)
	}
	// Storage measures where the installation's disk space goes; nil
	// disables measurements.
	Storage              StorageCollector
	Statistics           StatisticsProbes
	StorageStabilization time.Duration
}

type Worker struct {
	diagnosticsWindow        diagnostics.Window
	repository               WorkerRepository
	providers                []ReleaseProvider
	builder                  ArtifactBuilder
	config                   WorkerConfig
	id                       string
	now                      func() time.Time
	configurationFingerprint string
	selectionMu              sync.Mutex
	observationMu            sync.Mutex
	cleanupMu                sync.Mutex
	reconcileMu              sync.Mutex
	// schedulingTurn numbers the preparation turns of this worker; see
	// BuildOne for the order it gives each turn.
	schedulingTurn              uint64
	catalogSourceCursor         int
	builderObservation          *WorkerCondition
	materializerObservation     *WorkerCondition
	materializerImage           string
	materializerWriteVerifiedAt time.Time
	canarySweepPending          bool

	// retentionStep admits one retention step per worker; a busy step is
	// skipped, never waited for. Pass statistics are touched only inside it.
	retentionStep          sync.Mutex
	retentionStepBudget    time.Duration
	retentionMu            sync.Mutex
	retentionFailures      int
	retentionNotBefore     time.Time
	retentionStats         *retentionStats
	retentionOwnershipLost atomic.Bool
	warmConfirmed          map[string]bool
}

func NewWorker(repository WorkerRepository, providers []ReleaseProvider, builder ArtifactBuilder, config WorkerConfig) (*Worker, error) {
	if repository == nil || builder == nil || (len(providers) == 0 && config.Mise == nil) {
		return nil, errors.New("tool worker dependencies are required")
	}
	if config.RefreshEvery <= 0 {
		config.RefreshEvery = time.Hour
	}
	if config.PollEvery <= 0 {
		config.PollEvery = time.Second
	}
	if config.Lease <= 0 {
		config.Lease = 5 * time.Minute
	}
	if config.BuildTimeout <= 0 {
		config.BuildTimeout = 20 * time.Minute
	}
	if config.Lease <= config.BuildTimeout {
		config.Lease = config.BuildTimeout + time.Minute
	}
	if config.MaxQueued <= 0 {
		config.MaxQueued = 64
	}
	if config.DiscoveryTimeout <= 0 {
		config.DiscoveryTimeout = 2 * time.Minute
	}
	if config.Service.RecipeRevision == "" {
		config.Service.RecipeRevision = CurrentRecipeRevision
	}
	if !supportedRecipeRevision(config.Service.RecipeRevision) {
		return nil, fmt.Errorf("unsupported tool recipe revision %q", config.Service.RecipeRevision)
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(idBytes)
	sourceIdentity, _ := json.Marshal(config.Service.CatalogSources)
	fingerprint := sha256Hex([]byte(strings.Join([]string{config.Service.BaseImage, config.Service.Platform, config.Service.RecipeRevision, config.OperationalIdentity, string(sourceIdentity)}, "\x00")))
	return &Worker{repository: repository, providers: providers, builder: builder, config: config, id: id, now: time.Now, configurationFingerprint: fingerprint}, nil
}

func (w *Worker) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A start, including the one after a deploy or an interrupted pass, asks
	// for a retention pass. The request is a write, never a wait.
	w.requestRetention(ctx, "worker_start")
	var loops sync.WaitGroup
	loops.Add(4)
	if w.config.Statistics != nil {
		loops.Go(func() { w.runFilesystemStatistics(ctx) })
	}
	go func() {
		defer loops.Done()
		w.runStorageLoop(ctx)
	}()
	go func() {
		defer loops.Done()
		w.runHeartbeatLoop(ctx)
	}()
	go func() {
		defer loops.Done()
		w.runRefreshLoop(ctx)
	}()
	go func() {
		defer loops.Done()
		w.runBuildLoop(ctx)
	}()
	<-ctx.Done()
	loops.Wait()
	return ctx.Err()
}

func (w *Worker) runHeartbeatLoop(ctx context.Context) {
	repository, ok := w.repository.(workerHeartbeatRepository)
	if !ok {
		return
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		err := repository.TouchWorkerHeartbeat(ctx, w.id, w.configurationFingerprint, w.now().UTC())
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("tool worker heartbeat failed", "error", err)
		}
		// Retention is destructive: it stops while ownership is lost and
		// resumes only after the heartbeat proves it again.
		if errors.Is(err, ErrWorkerOwnership) {
			w.retentionOwnershipLost.Store(true)
		} else if err == nil {
			w.retentionOwnershipLost.Store(false)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) runRefreshLoop(ctx context.Context) { w.runComponentRefreshLoop(ctx) }

func (w *Worker) runBuildLoop(ctx context.Context) {
	poll := time.NewTicker(w.config.PollEvery)
	defer poll.Stop()
	var jobs sync.WaitGroup
	done := make(chan struct{}, PreparationConcurrency)
	active := 0
	defer jobs.Wait()
	for {
		limit := PreparationConcurrency
		if repository, ok := w.repository.(PreparationWorkerRepository); ok {
			if err := repository.ObservePreparationCapacity(ctx); err != nil {
				limit = 0
				if ctx.Err() == nil {
					slog.Warn("Preparation worker observation failed", "error", err)
				}
			}
		}
		// Each task independently acquires an installation-wide durable slot before
		// claiming work. The local bound limits idle goroutines, not global admission.
		for active < limit {
			active++
			jobs.Add(1)
			go func() {
				defer jobs.Done()
				_ = w.BuildOne(ctx)
				done <- struct{}{}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			active--
			// Empty queues must not spin. New work is polled at the
			// configured cadence, while long builds cannot block heartbeat/refresh.
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
			}
		case <-poll.C:
		}
	}
}

func (w *Worker) preflight(ctx context.Context) error {
	if preflight, ok := w.builder.(BuilderPreflight); ok {
		return preflight.Preflight(ctx)
	}
	return nil
}

func (w *Worker) Refresh(ctx context.Context) error {
	if w.config.Mise == nil {
		return errors.New("mise registry adapter unavailable")
	}
	repository, ok := w.repository.(interface {
		PublishMiseRegistry(context.Context, []MiseRegistryEntry, time.Time) error
		ComponentCatalogRepository
	})
	if !ok {
		return errors.New("component repository unavailable")
	}
	entries, err := w.config.Mise.Registry(ctx)
	if err != nil {
		return err
	}
	if err := repository.PublishMiseRegistry(ctx, entries, w.now().UTC()); err != nil {
		return err
	}
	for _, id := range []string{"codex", "gitlab-cli", "github-cli"} {
		if _, err := repository.RequestComponentCatalog(ctx, w.config.Service.ComponentKey("tools", id), CatalogRequest{Action: "ensure"}, w.now().UTC()); err != nil {
			return err
		}
	}
	return nil
}

func (w *Worker) completeRequestedReconcile(ctx context.Context) error {
	if !w.reconcileMu.TryLock() {
		return nil
	}
	defer w.reconcileMu.Unlock()
	repository, ok := w.repository.(WorkerControlRepository)
	if !ok {
		return nil
	}
	state, err := repository.WorkerState(ctx)
	if err != nil || state.RequestedRevision <= state.CompletedRevision {
		return err
	}
	targets := make([]string, 0, len(w.providers))
	for _, provider := range w.providers {
		catalog, catalogErr := repository.CatalogState(ctx, provider.Tool(), w.config.Service)
		if catalogErr != nil || catalog.LatestVersion == "" {
			return catalogErr
		}
		if !w.now().Before(catalog.ValidUntil) {
			return ErrCatalogPending
		}
		release, releaseErr := repository.Release(ctx, provider.Tool(), catalog.LatestVersion)
		if releaseErr != nil {
			return releaseErr
		}
		targets = append(targets, BuildKey(release, w.config.Service))
	}
	if err := repository.SetReconcileTargets(ctx, w.id, state.RequestedRevision, targets, w.now().UTC()); err != nil {
		return err
	}
	// The targets are stored roots now. A target that is already ready is
	// confirmed, so a collector that read it before the targets cannot evict it.
	var errs []error
	for _, key := range targets {
		errs = append(errs, w.confirmRoot(ctx, key))
	}
	return errors.Join(errs...)
}

// Only a currently published canonical catalog admits derived warm artifacts.
// Insert-only release metadata may be replayed before the fenced catalog CAS;
// it cannot change recommendations, outcomes, deadlines or admission authority.
func (w *Worker) reconcileCoreArtifacts(ctx context.Context) error {
	if !w.reconcileMu.TryLock() {
		return nil
	}
	defer w.reconcileMu.Unlock()
	if _, ok := w.repository.(WorkerControlRepository); !ok {
		return nil
	}
	bounded, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	warm, warmErr := w.warmArtifacts(bounded, false)
	errs := []error{warmErr}
	current := map[string]bool{}
	if retire, ok := w.repository.(interface {
		RetireSupersededWarmArtifacts(context.Context, []Artifact) error
	}); ok && warmErr == nil && len(warm) > 0 {
		errs = append(errs, retire.RetireSupersededWarmArtifacts(bounded, warm))
	}
	for _, artifact := range warm {
		current[artifact.BuildKey] = true
		stored, _, err := w.repository.EnsureArtifact(bounded, artifact, w.config.MaxQueued)
		if err != nil {
			if !errors.Is(err, ErrPreparationCapacity) {
				errs = append(errs, err)
			}
			continue
		}
		// A key that newly entered the warm set is a new root: confirm a
		// ready artifact once, so a collector that read it earlier fails.
		if stored.Status == ArtifactReady && !w.warmWasConfirmed(artifact.BuildKey) {
			if err := w.confirmRoot(bounded, artifact.BuildKey); err != nil {
				errs = append(errs, err)
				continue
			}
			w.markWarmConfirmed(artifact.BuildKey)
		}
	}
	w.retainWarmConfirmed(current)
	return errors.Join(errs...)
}

func (w *Worker) warmWasConfirmed(key string) bool {
	w.retentionMu.Lock()
	defer w.retentionMu.Unlock()
	return w.warmConfirmed[key]
}

func (w *Worker) markWarmConfirmed(key string) {
	w.retentionMu.Lock()
	defer w.retentionMu.Unlock()
	if w.warmConfirmed == nil {
		w.warmConfirmed = map[string]bool{}
	}
	w.warmConfirmed[key] = true
}

// retainWarmConfirmed forgets keys that left the warm set, so a key that
// returns is confirmed again.
func (w *Worker) retainWarmConfirmed(current map[string]bool) {
	w.retentionMu.Lock()
	defer w.retentionMu.Unlock()
	for key := range w.warmConfirmed {
		if !current[key] {
			delete(w.warmConfirmed, key)
		}
	}
}

func (w *Worker) BuildOne(ctx context.Context) (resultErr error) {
	ctx = preparetrace.Begin(ctx, "build_one", "")
	preparetrace.Stage(ctx, "claiming")
	ctx, release, acquired, err := w.acquirePreparation(ctx)
	if err != nil || !acquired {
		return err
	}
	defer release()
	lease := w.config.Lease
	if lease <= time.Second {
		lease = 21 * time.Minute
	}
	ctx, stop := context.WithTimeout(ctx, lease-time.Second)
	defer stop()
	recoveryKey, _ := PreparationRecoveryTarget(ctx)
	recovering := recoveryKey != ""
	if recovering {
		preparetrace.Reason(ctx, "recovery")
		if reader, ok := w.repository.(interface {
			Artifact(context.Context, string) (Artifact, error)
		}); ok {
			a, err := reader.Artifact(ctx, recoveryKey)
			if err != nil {
				return err
			}
			if a.Status == ArtifactFailed {
				return w.cleanupRecoveredArtifact(ctx, a)
			}
		}
	}
	// Side turns and claim turns alternate. A claim turn claims queued
	// preparation first, so side work never takes two consecutive turns while
	// preparation is queued. A side turn gives one kind of side work the first
	// try in rotation (sideWork), so a pending retention pass gets its step
	// within a bounded number of turns however much other work stays queued.
	// Either turn passes to the other work when its own has none. A recovery
	// turn belongs to its build key and takes no turn number.
	turn := uint64(0)
	if !recovering {
		w.selectionMu.Lock()
		turn = w.schedulingTurn
		w.schedulingTurn++
		w.selectionMu.Unlock()
	}
	claimTurn := turn%2 == 1
	operation := w.artifactOperation("artifact_claim", Artifact{})
	var maintenanceErr error
	defer func() { resultErr = errors.Join(maintenanceErr, operation.complete(ctx, resultErr)) }()
	side := func() (bool, error) {
		consumed, err := w.sideWork(ctx, turn, claimTurn, &maintenanceErr)
		if consumed {
			operation = nil
		}
		return consumed, err
	}
	if !recovering && !claimTurn {
		if consumed, err := side(); consumed {
			return err
		}
	}
	artifact, ok, err := w.repository.ClaimArtifact(ctx, w.id, w.config.Lease)
	if err != nil {
		if !recovering {
			preparetrace.Reason(ctx, "claim_error")
		}
		return err
	}
	if !ok {
		if !recovering {
			preparetrace.Reason(ctx, "empty_queue")
		}
		if !recovering && claimTurn {
			if consumed, err := side(); consumed {
				return err
			}
		}
		if !recovering {
			return w.finishPreparationReconcile(ctx)
		}
		return nil
	}
	preparetrace.Target(ctx, artifact.BuildKey, artifact.Generation)
	if !recovering {
		preparetrace.Reason(ctx, "claim")
	}
	if err := w.preparationStage(ctx, artifact, "build", "claimed"); err != nil {
		return err
	}
	operation = w.artifactOperation("dependency_check", artifact)
	progress := func(stage string) error {
		if err := w.preparationStage(ctx, artifact, "build", stage); err != nil {
			return err
		}
		observation, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		applied, err := w.repository.AdvanceArtifact(observation, artifact.BuildKey, w.id, artifact.Generation, ArtifactBuilding, stage)
		if err != nil {
			slog.Warn("artifact progress observation could not be recorded", "stage", stage, "error", err)
			return nil
		}
		if !applied {
			return errors.New("artifact progress claim was lost")
		}
		return nil
	}
	resuming := artifact.Attempt.ResumesWithoutNewSolve()
	if !resuming {
		if err := progress("dependency_check"); err != nil {
			return err
		}
	}
	execution, hasBudget := w.repository.(artifactExecutionRepository)
	if hasBudget && (!w.now().Before(artifact.CycleDeadline) || !resuming && artifact.ExecutionAttempts >= ArtifactMaxAttempts) {
		failure := &ClassifiedError{Class: FailureConfiguration, Code: "artifact_retry_exhausted", Stage: artifact.Stage, Message: "Environment preparation stopped after its retry budget was exhausted."}
		_, err := w.failArtifact(ctx, artifact, failure)
		return errors.Join(failure, err)
	}
	var readinessErr error
	if !resuming {
		readinessCtx := ctx
		stopReadiness := func() {}
		if hasBudget {
			readinessCtx, stopReadiness = context.WithTimeout(ctx, artifact.CycleDeadline.Sub(w.now()))
		}
		readinessCtx = context.WithValue(readinessCtx, materializerRetryKey{}, artifact.RetryReceipt)
		readinessErr = w.builderMaterializerReady(readinessCtx)
		stopReadiness()
	}
	if readinessErr != nil {
		var storeErr error
		var deferred bool
		if hasBudget {
			deferred, storeErr = execution.DeferArtifactDependency(ctx, artifact, classifyFailure(readinessErr, "dependency_check", artifact), w.now().UTC())
			if !deferred && storeErr == nil {
				storeErr = &ClassifiedError{Class: FailureInfrastructure, Code: "artifact_dependency_claim_lost",
					Stage: "dependency_check", Message: "The builder lost the dependency retry claim."}
			}
		}
		var blocked *blockedDependency
		if deferred && storeErr == nil && errors.As(readinessErr, &blocked) {
			// The shared dependency observer already logs state changes. Do
			// not log every artifact's fresh or cached view of the same block.
			operation = nil
		}
		return errors.Join(readinessErr, w.artifactOperation("persist_dependency_retry", artifact).failure(storeErr))
	}
	if hasBudget && !w.now().Before(artifact.CycleDeadline) {
		failure := &ClassifiedError{Class: FailureConfiguration, Code: "artifact_retry_exhausted", Stage: "dependency_check", Message: "Environment preparation stopped after its retry budget was exhausted."}
		_, storeErr := w.failArtifact(ctx, artifact, failure)
		return errors.Join(failure, storeErr)
	}
	operation = w.artifactOperation("execution_reservation", artifact)
	if hasBudget && !resuming {
		var started bool
		artifact, started, err = execution.StartArtifactExecution(ctx, artifact, w.now().UTC())
		if err != nil || !started {
			return errors.Join(err, errors.New("artifact execution claim was lost"))
		}
	}
	timeout := w.config.BuildTimeout
	if hasBudget {
		if remaining := artifact.CycleDeadline.Sub(w.now()); remaining < timeout {
			timeout = remaining
		}
	}
	buildCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	buildCtx = context.WithValue(buildCtx, progressContextKey{}, buildProgressSink(func(stage string) error {
		if err := w.preparationStage(buildCtx, artifact, "build", stage); err != nil {
			cancel()
			return err
		}
		observation, cancelObservation := context.WithTimeout(buildCtx, 2*time.Second)
		defer cancelObservation()
		applied, err := w.repository.AdvanceArtifact(observation, artifact.BuildKey, w.id, artifact.Generation, ArtifactBuilding, stage)
		if err != nil {
			// Telemetry is optional. An unavailable progress write cannot turn an
			// otherwise successful push into a second expensive execution.
			slog.Warn("artifact progress observation could not be recorded", "build_key", artifact.BuildKey, "stage", stage, "error", err)
			return nil
		}
		if !applied {
			cancel()
			return errors.New("artifact stage claim was lost")
		}
		return nil
	}))
	stage := "freezing_inputs"
	if resuming {
		stage = "materializing"
	}
	operation = w.artifactOperation(stage, artifact)
	if err := reportBuildProgress(buildCtx, stage); err != nil {
		return err
	}
	if preparer, ok := w.builder.(ArtifactInputPreparer); ok && !resuming && artifact.Tool == "codex" && len(artifact.BuildInput) == 0 {
		input, inputErr := preparer.PrepareBuildInput(buildCtx, artifact)
		if inputErr != nil {
			_, err = w.failArtifact(ctx, artifact, inputErr)
			return errors.Join(inputErr, err)
		}
		digest := sha256Hex(input)
		var frozen bool
		artifact, frozen, err = w.repository.FreezeArtifactBuildInput(ctx, artifact.BuildKey, w.id, artifact.Generation, input, digest)
		if err != nil || !frozen {
			return errors.Join(err, errors.New("artifact lease was lost before build input was frozen"))
		}
	}
	operation = w.artifactOperation("materialization_prepare", artifact)
	_, localBuilder := w.builder.(localEngineInspector)
	if repository, ok := w.repository.(artifactMaterializationRepository); ok && localBuilder {
		builder := w.builder.(localEngineInspector)
		prepared, prepareErr := prepareMaterializationAttempt(buildCtx, builder, artifact)
		if prepareErr != nil {
			return prepareErr
		}
		if artifact.Attempt == nil || artifact.Attempt.ID != prepared.ID {
			saved, saveErr := repository.SaveArtifactMaterialization(buildCtx, artifact, prepared)
			if saveErr != nil || !saved {
				return errors.Join(saveErr, errors.New("materialization intent was not confirmed"))
			}
			artifact.Attempt = prepared
		}

		buildCtx = context.WithValue(buildCtx, materializationSinkKey{}, materializationSink(func(attempt *MaterializationAttempt) error {
			saved, err := repository.SaveArtifactMaterialization(buildCtx, artifact, attempt)
			if err != nil {
				return err
			}
			if !saved {
				return errors.New("materialization fence was lost")
			}
			return nil
		}))
	}
	operation = w.artifactOperation("build", artifact)
	image, evidence, buildErr := w.builder.Build(buildCtx, artifact)
	if buildErr != nil {
		var pending *materializationPending
		if repository, ok := w.repository.(materializationRecoveryRepository); ok && resuming &&
			errors.As(buildErr, &pending) && w.now().Before(artifact.CycleDeadline) {
			applied, err := repository.DeferArtifactMaterialization(ctx, artifact, pending.drained, w.now().UTC())
			if err != nil || !applied {
				return errors.Join(err, errors.New("artifact materialization recovery claim was lost"))
			}
			return nil
		}
		var failure *ClassifiedError
		if errors.As(buildErr, &failure) && localMaterializerFailure(failure.Code) {
			w.observationMu.Lock()
			previous := w.materializerObservation
			w.materializerObservation = w.dependencyCondition(buildErr, probeArtifact, w.now().UTC(), time.Since(operation.started))
			w.observeDependency(ctx, materializerProbe, previous, w.materializerObservation)
			w.recordObservations(ctx, nil, nil, w.materializerObservation)
			w.observationMu.Unlock()
		}
		_, err = w.failArtifact(ctx, artifact, buildErr)
		return errors.Join(buildErr, err)
	}
	operation = w.artifactOperation("verify_result", artifact)
	if err := validateBuildResult(artifact, image, evidence); err != nil {
		_, failErr := w.failArtifact(ctx, artifact, &ClassifiedError{Class: FailureIntegrity, Code: "build_evidence_mismatch", Stage: "verify", Message: "tool image verification failed", Err: err})
		return errors.Join(err, failErr)
	}
	if hasBudget && !w.now().Before(artifact.CycleDeadline) {
		failure := &ClassifiedError{Class: FailureConfiguration, Code: "artifact_retry_exhausted", Stage: "verifying", Message: "Environment preparation stopped after its retry budget was exhausted."}
		_, err := w.failArtifact(ctx, artifact, failure)
		return errors.Join(failure, err)
	}
	operation = w.artifactOperation("publish", artifact)
	committed, err := w.repository.CompleteArtifact(ctx, artifact.BuildKey, w.id, artifact.Generation, image, evidence)
	if err == nil && committed {
		// A new generation may leave an earlier one without roots.
		defer w.requestRetention(context.WithoutCancel(ctx), "generation_ready")
	}
	if err != nil {
		return err
	}
	if !committed {
		return errors.New("artifact lease was lost before publication")
	}
	return nil
}

// sideWorkKinds is the number of kinds of side work a turn rotates over:
// capability retry, verification, cleanup and retention.
const sideWorkKinds = 4

// sideWork runs the side work of one turn. The kind whose rotation the turn
// is goes first; a kind without work passes to the next one in rotation
// order, until one consumes the turn. The rotation advances once per pair of
// turns, so every kind, retention included, gets the first try on at least
// one of every 2*sideWorkKinds consecutive turns of a worker, whatever the
// other kinds and the preparation queue hold. A capability retry or
// verification consumes the turn when it handled work or failed. A cleanup or
// retention failure does not: it is added to failed and the turn goes on, so a
// failing collector never displaces other work. Revalidation runs only on side
// turns, never on a claim turn that found no queued preparation, so a failing
// verification takes at most every other turn.
func (w *Worker) sideWork(ctx context.Context, turn uint64, claimTurn bool, failed *error) (bool, error) {
	start := (turn / 2) % sideWorkKinds
	for offset := range uint64(sideWorkKinds) {
		switch (start + offset) % sideWorkKinds {
		case 0:
			repository, ok := w.repository.(artifactCapabilityRetryRepository)
			reprober, reprobes := w.builder.(artifactCapabilityReprober)
			if !ok || !reprobes {
				continue
			}
			if handled, err := w.retryCapabilities(ctx, repository, reprober); handled || err != nil {
				preparetrace.Reason(ctx, "verification")
				return true, err
			}
		case 1:
			if claimTurn {
				continue
			}
			if handled, err := w.verifyRequestedArtifact(ctx); handled || err != nil {
				preparetrace.Reason(ctx, "verification")
				return true, err
			}
		case 2:
			if !claimTurn && w.sweepCanarySideTurn(ctx) {
				preparetrace.Reason(ctx, "canary_sweep")
				return true, nil
			}
			handled, err := w.cleanupOne(ctx)
			*failed = errors.Join(*failed, err)
			if handled && err == nil {
				preparetrace.Reason(ctx, "recovery")
				return true, nil
			}
		case 3:
			handled, err := w.retainOne(ctx)
			*failed = errors.Join(*failed, err)
			if handled && err == nil {
				preparetrace.Reason(ctx, "retention")
				return true, nil
			}
		}
	}
	return false, nil
}

func (w *Worker) retryCapabilities(ctx context.Context, repository artifactCapabilityRetryRepository, reprober artifactCapabilityReprober) (handled bool, resultErr error) {
	operation := w.artifactOperation("capability_claim", Artifact{})
	defer func() { resultErr = operation.complete(ctx, resultErr) }()
	artifact, ok, err := repository.ClaimArtifactCapabilityRetry(ctx, w.id, w.config.Lease)
	if err != nil || !ok {
		return false, err
	}
	if err := w.preparationStage(ctx, artifact, "capability", "verifying"); err != nil {
		return true, err
	}
	operation = w.artifactOperation("capability_probe", artifact)
	probeCtx, cancel := context.WithTimeout(ctx, w.config.BuildTimeout)
	defer cancel()
	evidence, probeErr := reprober.ReprobeCapabilities(probeCtx, artifact)
	if probeErr != nil {
		if handoff, ok := repository.(interface {
			RequestArtifactVerificationFromCapabilityRetry(context.Context, Artifact) (bool, error)
		}); ok && probeCtx.Err() == nil && artifactImageMissing(probeErr) {
			applied, err := handoff.RequestArtifactVerificationFromCapabilityRetry(ctx, artifact)
			if !applied && err == nil {
				err = errors.New("artifact capability retry lease was lost before verification handoff")
			}
			return true, errors.Join(probeErr, w.artifactOperation("capability_verification_handoff", artifact).failure(err))
		}
		delay := capabilityRetryDelay(artifact.CapabilityRetryAttempts + 1)
		committed, deferErr := repository.DeferArtifactCapabilityRetry(ctx, artifact.BuildKey, w.id, artifact.CapabilityRetryGeneration, delay, sanitizeFailureDetails(probeErr.Error()))
		if deferErr != nil {
			return true, errors.Join(probeErr, w.artifactOperation("capability_retry_persist", artifact).failure(deferErr))
		}
		if !committed {
			return true, errors.Join(probeErr, w.artifactOperation("capability_retry_persist", artifact).failure(errors.New("artifact capability retry lease was lost")))
		}
		return true, probeErr
	}
	if err := validateBuildResult(artifact, artifact.Image, evidence); err != nil {
		delay := capabilityRetryDelay(artifact.CapabilityRetryAttempts + 1)
		committed, deferErr := repository.DeferArtifactCapabilityRetry(ctx, artifact.BuildKey, w.id, artifact.CapabilityRetryGeneration, delay, sanitizeFailureDetails(err.Error()))
		if !committed && deferErr == nil {
			deferErr = errors.New("artifact capability retry lease was lost")
		}
		return true, errors.Join(err, w.artifactOperation("capability_retry_persist", artifact).failure(deferErr))
	}
	proof, _ := ParseArtifactEvidence(evidence)
	nextDelay := time.Duration(0)
	if capabilityReportNeedsRetry(proof.Codex) {
		nextDelay = capabilityRetryDelay(artifact.CapabilityRetryAttempts + 1)
	}
	operation = w.artifactOperation("capability_publication", artifact)
	committed, err := repository.CompleteArtifactCapabilityRetry(ctx, artifact.BuildKey, w.id, artifact.CapabilityRetryGeneration, evidence, nextDelay)
	outcome := "accepted"
	if err != nil {
		outcome = "unconfirmed"
	} else if !committed {
		outcome = "stale_rejected"
	}
	slog.Info("Codex capability publication", "event", "capability_probe_publication", "outcome", outcome, "artifact_key", artifact.BuildKey, "artifact_generation", artifact.CapabilityRetryGeneration, "worker_id", w.id, "image_id", artifact.Image)
	if err != nil {
		return true, err
	}
	if !committed {
		return true, errors.New("artifact capability retry lease was lost before publication")
	}
	return true, nil
}

func capabilityRetryDelay(attempt int64) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 8 {
		attempt = 8
	}
	return time.Second * time.Duration(1<<(attempt-1))
}

func (w *Worker) failArtifact(ctx context.Context, artifact Artifact, buildErr error) (applied bool, resultErr error) {
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	operation := w.artifactOperation("persist_failure", artifact)
	defer func() { resultErr = operation.failure(resultErr) }()
	failure := classifyFailure(buildErr, "build", artifact)
	attrs := []slog.Attr{slog.String("event", "artifact_attempt_failed"), slog.String("outcome", "failed"), slog.String("artifact_key", artifact.BuildKey), slog.Int64("artifact_generation", artifact.Generation), slog.String("worker_id", w.id), slog.String("stage", diagnostics.ID(failure.Stage)), slog.String("reason_code", diagnostics.ID(failure.Code)), slog.String("failure_class", diagnostics.ID(string(failure.Class))), slog.Int64("attempt", artifact.ExecutionAttempts), slog.Int64("max_attempts", ArtifactMaxAttempts), slog.String("failure_message", SafeFailureReason(failure.Message))}
	attrs = append(attrs, diagnostics.ErrorAttrs(buildErr)...)
	slog.LogAttrs(ctx, slog.LevelWarn, "Artifact attempt failed", attrs...)
	if repository, ok := w.repository.(interface {
		RecordArtifactFailure(context.Context, string, string, int64, Failure) (bool, error)
	}); ok {
		applied, resultErr = repository.RecordArtifactFailure(ctx, artifact.BuildKey, w.id, artifact.Generation, failure)
	} else {
		applied, resultErr = w.repository.FailArtifact(ctx, artifact.BuildKey, w.id, artifact.Generation, failure.Message)
	}
	if applied && resultErr == nil && artifact.Kind == ArtifactWorkspaceEnvironment {
		w.logWorkspaceProfileFailures(ctx, artifact, failure, workspaceProbeAttrs(buildErr))
	}
	return applied, resultErr
}

func classifyFailure(err error, fallbackStage string, artifact Artifact) Failure {
	now := time.Now().UTC()
	failure := Failure{Class: FailureBuild, Code: "build_failed", Stage: fallbackStage, Message: "tool image preparation failed", OccurredAt: now, Generation: artifact.Generation}
	if artifact.BuildKey != "" {
		failure.AttemptID = buildAttemptIdentity(artifact)
	}
	var classified *ClassifiedError
	if errors.As(err, &classified) {
		failure.Class, failure.Code, failure.Stage, failure.Message = classified.Class, classified.Code, classified.Stage, classified.Message
		failure.Details = sanitizeFailureDetails(classified.Details)
	} else if errors.Is(err, errManagedBuilderUnavailable) {
		failure.Class, failure.Code, failure.Message = FailureInfrastructure, "managed_builder_unavailable", "The managed preparation builder is temporarily unavailable."
	} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		failure.Class, failure.Code, failure.Message = FailureInfrastructure, "builder_interrupted", "tool builder was interrupted"
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		exitCode := exitError.ExitCode()
		failure.ExitCode = &exitCode
	}
	return failure
}

func sanitizeFailureDetails(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 4096 {
		value = value[len(value)-4096:]
	}
	for _, marker := range []string{"password=", "token=", "authorization:", "auth="} {
		if strings.Contains(strings.ToLower(value), marker) {
			return "details redacted"
		}
	}
	return value
}

func (w *Worker) cleanupOne(ctx context.Context) (handled bool, resultErr error) {
	// Cleanup is idempotent but its candidate read is not a claim.
	w.cleanupMu.Lock()
	defer w.cleanupMu.Unlock()
	operation := w.artifactOperation("cleanup_candidate", Artifact{})
	defer func() { resultErr = operation.complete(ctx, resultErr) }()
	repository, ok := w.repository.(artifactCleanupRepository)
	if !ok {
		return false, nil
	}
	cleaner, ok := w.builder.(artifactResourceCleaner)
	if !ok {
		return false, nil
	}
	artifact, found, err := repository.ArtifactCleanupCandidate(ctx)
	if err != nil || !found {
		return found, err
	}
	if err := w.preparationStage(ctx, artifact, "cleanup", "cleanup"); err != nil {
		return true, err
	}
	operation = w.artifactOperation("cleanup_resources", artifact)
	cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if cleanupErr := cleaner.CleanupArtifactResources(cleanupCtx, artifact); cleanupErr != nil {
		operation.reason = SafeFailureReason(cleanupErr.Error())
		blocked, err := w.recordCleanupFailure(ctx, repository, artifact, cleanupErr)
		if blocked {
			// The terminal transition logs its own single warning.
			operation = nil
		}
		return true, err
	}
	operation = w.artifactOperation("complete_cleanup", artifact)
	completed, err := repository.CompleteArtifactCleanup(ctx, artifact.BuildKey, artifact.Generation)
	if err != nil {
		return true, err
	}
	if !completed {
		return true, errors.New("artifact cleanup state changed before completion")
	}
	if artifact.EvictionRemoving() {
		// The release is confirmed here, also for an eviction whose
		// compare-and-set outcome was unknown when it was sent.
		w.logEviction(artifact, "removed", artifact.Eviction.Reason)
	}
	return true, nil
}

// recordCleanupFailure is the single bounded failure policy for every cleanup
// path, including recovery of a retained build reservation: an unresolved
// attempt waits for its quiet period, other failures back off, and a failure
// at ArtifactCleanupMaxAttempts ends in the terminal blocked state, which also
// lets the retained reservation be released.
func (w *Worker) recordCleanupFailure(ctx context.Context, repository artifactCleanupRepository, artifact Artifact, cleanupErr error) (blocked bool, err error) {
	delay, waiting := cleanupRetryDelay(artifact, cleanupErr)
	if !waiting && artifact.CleanupAttempts+1 >= ArtifactCleanupMaxAttempts {
		return true, w.blockArtifactCleanup(ctx, repository, artifact, cleanupErr)
	}
	deferred, deferErr := repository.DeferArtifactCleanup(ctx, artifact.BuildKey, artifact.Generation, artifact.CleanupAttempts, delay, SafeFailureReason(cleanupErr.Error()))
	return false, cleanupDeferOutcome(w.artifactOperation("persist_cleanup_retry", artifact), deferred, deferErr, cleanupErr)
}

// cleanupRetryDelay schedules the next cleanup pass. An unresolved attempt
// waits for its quiet period, then gets one resolution pass before the limit
// can apply; other failures use the bounded backoff.
func cleanupRetryDelay(artifact Artifact, cleanupErr error) (delay time.Duration, waiting bool) {
	delay = artifactCleanupBackoff(artifact.CleanupAttempts)
	var pending *CleanupPendingError
	if !errors.As(cleanupErr, &pending) {
		return delay, false
	}
	return max(delay, time.Until(pending.Until)), true
}

// cleanupDeferOutcome maps the persisted retry onto the worker result. A lost
// CAS means another worker completed the same idempotent cleanup or advanced
// its schedule; a late error must not resurrect it.
func cleanupDeferOutcome(operation *artifactWork, deferred bool, deferErr, cleanupErr error) error {
	switch {
	case deferErr != nil:
		return errors.Join(cleanupErr, operation.failure(deferErr))
	case !deferred:
		return nil
	default:
		return cleanupErr
	}
}

// cleanupDue reports whether the persisted cleanup schedule allows another
// Docker operation now.
func cleanupDue(a Artifact, now time.Time) bool {
	return a.CleanupNextAttemptAt == nil || !now.Before(*a.CleanupNextAttemptAt) ||
		(a.Attempt.HasManagedDrainFence() && a.CleanupFailure != ManagedCleanupDrainUnconfirmed &&
			a.CleanupNextAttemptAt.After(now.Add(ArtifactCleanupMaxBackoff)))
}

const (
	ArtifactCleanupMaxBackoff = 30 * time.Second
	// Existing failed rows carry a quiet-period schedule and an older
	// failure string. The regular cleanup record also records this upgrade's
	// first exact-drain result, without adding a field to persisted state.
	ManagedCleanupDrainUnconfirmed = "managed build drain remains unconfirmed"
)

// blockArtifactCleanup persists the terminal state and emits its single
// warning. Only the CAS winner logs, so concurrent or late workers stay silent.
func (w *Worker) blockArtifactCleanup(ctx context.Context, repository artifactCleanupRepository, artifact Artifact, cleanupErr error) error {
	reason := SafeFailureReason(cleanupErr.Error())
	blocked, err := repository.BlockArtifactCleanup(ctx, artifact, reason)
	if err != nil {
		return errors.Join(cleanupErr, w.artifactOperation("persist_cleanup_block", artifact).failure(err))
	}
	if !blocked {
		return nil
	}
	attrs := []slog.Attr{slog.String("event", "artifact_cleanup_blocked"), slog.String("outcome", "blocked"), slog.String("worker_id", w.id), slog.String("artifact_key", diagnostics.ID(artifact.BuildKey)), slog.Int64("artifact_generation", artifact.Generation), slog.Int64("cleanup_attempts", artifact.CleanupAttempts+1), slog.Int64("max_cleanup_attempts", ArtifactCleanupMaxAttempts), slog.String("failure_message", reason)}
	if artifact.Attempt != nil {
		attrs = append(attrs, slog.String("materialization_attempt_id", diagnostics.ID(artifact.Attempt.ID)), slog.String("engine_id", diagnostics.ID(artifact.Attempt.EngineID)))
	}
	attrs = append(attrs, diagnostics.ErrorAttrs(cleanupErr)...)
	slog.LogAttrs(ctx, slog.LevelWarn, "Artifact cleanup blocked after its retry limit", attrs...)
	return nil
}

func artifactCleanupBackoff(attempts int64) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	if attempts > 5 {
		attempts = 5
	}
	delay := time.Second * time.Duration(1<<attempts)
	return min(delay, ArtifactCleanupMaxBackoff)
}

func sha256Hex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func validateBuildResult(artifact Artifact, image, evidence string) error {
	proof, parseErr := ParseArtifactEvidence(evidence)
	if parseErr != nil || proof.LocalImage.Validate() != nil || proof.LocalImage.ImageID != image || proof.LocalImage.Platform != artifact.Platform {
		return errors.New("builder returned an invalid local image identity")
	}
	if artifact.Attempt != nil {
		if artifact.Attempt.EngineID != proof.LocalImage.EngineID || artifact.Attempt.Candidate == nil || *artifact.Attempt.Candidate != proof.LocalImage {
			return errors.New("builder result does not match the durable materialization candidate")
		}
	}
	if artifact.Kind == ArtifactWorkspaceEnvironment {
		proof, err := ParseArtifactEvidence(evidence)
		if err != nil || artifact.Environment == nil || proof.SchemaVersion != CapabilityEvidenceVersion || proof.Kind != ArtifactWorkspaceEnvironment || proof.LocalImage.ImageID != image || proof.Image != image || proof.BuildKey != artifact.BuildKey || proof.Platform != artifact.Platform || proof.BaseImage != artifact.BaseImage || proof.BuildInputDigest != artifact.BuildInputDigest || proof.BuildContract != artifact.Environment.BuildContract || proof.EnvironmentFingerprint != artifact.Environment.EnvironmentFingerprint {
			return errors.New("workspace environment evidence does not match frozen artifact")
		}
		if err := validateWorkspaceVerification(artifact, image, proof.Workspace); err != nil {
			return err
		}
		if proof.Codex != nil {
			if proof.ProbeProfile != CodexProbeProfileV3 {
				return errors.New("workspace Codex probe profile is invalid")
			}
			return validateCodexCapabilityReport(*proof.Codex)
		}
		for _, tool := range artifact.Environment.Tools {
			if tool.ID == "codex" {
				return errors.New("workspace environment is missing Codex capability evidence")
			}
		}
		return nil
	}
	proof, err := ParseArtifactEvidence(evidence)
	if err != nil {
		return errors.New("builder evidence is invalid")
	}
	candidate := artifact
	candidate.Image = image
	candidate.LocalImage = proof.LocalImage
	if proof.LocalImage.ImageID != image || !evidenceMatchesArtifact(proof, candidate) {
		return errors.New("builder evidence does not match artifact requirement")
	}
	if artifact.Tool == "codex" {
		if proof.ProbeProfile != CodexProbeProfileV3 || proof.Codex == nil {
			return errors.New("builder evidence does not contain current Codex capability results")
		}
		if err := validateCodexCapabilityReport(*proof.Codex); err != nil {
			return err
		}
	}
	return nil
}

type HTTPProvider struct {
	tool         string
	endpoint     string
	client       *http.Client
	maxBytes     int64
	architecture string
}

type gitLabReleaseDocument struct {
	TagName    string `json:"tag_name"`
	ReleasedAt string `json:"released_at"`
	Upcoming   bool   `json:"upcoming_release"`
	Assets     struct {
		Links []struct {
			Name      string `json:"name"`
			URL       string `json:"url"`
			DirectURL string `json:"direct_asset_url"`
		} `json:"links"`
	} `json:"assets"`
}

func NewCodexProvider(endpoint string) ReleaseProvider {
	return &HTTPProvider{tool: "codex", endpoint: endpoint, client: &http.Client{Timeout: CatalogHTTPTimeout}, maxBytes: 32 << 20}
}
func NewGitLabCLIProvider(endpoint string) ReleaseProvider {
	return NewGitLabCLIProviderForPlatform(endpoint, "linux/"+runtime.GOARCH)
}
func NewGitLabCLIProviderForPlatform(endpoint, platform string) ReleaseProvider {
	return &HTTPProvider{tool: "gitlab-cli", endpoint: endpoint, client: &http.Client{Timeout: CatalogHTTPTimeout}, maxBytes: 16 << 20, architecture: strings.TrimPrefix(platform, "linux/")}
}
func (p *HTTPProvider) Tool() string { return p.tool }

func (p *HTTPProvider) Discover(ctx context.Context) (releases []Release, latest string, resultErr error) {
	defer func() {
		if resultErr == nil {
			return
		}
		var typed *ProviderError
		if errors.As(resultErr, &typed) {
			return
		}
		code := "invalid_metadata"
		if errors.Is(resultErr, ErrMetadataTooLarge) {
			code = "catalog_incomplete"
		}
		failure := metadataError(ServiceConfig{}.ComponentKey("tools", p.tool), 0, code, false).(*ProviderError)
		failure.Err = resultErr
		resultErr = failure
	}()

	if p.tool == "gitlab-cli" {
		return p.discoverGitLab(ctx)
	}
	body, _, err := p.readCatalog(ctx, p.endpoint, "catalog_page", 1, p.maxBytes)
	if err != nil {
		return nil, "", err
	}
	return decodeCodex(json.NewDecoder(strings.NewReader(string(body))))
}

var ErrMetadataTooLarge = errors.New("tool metadata exceeds size limit")

func readBoundedBody(body io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrMetadataTooLarge
	}
	return data, nil
}

func decodeCodex(decoder *json.Decoder) ([]Release, string, error) {
	var document struct {
		DistTags map[string]string `json:"dist-tags"`
		Versions map[string]struct {
			Dist struct {
				Integrity string `json:"integrity"`
				Tarball   string `json:"tarball"`
			} `json:"dist"`
		} `json:"versions"`
		Time map[string]string `json:"time"`
	}
	if err := decoder.Decode(&document); err != nil {
		return nil, "", err
	}
	latest := normalizeVersion(document.DistTags["latest"])
	if latest == "" {
		return nil, "", errors.New("npm latest dist-tag is missing")
	}
	releases := make([]Release, 0, len(document.Versions))
	now := time.Now().UTC()
	for raw, metadata := range document.Versions {
		version := normalizeVersion(raw)
		if version == "" || codexPlatformPackageVersion(version) {
			continue
		}
		published := now
		if value := document.Time[raw]; value != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
				published = parsed
			}
		}
		releases = append(releases, Release{ID: "codex:" + version, Tool: "codex", Version: version, Prerelease: semver.Prerelease("v"+version) != "", PublishedAt: published, SourceIdentity: metadata.Dist.Tarball, SourceURL: metadata.Dist.Tarball, Integrity: metadata.Dist.Integrity, CreatedAt: now})
	}
	if !containsRelease(releases, latest) {
		return nil, "", errors.New("npm latest release metadata is missing")
	}
	return releases, latest, nil
}

func codexPlatformPackageVersion(version string) bool {
	prerelease := strings.ToLower(semver.Prerelease("v" + version))
	for _, marker := range []string{"linux-", "darwin-", "win32-", "windows-"} {
		if strings.HasPrefix(strings.TrimPrefix(prerelease, "-"), marker) || strings.Contains(prerelease, "-"+marker) {
			return true
		}
	}
	return false
}

func (p *HTTPProvider) discoverGitLab(ctx context.Context) ([]Release, string, error) {
	endpoint, err := url.Parse(p.endpoint)
	if err != nil {
		return nil, "", err
	}
	var documents []gitLabReleaseDocument
	for page := 1; page <= 20; page++ {
		query := endpoint.Query()
		query.Set("page", fmt.Sprint(page))
		query.Set("per_page", "100")
		endpoint.RawQuery = query.Encode()
		body, header, err := p.readCatalog(ctx, endpoint.String(), "catalog_page", page, p.maxBytes)
		if err != nil {
			return nil, "", err
		}
		var pageDocuments []gitLabReleaseDocument
		decodeErr := json.Unmarshal(body, &pageDocuments)
		nextPage := strings.TrimSpace(header.Get("X-Next-Page"))
		if decodeErr != nil {
			return nil, "", decodeErr
		}
		documents = append(documents, pageDocuments...)
		if nextPage == "" {
			break
		}
		if page == 20 {
			return nil, "", errors.New("GitLab release catalog exceeds pagination limit")
		}
	}
	return p.decodeGitLabDocuments(ctx, documents)
}

func (p *HTTPProvider) decodeGitLabDocuments(ctx context.Context, documents []gitLabReleaseDocument) ([]Release, string, error) {
	now := time.Now().UTC()
	metadataReleases := make([]Release, 0, len(documents))
	for _, item := range documents {
		version := normalizeVersion(item.TagName)
		if version == "" || item.Upcoming {
			continue
		}
		published, err := time.Parse(time.RFC3339Nano, item.ReleasedAt)
		if err != nil || published.After(now) {
			continue
		}
		metadataReleases = append(metadataReleases, Release{Version: version, Prerelease: semver.Prerelease("v"+version) != "", PublishedAt: published})
	}
	stableMetadata := StableVersions(metadataReleases)
	if len(stableMetadata) == 0 {
		return nil, "", errors.New("GitLab release catalog has no stable release")
	}
	upstreamLatest := stableMetadata[0]

	// Publication order can put prereleases before the required stable Latest.
	// Verify its required integrity before optional history consumes the same
	// bounded discovery context; preserve the relative order of that history.
	sort.SliceStable(documents, func(i, j int) bool {
		return normalizeVersion(documents[i].TagName) == upstreamLatest && normalizeVersion(documents[j].TagName) != upstreamLatest
	})
	releases := make([]Release, 0, len(documents))
	for _, item := range documents {
		version := normalizeVersion(item.TagName)
		if version == "" || item.Upcoming {
			continue
		}
		published, err := time.Parse(time.RFC3339Nano, item.ReleasedAt)
		if err != nil || published.After(now) {
			continue
		}
		checksumURL := ""
		for _, link := range item.Assets.Links {
			if strings.Contains(strings.ToLower(link.Name), "checksum") {
				checksumURL = first(link.DirectURL, link.URL)
				break
			}
		}
		if checksumURL == "" {
			if version == upstreamLatest {
				return nil, "", fmt.Errorf("GitLab latest %s has no checksum asset", version)
			}
			continue
		}
		resolvedChecksum, err := resolveURL(p.endpoint, checksumURL)
		if err != nil {
			if version == upstreamLatest {
				return nil, "", fmt.Errorf("resolve GitLab latest %s checksum: %w", version, err)
			}
			continue
		}
		architecture := p.architecture
		archive := "glab_" + version + "_linux_" + architecture + ".tar.gz"
		checksum, err := p.fetchChecksum(ctx, resolvedChecksum, archive)
		if err != nil {
			if version == upstreamLatest {
				return nil, "", fmt.Errorf("fetch GitLab latest %s checksum: %w", version, err)
			}
			continue
		}
		archiveURL := "https://gitlab.com/gitlab-org/cli/-/releases/v" + version + "/downloads/" + archive
		releases = append(releases, Release{ID: "gitlab-cli:" + version, Tool: "gitlab-cli", Version: version, Prerelease: semver.Prerelease("v"+version) != "", PublishedAt: published, SourceIdentity: p.endpoint + "#" + item.TagName, SourceURL: archiveURL, Integrity: checksum, CreatedAt: now})
	}
	if !containsRelease(releases, upstreamLatest) {
		return nil, "", fmt.Errorf("GitLab latest %s is unavailable for %s", upstreamLatest, p.architecture)
	}
	return releases, upstreamLatest, nil
}

func (p *HTTPProvider) fetchChecksum(ctx context.Context, endpoint, archive string) (string, error) {
	body, _, err := p.readCatalog(ctx, endpoint, "checksum", 0, 2<<20, func(reader io.Reader) ([]byte, error) {
		checksum, err := parseChecksum(reader, archive)
		if errors.Is(err, errChecksumMissing) {
			failure := metadataError(ServiceConfig{}.ComponentKey("tools", p.tool), 0, "invalid_metadata", false).(*ProviderError)
			failure.Err = err
			return nil, failure
		}
		return []byte(checksum), err
	})
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func resolveURL(base, value string) (string, error) {
	parsed, err := url.Parse(value)
	if err != nil {
		return "", err
	}
	if parsed.IsAbs() {
		return parsed.String(), nil
	}
	origin, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	return origin.ResolveReference(parsed).String(), nil
}

func containsRelease(releases []Release, version string) bool {
	for _, release := range releases {
		if release.Version == version {
			return true
		}
	}
	return false
}
func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type BuildxBuilder struct {
	workspaceCacheKey string
	EngineID          string
	Builder           string
	ManagedBuilder    bool
	BuilderOwner      string
	managedRecovery   *managedBuilderRecovery
	DockerBinary      string
	// SourceClient downloads release archives before BuildKit starts. Leaving
	// this nil uses a bounded production HTTP client. Tests may inject a client
	// without changing the immutable artifact contract.
	SourceClient *http.Client
	// OwnerScope is a stable installation identity. It makes a smoke container
	// recoverable after the worker dies before Docker writes --cidfile, without
	// allowing another installation (or CI job) to remove it.
	OwnerScope string
	// ImageLabels let the caller attach deployment-neutral ownership metadata
	// to every temporary Docker resource it creates, as well as to the produced
	// OCI artifact. Production can leave this empty; isolated CI uses it so a
	// canceled job's resources are reaped by the same job/slot fence.
	ImageLabels map[string]string
	// workspaceVerificationTimeout replaces the verifier's docker run bound
	// in tests; zero keeps workspaceVerificationTimeout.
	workspaceVerificationTimeout time.Duration
}

func (b BuildxBuilder) Preflight(ctx context.Context) error {
	buildxConfig := strings.TrimSpace(os.Getenv("BUILDX_CONFIG"))
	if buildxConfig == "" {
		return &ClassifiedError{Class: FailureConfiguration, Code: "buildx_state_missing", Stage: "builder_preflight", Message: "Buildx state directory is not configured"}
	}
	if err := verifyWritableDirectory(buildxConfig); err != nil {
		return &ClassifiedError{Class: FailureConfiguration, Code: "buildx_state_read_only", Stage: "builder_preflight", Message: "Buildx state directory is not writable", Details: buildxConfig + ": " + err.Error(), Err: err}
	}
	if _, binding, err := b.selectedLocalBuilderWithRecovery(ctx); err != nil {
		if errors.Is(err, errManagedBuilderUnavailable) {
			return &ClassifiedError{Class: FailureInfrastructure, Code: "managed_builder_unavailable", Stage: "builder_preflight", Message: "The managed preparation builder is temporarily unavailable.", Err: err}
		}
		return &ClassifiedError{Class: FailureConfiguration, Code: "local_builder_binding_invalid", Stage: "builder_preflight", Message: "The explicit local builder binding could not be verified.", Err: err}
	} else if binding != nil || b.ManagedBuilder {
		return nil
	}
	binary := b.DockerBinary
	if binary == "" {
		binary = "docker"
	}
	output, commandErr := runOwnedCommand(ctx, exec.Command(binary, "buildx", "inspect", first(b.Builder, "default")))
	if commandErr != nil {
		failure := classifyArtifactExecution(commandErr, output, "builder_preflight", ctx.Err())
		var classified *ClassifiedError
		if errors.As(failure, &classified) && classified.Class == FailureBuild {
			classified.Class = FailureInfrastructure
			classified.Code = "builder_inspect_unavailable"
			classified.Message = "The image builder could not be reached."
		}
		return failure
	}
	driver := buildxDriver(output)
	if driver == "" {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "builder_inspect_unavailable", Stage: "builder_preflight", Message: "The image builder did not report its driver."}
	}
	if driver != "docker" {
		details := ""
		// Known driver names are safe diagnostic metadata; never expose raw CLI
		// output, which may include endpoint credentials or credential paths.
		switch driver {
		case "docker-container", "kubernetes", "remote":
			details = "selected_driver=" + driver
		}
		return &ClassifiedError{Class: FailureConfiguration, Code: "buildx_driver_unsupported", Stage: "builder_preflight", Message: "Buildx docker driver is required", Details: details}
	}
	_, err := b.engineIdentity(ctx)
	return err
}

func buildxDriver(output []byte) string {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "Driver:" {
			return fields[1]
		}
	}
	return ""
}

func (b BuildxBuilder) VerifyArtifact(ctx context.Context, a Artifact) error {
	if a.Status != ArtifactReady {
		return errors.New("artifact is not ready")
	}
	if a.LocalImage.ImageID != a.Image || a.LocalImage.Platform != a.Platform {
		return errors.New("local image binding is inconsistent")
	}
	_, err := b.inspectVerifiedLocalImage(ctx, a.LocalImage, a.Attempt)
	return err
}

// ReprobeCapabilities executes the current behavioral probes against the
// already-published immutable image. It deliberately does not rebuild or tag
// the image: transient harness failures are evidence failures, not new tool
// artifacts.
func (b BuildxBuilder) ReprobeCapabilities(ctx context.Context, artifact Artifact) (string, error) {
	isEnvironment := artifact.Kind == ArtifactWorkspaceEnvironment && artifact.Environment != nil
	if !isEnvironment && (artifact.Tool != "codex" || artifact.RecipeRevision != CurrentRecipeRevision) || strings.TrimSpace(artifact.Image) == "" {
		return "", errors.New("artifact does not support capability reprobe")
	}
	evidence, err := ParseArtifactEvidence(artifact.Evidence)
	if err != nil || evidence.Codex == nil || (!isEnvironment && !evidenceMatchesArtifact(evidence, artifact)) || (isEnvironment && (evidence.Kind != ArtifactWorkspaceEnvironment || evidence.Image != artifact.Image || evidence.BuildKey != artifact.BuildKey || evidence.BuildInputDigest != artifact.BuildInputDigest)) {
		return "", errors.New("stored artifact evidence does not match immutable image")
	}
	retryAll := evidence.ProbeProfile != CodexProbeProfileV3
	targets := map[string]bool{
		"managed_exec": retryAll || evidence.Codex.ManagedExec.Status == CapabilityProbeError,
		"plain_tui":    retryAll || evidence.Codex.PlainTUI.Status == CapabilityProbeError,
		"app_server":   retryAll || evidence.Codex.AppServer.Status == CapabilityProbeError,
		"auth_owner":   retryAll || evidence.Codex.AuthOwner.Status == CapabilityProbeError,
		"observer":     retryAll || evidence.Codex.Observer.Status == CapabilityProbeError,
	}
	binary := b.DockerBinary
	if binary == "" {
		binary = "docker"
	}
	if evidence.LocalImage != artifact.LocalImage || artifact.LocalImage.ImageID != artifact.Image || artifact.LocalImage.Platform != artifact.Platform {
		return "", errors.New("stored capability evidence differs from the frozen local image")
	}
	engine, err := b.inspectVerifiedLocalImage(ctx, artifact.LocalImage, artifact.Attempt)
	if err != nil {
		return "", err
	}
	limits, err := engine.preparationDockerArgs()
	if err != nil {
		return "", err
	}
	probeFiles := map[string][]byte{
		"codex_capability_probe_runner.mjs": codexCapabilityProbeRunner,
		"failure-diagnostics.mjs":           runtimeagent.FailureDiagnostics,
		"probe-failure-loader.mjs":          runtimeagent.ProbeFailureLoader,
		"codex_auth_consumer_probe.mjs":     codexAuthConsumerProbe,
		"codex_auth_probe_result.mjs":       codexAuthProbeResult,
		"codex_auth_tui_probe.mjs":          codexAuthTUIProbe,
		"codex_auth_appserver_probe.mjs":    codexAuthAppServerProbe,
		"codex_auth_owner_probe.mjs":        codexAuthOwnerProbe,
	}
	probeArchive, err := capabilityProbeArchive(probeFiles)
	if err != nil {
		return "", err
	}
	var runner strings.Builder
	runner.WriteString(`set -eu
cd /pandbox-probes
`)
	runner.WriteString(codexCapabilityShellRunner + "\n")
	runner.WriteString("export PANDBOX_PROBE_STAGE=reprobe PANDBOX_PROBE_IDENTITY=" + fmt.Sprintf("%q", evidence.Image) + "\n")
	if isEnvironment {
		runner.WriteString(". /opt/pandbox/runtime/process-profile.sh\nbinary=$(command -v codex)\n")
	} else {
		runner.WriteString("binary=/bundle/codex/node_modules/.bin/codex\n")
	}
	// Plain TUI starts a daemon under the probe's temporary CODEX_HOME. Its
	// socket must fit within SUN_LEN even for a workspace's longer TMPDIR.
	commands := map[string]string{
		"managed_exec": "run_probe managed_exec --marker PANDBOX_MANAGED_EXEC_CAPABILITY= env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules /usr/local/bin/node codex_auth_consumer_probe.mjs \"$binary\" --mode exec\n",
		"plain_tui":    "run_probe plain_tui --marker PANDBOX_PLAIN_TUI_CAPABILITY= env TMPDIR=/tmp PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules /usr/local/bin/node codex_auth_consumer_probe.mjs \"$binary\" --mode tui\n",
		"app_server":   "run_probe app_server --marker PANDBOX_APP_SERVER_CAPABILITY= env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules /usr/local/bin/node codex_auth_consumer_probe.mjs \"$binary\" --mode app-server\n",
		"auth_owner":   "run_probe auth_owner --marker PANDBOX_AUTH_OWNER_CAPABILITY= setpriv --reuid=1000 --regid=1000 --clear-groups /usr/local/bin/node codex_auth_owner_probe.mjs \"$binary\"\n",
		"observer":     "run_probe observer --marker PANDBOX_OBSERVER_CAPABILITY= env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules setpriv --reuid=1000 --regid=1000 --clear-groups /usr/local/bin/node /opt/pandbox/runtime/codex-artifact-observer-probe.mjs \"$binary\"\n",
	}
	for _, role := range []string{"managed_exec", "plain_tui", "app_server", "auth_owner", "observer"} {
		if targets[role] {
			runner.WriteString(commands[role])
		}
	}
	probeArtifact := artifact
	probeArtifact.Claimant = artifact.CapabilityRetryClaimant
	probeArtifact.Generation = artifact.CapabilityRetryGeneration
	ownerScope := first(strings.TrimSpace(b.OwnerScope), "pandbox-tool-worker")
	if err := cleanupStaleSmokeContainers(ctx, binary, ownerScope, probeArtifact); err != nil {
		return "", &ClassifiedError{Class: FailureInfrastructure, Code: "capability_cleanup_failed", Stage: "capability_probe", Message: "a previous capability probe could not be recovered", Err: err}
	}
	attempt := buildAttemptIdentity(probeArtifact)
	name := "pandbox-tool-capability-" + attempt[:32]
	directory, err := os.MkdirTemp("", "pandbox-capability-receipt-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(directory)
	cidFile := filepath.Join(directory, "container.id")
	args := []string{"create", "--name", name, "--cidfile", cidFile, "--label", "io.pandbox.tool-smoke=true", "--label", "io.pandbox.tool-owner=" + ownerScope, "--label", "io.pandbox.tool-build-key=" + artifact.BuildKey, "--label", "io.pandbox.tool-attempt=" + attempt, "--label", "io.pandbox.tool-claimant=" + probeArtifact.Claimant, "--label", fmt.Sprintf("io.pandbox.tool-generation=%d", probeArtifact.Generation)}
	args = append(args, limits...)
	args = appendDockerLabels(args, b.ImageLabels, "--platform", artifact.Platform, "--user", "0:0")
	nonce := newWorkspaceProbeNonce()
	args = appendPreparationCommand(args, artifact.Image, nonce, "/bin/sh", "-ceu", runner.String())
	_, createErr := runOwnedCommand(ctx, exec.Command(binary, args...))
	var output []byte
	var copyErr, startErr, logsErr error
	if createErr == nil {
		copyCommand := exec.Command(binary, "cp", "-", name+":/")
		copyCommand.Stdin = bytes.NewReader(probeArchive)
		_, copyErr = runOwnedCommand(ctx, copyCommand)
	}
	if createErr == nil && copyErr == nil {
		output, startErr = runOwnedCommand(ctx, exec.Command(binary, "start", "--attach", name))
		if startErr == nil {
			// Read completed evidence by the immutable Create receipt before
			// cleanup. Attach can finish with only part of the final log record.
			var receipt []byte
			receipt, logsErr = os.ReadFile(cidFile)
			containerID := strings.TrimSpace(string(receipt))
			if logsErr == nil && !validContainerID(containerID) {
				logsErr = errors.New("capability probe has an invalid container receipt")
			}
			if logsErr == nil {
				output, logsErr = runOwnedCommand(ctx, exec.Command(binary, "logs", "--tail", "20", containerID))
			}
		}
	}
	logProbeOutput(ctx, probeArtifact, output, targets)
	runErr := errors.Join(createErr, copyErr, startErr, logsErr)
	var report CodexCapabilityReport
	if runErr == nil {
		report, runErr = decodeCapabilityReprobe(output, targets, *evidence.Codex)
	}
	if runErr != nil || capabilityReportNeedsRetry(&report) {
		events := observePreparationFailure(ctx, binary, cidFile, ownerScope, probeArtifact, output, nonce)
		if limited := preparationFailure("capability_probe", events, runErr); limited != nil {
			runErr = limited
		}
	}
	removed, cleanupErr := cleanupSmokeContainer(binary, cidFile, ownerScope, probeArtifact)
	if cleanupErr == nil && !removed {
		cleanupErr = errors.New("capability probe container could not be identified for cleanup")
	}
	if runErr != nil || cleanupErr != nil {
		return "", errors.Join(runErr, cleanupErr)
	}
	evidence.ProbeProfile = CodexProbeProfileV3
	evidence.Codex = &report
	encoded, err := json.Marshal(evidence)
	return string(encoded), err
}

func decodeCapabilityReprobe(output []byte, targets map[string]bool, report CodexCapabilityReport) (CodexCapabilityReport, error) {
	decode := func(target bool, marker string, destination *CapabilityResult) error {
		if !target {
			return nil
		}
		result, decodeErr := decodeCodexConsumerCapability(output, marker)
		if decodeErr == nil {
			*destination = result
		}
		return decodeErr
	}
	if err := decode(targets["managed_exec"], codexManagedExecCapabilityMarker, &report.ManagedExec); err != nil {
		return report, &ClassifiedError{Class: FailureInfrastructure, Code: "capability_probe_invalid", Stage: "capability_probe", Message: "the Codex capability reprobe returned invalid managed exec evidence", Err: err}
	}
	if err := decode(targets["plain_tui"], codexPlainTUICapabilityMarker, &report.PlainTUI); err != nil {
		return report, &ClassifiedError{Class: FailureInfrastructure, Code: "capability_probe_invalid", Stage: "capability_probe", Message: "the Codex capability reprobe returned invalid TUI evidence", Err: err}
	}
	if err := decode(targets["app_server"], codexAppServerCapabilityMarker, &report.AppServer); err != nil {
		return report, &ClassifiedError{Class: FailureInfrastructure, Code: "capability_probe_invalid", Stage: "capability_probe", Message: "the Codex capability reprobe returned invalid app-server evidence", Err: err}
	}
	if err := decode(targets["auth_owner"], codexAuthOwnerCapabilityMarker, &report.AuthOwner); err != nil {
		return report, &ClassifiedError{Class: FailureInfrastructure, Code: "capability_probe_invalid", Stage: "capability_probe", Message: "the Codex capability reprobe returned invalid auth-owner evidence", Err: err}
	}
	if targets["observer"] {
		result, err := decodeCodexObserverCapability(output)
		if err != nil {
			return report, &ClassifiedError{Class: FailureInfrastructure, Code: "capability_probe_invalid", Stage: "capability_probe", Message: "the Codex capability reprobe returned invalid observer evidence", Err: err}
		}
		report.Observer = result
	}
	return report, validateCodexCapabilityReport(report)
}

func capabilityProbeArchive(files map[string][]byte) ([]byte, error) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "pandbox-probes/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		contents := files[name]
		header := &tar.Header{Name: "pandbox-probes/" + name, Mode: 0o755, Size: int64(len(contents)), Typeflag: tar.TypeReg}
		if err := writer.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := writer.Write(contents); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

func verifyWritableDirectory(directory string) error {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".pandbox-preflight-")
	if err != nil {
		return err
	}
	name := temporary.Name()
	if _, err = temporary.WriteString("ready"); err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	renamed := name + ".ready"
	if err == nil {
		err = os.Rename(name, renamed)
	}
	if err == nil {
		err = os.Remove(renamed)
	} else {
		_ = os.Remove(name)
	}
	return err
}

// npm otherwise derives the root lockfile name from a random temporary path.
// Canonical metadata keeps identical releases identical across fresh freezes.
func codexPackageJSON(version string) []byte {
	return []byte(fmt.Sprintf("{\"name\":\"pandbox-codex-bundle\",\"version\":\"0.0.0\",\"private\":true,\"dependencies\":{\"@openai/codex\":%q}}\n", version))
}

func (b BuildxBuilder) PrepareBuildInput(ctx context.Context, artifact Artifact) ([]byte, error) {
	if !supportedRecipeRevision(artifact.RecipeRevision) {
		return nil, fmt.Errorf("unsupported frozen tool recipe %q", artifact.RecipeRevision)
	}
	if artifact.Tool != "codex" {
		return nil, nil
	}
	directory, err := os.MkdirTemp("", "pandbox-tool-input-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(directory)
	packageJSON := codexPackageJSON(artifact.Version)
	if err := os.WriteFile(filepath.Join(directory, "package.json"), packageJSON, 0o600); err != nil {
		return nil, err
	}
	lock := exec.Command("npm", "install", "--package-lock-only", "--ignore-scripts", "--save-exact")
	lock.Dir = directory
	if _, err := runOwnedCommand(ctx, lock); err != nil {
		return nil, &ClassifiedError{Class: FailureInfrastructure, Code: "npm_dependency_unavailable", Stage: "freeze_input", Message: "Codex dependency metadata could not be frozen", Err: err}
	}
	lockBytes, err := os.ReadFile(filepath.Join(directory, "package-lock.json"))
	if err != nil {
		return nil, err
	}
	if err := validateCodexLockfile(lockBytes, artifact); err != nil {
		return nil, &ClassifiedError{Class: FailureIntegrity, Code: "codex_lock_mismatch", Stage: "freeze_input", Message: "Generated Codex lockfile does not match the official release", Err: err}
	}
	return lockBytes, nil
}

func ResolveLocalImage(ctx context.Context, dockerBinary, reference string) (string, error) {
	if dockerBinary == "" {
		dockerBinary = "docker"
	}
	command := exec.Command(dockerBinary, "image", "inspect", "--format", "{{.Id}}", reference)
	output, err := runOwnedCommand(ctx, command)
	if err != nil {
		return "", fmt.Errorf("resolve immutable base image: %w", err)
	}
	identity := strings.TrimSpace(string(output))
	if !strings.HasPrefix(identity, "sha256:") {
		return "", errors.New("docker returned an invalid base image identity")
	}
	return identity, nil
}

func (b BuildxBuilder) Build(ctx context.Context, artifact Artifact) (string, string, error) {
	if artifact.Kind == ArtifactWorkspaceEnvironment {
		return b.buildWorkspaceEnvironment(ctx, artifact)
	}
	if !supportedRecipeRevision(artifact.RecipeRevision) {
		return "", "", fmt.Errorf("unsupported frozen tool recipe %q", artifact.RecipeRevision)
	}
	binary := b.DockerBinary
	if binary == "" {
		binary = "docker"
	}
	ownerScope := strings.TrimSpace(b.OwnerScope)
	if ownerScope == "" {
		return "", "", errors.New("tool build owner scope is required")
	}
	if err := cleanupStaleSmokeContainers(ctx, binary, ownerScope, artifact); err != nil {
		return "", "", fmt.Errorf("recover stale tool smoke containers: %w", err)
	}
	directory, err := os.MkdirTemp("", "pandbox-tool-build-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(directory)
	var buildArgs []string
	var localInputs []string
	inputIDs := make(map[string]string)
	recovering := artifact.Attempt.ResumesWithoutNewSolve()
	if !recovering {
		if artifact.Tool == "gitlab-cli" {
			if err := b.downloadGlabArchive(ctx, directory, artifact); err != nil {
				return "", "", err
			}
		}
		if err := materializeBuildContext(ctx, directory, artifact); err != nil {
			return "", "", &ClassifiedError{Class: FailureIntegrity, Code: "frozen_input_invalid", Stage: "materialize", Message: "Frozen tool build inputs are invalid", Err: err}
		}
		if len(artifact.BuildKey) != 64 {
			return "", "", errors.New("tool artifact build key is invalid")
		}
		// BuildKit's docker driver cannot use a Docker image ID directly in FROM:
		// it parses sha256:<id> as a registry tag. Give the already-resolved,
		// immutable local image a build-attempt-scoped alias instead. The build key
		// includes the base image ID, so concurrent attempts for the same key can
		// safely share this alias without allowing a mutable configured tag to
		// change the build input.
		attemptIdentity := buildAttemptIdentity(artifact)
		baseAlias := "pandbox-build-base:" + attemptIdentity[:32]
		alias := exec.Command(binary, "image", "tag", artifact.BaseImage, baseAlias)
		if output, err := runOwnedCommand(ctx, alias); err != nil {
			return "", "", fmt.Errorf("alias immutable base image: %w: %s", err, boundedCommandOutput(output))
		}
		defer func() {
			removeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = runOwnedCommand(removeCtx, exec.Command(binary, "image", "rm", baseAlias))
		}()
		buildArgs = []string{"--platform", artifact.Platform, "--build-arg", "BASE_IMAGE=" + baseAlias, "--build-arg", "FROZEN_BASE_IMAGE=" + artifact.BaseImage, "--build-arg", "PANDBOX_BUILD_KEY=" + artifact.BuildKey, "--build-arg", "PANDBOX_RECIPE_REVISION=" + artifact.RecipeRevision}
		localInputs = append(localInputs, baseAlias)
		inputIDs[baseAlias] = artifact.BaseImage
		if artifact.Tool == "gitlab-cli" {
			buildArgs = append(buildArgs, "--build-arg", "SOURCE_INTEGRITY="+artifact.Integrity)
		}
		if artifact.Tool == "codex" {
			metadata, err := workspaceBaseMetadata(ctx, binary, artifact.BaseImage)
			if err != nil {
				return "", "", err
			}
			prerequisiteID, err := b.workspacePrerequisite(ctx, metadata.Prerequisite, artifact.Platform)
			if err != nil {
				return "", "", err
			}
			b.workspaceCacheKey, err = codexDependencyKey(artifact, metadata.Prerequisite)
			if err != nil {
				return "", "", err
			}
			prerequisiteAlias := "pandbox-build-prerequisite:" + attemptIdentity[:32]
			if output, err := runOwnedCommand(ctx, exec.Command(binary, "image", "tag", prerequisiteID, prerequisiteAlias)); err != nil {
				return "", "", fmt.Errorf("alias immutable Codex prerequisite: %w: %s", err, boundedCommandOutput(output))
			}
			defer func() {
				removeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = runOwnedCommand(removeCtx, exec.Command(binary, "image", "rm", prerequisiteAlias))
			}()
			buildArgs = append(buildArgs, "--build-arg", "PREREQUISITE_IMAGE="+prerequisiteAlias, "--build-arg", "PANDBOX_VERIFICATION_ATTEMPT="+attemptIdentity)
			localInputs = append(localInputs, prerequisiteAlias)
			inputIDs[prerequisiteAlias] = prerequisiteID
		}

	}
	local, err := b.materializeLocal(ctx, LocalMaterializationRecipe{Artifact: artifact, Directory: directory, Arguments: buildArgs, Inputs: localInputs, InputIDs: inputIDs})
	if err != nil {
		return "", "", err
	}
	immutable := local.ImageID
	engine, err := b.inspectArtifactEngine(ctx, local)
	if err != nil {
		return "", "", err
	}
	limits, err := engine.preparationDockerArgs()
	if err != nil {
		return "", "", err
	}
	attemptIdentity := buildAttemptIdentity(artifact)
	smokeScript := `set -eu
test "$(id -u)" = 1000
test "$HOME" = /home/sandbox
test -d /workspace/repo
test -x "/bundle/bin/$1"
cd /workspace/repo
tool="$1"
expected="$2"
actual=$("/bundle/bin/$tool" --version | awk 'NR == 1 { if ($1 == "glab") print $2; else if ($1 == "codex-cli") print $2 }')
test "$actual" = "$expected"
if [ "${3:-}" = capabilities ]; then
  printf 'PANDBOX_MANAGED_EXEC_CAPABILITY='; cat /bundle/.pandbox-managed-exec-capability.json
  printf 'PANDBOX_PLAIN_TUI_CAPABILITY='; cat /bundle/.pandbox-plain-tui-capability.json
  printf 'PANDBOX_APP_SERVER_CAPABILITY='; cat /bundle/.pandbox-app-server-capability.json
  printf 'PANDBOX_AUTH_OWNER_CAPABILITY='; cat /bundle/.pandbox-auth-owner-capability.json
  printf 'PANDBOX_OBSERVER_CAPABILITY='; cat /bundle/.pandbox-observer-capability.json
fi`
	executable := artifact.Tool
	if executable == "gitlab-cli" {
		executable = "glab"
	}
	smokeName := smokeContainerName(artifact)
	smokeCIDFile := filepath.Join(directory, "smoke-container.id")
	cleanupComplete := false
	defer func() {
		if !cleanupComplete {
			_, _ = cleanupSmokeContainer(binary, smokeCIDFile, ownerScope, artifact)
		}
	}()
	smokeArgs := []string{"run", "--name", smokeName, "--cidfile", smokeCIDFile, "--label", "io.pandbox.tool-smoke=true", "--label", "io.pandbox.tool-owner=" + ownerScope, "--label", "io.pandbox.tool-build-key=" + artifact.BuildKey, "--label", "io.pandbox.tool-attempt=" + attemptIdentity, "--label", "io.pandbox.tool-claimant=" + artifact.Claimant, "--label", fmt.Sprintf("io.pandbox.tool-generation=%d", artifact.Generation)}
	smokeArgs = append(smokeArgs, limits...)
	smokeArgs = appendDockerLabels(smokeArgs, b.ImageLabels)
	smokeArgs = append(smokeArgs, "--platform", artifact.Platform, "--user", "1000:1000")
	nonce := newWorkspaceProbeNonce()
	smokeArgs = appendPreparationCommand(smokeArgs, immutable, nonce, "/bin/sh", "-ceu", smokeScript, "pandbox-smoke", executable, artifact.Version)
	if artifact.Tool == "codex" && artifact.RecipeRevision == CurrentRecipeRevision {
		smokeArgs = append(smokeArgs, "capabilities")
	}
	smoke := exec.Command(binary, smokeArgs...)
	smokeOutput, err := runOwnedCommand(ctx, smoke)
	if err != nil {
		events := observePreparationFailure(ctx, binary, smokeCIDFile, ownerScope, artifact, smokeOutput, nonce)
		if limited := preparationFailure("smoke", events, err); limited != nil {
			return "", "", limited
		}
		return "", "", &ClassifiedError{Class: FailureIntegrity, Code: "tool_smoke_failed", Stage: "smoke", Message: "The published tool did not pass verification", Err: err}
	}
	if artifact.Tool == "codex" {
		observed := artifact
		observed.Image = immutable
		logProbeOutput(ctx, observed, smokeOutput, nil)
	}
	removed, err := cleanupSmokeContainer(binary, smokeCIDFile, ownerScope, artifact)
	if err != nil {
		return "", "", fmt.Errorf("clean verified tool smoke container: %w", err)
	}
	if !removed {
		return "", "", errors.New("verified tool smoke container could not be identified for cleanup")
	}
	cleanupComplete = true
	evidence := ArtifactEvidence{SchemaVersion: CapabilityEvidenceVersion, LocalImage: local, Image: immutable, BuildKey: artifact.BuildKey, Platform: artifact.Platform, BaseImage: artifact.BaseImage, RecipeRevision: artifact.RecipeRevision, SourceIdentity: artifact.SourceIdentity, SourceIntegrity: artifact.Integrity, BuildInputDigest: artifact.BuildInputDigest, Tool: artifact.Tool, Version: artifact.Version}
	if artifact.Tool == "codex" {
		report, err := decodeCodexCapabilityReport(smokeOutput)
		if err != nil {
			return "", "", &ClassifiedError{Class: FailureIntegrity, Code: "capability_evidence_invalid", Stage: "smoke", Message: "The Codex capability probe results were invalid", Err: err}
		}
		evidence.ProbeProfile = CodexProbeProfileV3
		evidence.Codex = &report
	}
	evidenceBytes, _ := json.Marshal(evidence)
	return immutable, string(evidenceBytes), nil
}

// appendDockerLabels applies deployment-neutral resource ownership in stable
// order. Image builds, normal smoke checks and capability reprobes must all
// cross this boundary so external cleanup can recover their resources after
// the owning worker is terminated.
func appendDockerLabels(args []string, labels map[string]string, suffix ...string) []string {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "--label", key+"="+labels[key])
	}
	return append(args, suffix...)
}

const (
	codexManagedExecCapabilityMarker = "PANDBOX_MANAGED_EXEC_CAPABILITY="
	codexPlainTUICapabilityMarker    = "PANDBOX_PLAIN_TUI_CAPABILITY="
	codexAppServerCapabilityMarker   = "PANDBOX_APP_SERVER_CAPABILITY="
	codexAuthOwnerCapabilityMarker   = "PANDBOX_AUTH_OWNER_CAPABILITY="
	codexObserverCapabilityMarker    = "PANDBOX_OBSERVER_CAPABILITY="
)

func validateCodexCapabilityReport(report CodexCapabilityReport) error {
	for role, result := range map[string]CapabilityResult{"managed_exec": report.ManagedExec, "plain_tui": report.PlainTUI, "app_server": report.AppServer, "auth_owner": report.AuthOwner, "observer": report.Observer} {
		if result.Status != CapabilityVerified && result.Status != CapabilityUnsupported && result.Status != CapabilityProbeError {
			return fmt.Errorf("invalid Codex %s capability status %q", role, result.Status)
		}
		if result.Status != CapabilityVerified && strings.TrimSpace(result.ReasonCode) == "" {
			return fmt.Errorf("codex %s capability %s is missing a reason code", role, result.Status)
		}
	}
	if report.Observer.Status == CapabilityVerified && (report.Observer.AdapterContract != CodexObserverContractV1 || report.Observer.MetadataProvider != CodexObserverProviderV1) {
		return errors.New("verified Codex observer evidence does not match the runtime contract")
	}
	return nil
}

// logProbeOutput is called on completed readback before container cleanup. Only
// executed roles are logged; the owner supplies artifact and generation IDs.
func logProbeOutput(ctx context.Context, a Artifact, output []byte, targets map[string]bool) {
	for role, marker := range map[string]string{"managed_exec": codexManagedExecCapabilityMarker, "plain_tui": codexPlainTUICapabilityMarker, "app_server": codexAppServerCapabilityMarker, "auth_owner": codexAuthOwnerCapabilityMarker, "observer": codexObserverCapabilityMarker} {
		if targets != nil && !targets[role] {
			continue
		}
		result, err := decodeCodexConsumerCapability(output, marker)
		attrs := []slog.Attr{slog.String("event", "capability_probe_completed"), slog.String("outcome", "observed"), slog.String("worker_id", diagnostics.ID(a.Claimant)), slog.String("artifact_key", diagnostics.ID(a.BuildKey)), slog.Int64("artifact_generation", a.Generation), slog.String("image_id", diagnostics.ID(a.Image)), slog.String("platform", diagnostics.ID(a.Platform)), slog.String("codex_version", diagnostics.ID(a.Version)), slog.String("probe_profile", CodexProbeProfileV3), slog.String("probe_role", role), slog.String("capability_status", result.Status), slog.String("reason_code", diagnostics.ID(result.ReasonCode))}
		if err != nil {
			attrs[0] = slog.String("event", "capability_probe_failed")
			attrs = append(attrs, slog.String("reason_code", "capability_marker_unavailable"))
		}
		if d := result.Diagnostic; d != nil {
			attrs = append(attrs, slog.String("stage", diagnostics.ID(d.Stage)), slog.String("probe_stage", diagnostics.ID(d.Stage)), slog.Int64("duration_ms", d.ElapsedMS))
			if signal := diagnostics.ID(d.Signal); signal != "" {
				attrs = append(attrs, slog.String("signal", signal))
			}
			// Preserve bounded fault evidence when an early child failure emitted
			// no envelope. Codes alone do not establish the operation or its cause.
			var codes, modules []string
			for _, code := range d.StderrCodes {
				switch code {
				case "ERR_MODULE_NOT_FOUND", "ERR_DLOPEN_FAILED", "ERR_REQUIRE_ESM", "MODULE_NOT_FOUND", "EACCES", "EPERM", "ENOENT", "ENOMEM", "ENOSPC", "SyntaxError", "TypeError", "ReferenceError":
					if len(codes) < 12 {
						codes = append(codes, code)
					}
				}
			}
			for _, module := range d.StderrModules {
				switch module {
				case "@xterm/headless", "node-pty", "ws":
					if len(modules) < 3 {
						modules = append(modules, module)
					}
				}
			}
			if len(codes) > 0 {
				attrs = append(attrs, slog.String("stderr_codes", strings.Join(codes, ",")))
			}
			if len(modules) > 0 {
				attrs = append(attrs, slog.String("stderr_modules", strings.Join(modules, ",")))
			}
			if d.ExitCode != nil {
				attrs = append(attrs, slog.Int("exit_code", *d.ExitCode))
			}
			if d.RunnerUID != nil {
				attrs = append(attrs, slog.Int("runner_uid", *d.RunnerUID))
			}
			if d.RequestedUID != nil {
				attrs = append(attrs, slog.Int("requested_uid", *d.RequestedUID))
			}
			attrs = append(attrs, d.Failure.Attrs()...)
			attrs = append(attrs, slog.Bool("timed_out", d.Timeout))
		}
		slog.LogAttrs(ctx, slog.LevelInfo, "Codex capability probe", attrs...)
	}
}

func decodeCodexCapabilityReport(output []byte) (CodexCapabilityReport, error) {
	managedExec, err := decodeCodexConsumerCapability(output, codexManagedExecCapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	plainTUI, err := decodeCodexConsumerCapability(output, codexPlainTUICapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	appServer, err := decodeCodexConsumerCapability(output, codexAppServerCapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	authOwner, err := decodeCodexConsumerCapability(output, codexAuthOwnerCapabilityMarker)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	observer, err := decodeCodexObserverCapability(output)
	if err != nil {
		return CodexCapabilityReport{}, err
	}
	report := CodexCapabilityReport{ManagedExec: managedExec, PlainTUI: plainTUI, AppServer: appServer, AuthOwner: authOwner, Observer: observer}
	return report, validateCodexCapabilityReport(report)
}

func decodeCodexConsumerCapability(output []byte, marker string) (CapabilityResult, error) {
	payload, err := capabilityMarkerPayload(output, marker)
	if err != nil {
		return CapabilityResult{}, err
	}
	var result CapabilityResult
	if err := json.Unmarshal(bytes.TrimSpace(payload), &result); err != nil {
		return CapabilityResult{}, fmt.Errorf("invalid %s payload: %w", marker, err)
	}
	if result.Status != CapabilityVerified && result.Status != CapabilityUnsupported && result.Status != CapabilityProbeError {
		return CapabilityResult{}, fmt.Errorf("invalid %s status %q", marker, result.Status)
	}
	if result.Status != CapabilityVerified && strings.TrimSpace(result.ReasonCode) == "" {
		return CapabilityResult{}, fmt.Errorf("%s result is missing reason_code", marker)
	}
	return result, nil
}

func capabilityMarkerPayload(output []byte, marker string) ([]byte, error) {
	markerBytes := []byte(marker)
	index := bytes.LastIndex(output, markerBytes)
	if index < 0 {
		return nil, fmt.Errorf("capability marker %s is missing", marker)
	}
	payload := output[index+len(markerBytes):]
	if newline := bytes.IndexByte(payload, '\n'); newline >= 0 {
		payload = payload[:newline]
	}
	return payload, nil
}

func decodeCodexObserverCapability(output []byte) (CapabilityResult, error) {
	return decodeCodexConsumerCapability(output, codexObserverCapabilityMarker)
}

func capabilityProbeUnavailable(output []byte) bool {
	return bytes.Contains(output, []byte(`"status":"probe_error"`))
}

func requiredCapabilityUnsupported(output []byte) bool {
	for _, marker := range []string{codexManagedExecCapabilityMarker, codexPlainTUICapabilityMarker, codexAppServerCapabilityMarker, codexAuthOwnerCapabilityMarker} {
		result, err := decodeCodexConsumerCapability(output, marker)
		if err == nil && result.Status == CapabilityUnsupported {
			return true
		}
	}
	return false
}

const maxToolSourceBytes = 256 << 20

func (b BuildxBuilder) downloadGlabArchive(ctx context.Context, directory string, artifact Artifact) error {
	parsed, err := url.Parse(strings.TrimSpace(artifact.SourceURL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return &ClassifiedError{Class: FailureIntegrity, Code: "source_url_invalid", Stage: "source_download", Message: "Frozen GitLab CLI source URL is invalid", Err: err}
	}
	want, err := hex.DecodeString(strings.TrimSpace(artifact.Integrity))
	if err != nil || len(want) != sha256.Size {
		return &ClassifiedError{Class: FailureIntegrity, Code: "source_integrity_invalid", Stage: "source_verify", Message: "Frozen GitLab CLI checksum is invalid", Err: err}
	}

	client := b.SourceClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	} else {
		clone := *client
		client = &clone
		if client.Timeout == 0 {
			client.Timeout = 2 * time.Minute
		}
	}
	previousRedirect := client.CheckRedirect
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != "https" {
			return errors.New("tool source redirect must use HTTPS")
		}
		if previousRedirect != nil {
			return previousRedirect(request, via)
		}
		if len(via) >= 10 {
			return errors.New("too many tool source redirects")
		}
		return nil
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return &ClassifiedError{Class: FailureIntegrity, Code: "source_request_invalid", Stage: "source_download", Message: "Frozen GitLab CLI source request is invalid", Err: err}
	}
	response, err := client.Do(request)
	if err != nil {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_unavailable", Stage: "source_download", Message: "GitLab CLI release archive is temporarily unavailable", Err: err}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_unavailable", Stage: "source_download", Message: "GitLab CLI release archive is temporarily unavailable", Details: response.Status}
	}
	if response.StatusCode != http.StatusOK {
		return &ClassifiedError{Class: FailureBuild, Code: "source_rejected", Stage: "source_download", Message: "GitLab CLI release archive request was rejected", Details: response.Status}
	}

	temporary, err := os.CreateTemp(directory, ".glab-source-")
	if err != nil {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_storage_unavailable", Stage: "source_store", Message: "GitLab CLI release archive could not be stored locally", Err: err}
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	hash := sha256.New()
	written, downloadErr, storageErr := copyToolSource(temporary, hash, response.Body, maxToolSourceBytes+1)
	if downloadErr != nil {
		_ = temporary.Close()
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_download_interrupted", Stage: "source_download", Message: "GitLab CLI release archive download was interrupted", Err: downloadErr}
	}
	if storageErr != nil {
		_ = temporary.Close()
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_storage_unavailable", Stage: "source_store", Message: "GitLab CLI release archive could not be stored locally", Err: storageErr}
	}
	if written > maxToolSourceBytes {
		_ = temporary.Close()
		return &ClassifiedError{Class: FailureIntegrity, Code: "source_size_limit", Stage: "source_verify", Message: "GitLab CLI release archive exceeds the allowed size"}
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), hex.EncodeToString(want)) {
		_ = temporary.Close()
		return &ClassifiedError{Class: FailureIntegrity, Code: "source_integrity_mismatch", Stage: "source_verify", Message: "GitLab CLI release archive failed integrity verification", Err: errors.New("tool source archive checksum mismatch")}
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_storage_unavailable", Stage: "source_store", Message: "GitLab CLI release archive could not be stored locally", Err: err}
	}
	if err := temporary.Close(); err != nil {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_storage_unavailable", Stage: "source_store", Message: "GitLab CLI release archive could not be stored locally", Err: err}
	}
	if err := os.Rename(temporaryName, filepath.Join(directory, "glab.tar.gz")); err != nil {
		return &ClassifiedError{Class: FailureInfrastructure, Code: "source_storage_unavailable", Stage: "source_store", Message: "GitLab CLI release archive could not be published locally", Err: err}
	}
	return nil
}

func copyToolSource(destination io.Writer, digest io.Writer, source io.Reader, limit int64) (written int64, downloadErr, storageErr error) {
	buffer := make([]byte, 32*1024)
	limited := io.LimitReader(source, limit)
	for {
		count, readErr := limited.Read(buffer)
		if count > 0 {
			fileCount, writeErr := destination.Write(buffer[:count])
			if writeErr != nil {
				return written, nil, fmt.Errorf("write downloaded tool source: %w", writeErr)
			}
			if fileCount != count {
				return written, nil, io.ErrShortWrite
			}
			if _, err := digest.Write(buffer[:count]); err != nil {
				return written, nil, fmt.Errorf("hash downloaded tool source: %w", err)
			}
			written += int64(count)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return written, nil, nil
			}
			return written, fmt.Errorf("read tool source response: %w", readErr), nil
		}
	}
}

func buildxDependencyFailure(output []byte) bool {
	message := strings.ToLower(string(output))
	for _, marker := range []string{
		"connection refused",
		"connection reset by peer",
		"network is unreachable",
		"no route to host",
		"no such host",
		"temporary failure in name resolution",
		"i/o timeout",
		"tls handshake timeout",
		"unexpected eof",
		"server misbehaving",
		"http status 429",
		"status code 429",
		"http status 500",
		"status code 500",
		"http status 502",
		"status code 502",
		"http status 503",
		"status code 503",
		"invalid response status 429",
		"invalid response status 500",
		"invalid response status 502",
		"invalid response status 503",
		"invalid response status 504",
		"http status 504",
		"status code 504",
		": 429 too many requests",
		": 500 internal server error",
		": 502 bad gateway",
		": 503 service unavailable",
		": 504 gateway timeout",
		"cannot connect to the docker daemon",
		"error during connect",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// CleanupArtifactResources is independent of build admission and retry state.
// A permanently failed artifact can therefore retain its failure while a
// replacement worker keeps recovering verified smoke resources.
func (b BuildxBuilder) CleanupArtifactResources(ctx context.Context, artifact Artifact) error {
	binary := b.DockerBinary
	if binary == "" {
		binary = "docker"
	}
	ownerScope := strings.TrimSpace(b.OwnerScope)
	if ownerScope == "" {
		return errors.New("tool build owner scope is required")
	}
	ids, err := listSmokeContainers(ctx, binary,
		"io.pandbox.tool-owner="+ownerScope,
		"io.pandbox.tool-build-key="+artifact.BuildKey,
	)
	if err != nil {
		return err
	}
	for _, containerID := range ids {
		matches, inspectErr := smokeContainerMatches(ctx, binary, containerID, ownerScope, artifact, smokeMatchThroughGeneration)
		if inspectErr != nil {
			return inspectErr
		}
		if !matches {
			continue
		}
		if output, removeErr := runOwnedCommand(ctx, exec.Command(binary, "rm", "-f", containerID)); removeErr != nil {
			return fmt.Errorf("remove failed-build smoke container %s: %w: %s", containerID, removeErr, boundedCommandOutput(output))
		}
	}
	return b.cleanupUnpublishedAttempt(ctx, artifact)
}

func buildAttemptIdentity(artifact Artifact) string {
	if artifact.Attempt != nil {
		return artifact.Attempt.ID
	}
	return sha256Hex([]byte(fmt.Sprintf("%s\x00%s\x00%d", artifact.BuildKey, artifact.Claimant, artifact.Generation)))
}

func smokeContainerName(artifact Artifact) string {
	return "pandbox-tool-smoke-" + buildAttemptIdentity(artifact)[:32]
}

func cleanupSmokeContainer(binary, cidFile, ownerScope string, artifact Artifact) (bool, error) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	containerIDBytes, err := os.ReadFile(cidFile)
	if err == nil {
		containerID := strings.TrimSpace(string(containerIDBytes))
		if validContainerID(containerID) {
			matches, inspectErr := smokeContainerMatches(cleanupCtx, binary, containerID, ownerScope, artifact, smokeMatchExact)
			if inspectErr != nil {
				return false, inspectErr
			}
			if matches {
				output, removeErr := runOwnedCommand(cleanupCtx, exec.Command(binary, "rm", "-f", containerID))
				if removeErr != nil {
					return false, fmt.Errorf("remove smoke container %s: %w: %s", containerID, removeErr, boundedCommandOutput(output))
				}
				return true, nil
			}
		}
	}
	ids, err := listSmokeContainers(cleanupCtx, binary,
		"io.pandbox.tool-owner="+ownerScope,
		"io.pandbox.tool-attempt="+buildAttemptIdentity(artifact),
	)
	if err != nil {
		return false, err
	}
	for _, containerID := range ids {
		matches, inspectErr := smokeContainerMatches(cleanupCtx, binary, containerID, ownerScope, artifact, smokeMatchExact)
		if inspectErr != nil {
			return false, inspectErr
		}
		if matches {
			output, removeErr := runOwnedCommand(cleanupCtx, exec.Command(binary, "rm", "-f", containerID))
			if removeErr != nil {
				return false, fmt.Errorf("remove discovered smoke container %s: %w: %s", containerID, removeErr, boundedCommandOutput(output))
			}
			return true, nil
		}
	}
	return false, nil
}

func cleanupStaleSmokeContainers(ctx context.Context, binary, ownerScope string, artifact Artifact) error {
	ids, err := listSmokeContainers(ctx, binary,
		"io.pandbox.tool-owner="+ownerScope,
		"io.pandbox.tool-build-key="+artifact.BuildKey,
	)
	if err != nil {
		return err
	}
	for _, containerID := range ids {
		matches, inspectErr := smokeContainerMatches(ctx, binary, containerID, ownerScope, artifact, smokeMatchPriorGeneration)
		if inspectErr != nil {
			return inspectErr
		}
		if !matches {
			continue
		}
		if output, err := runOwnedCommand(ctx, exec.Command(binary, "rm", "-f", containerID)); err != nil {
			return fmt.Errorf("remove stale smoke container %s: %w: %s", containerID, err, boundedCommandOutput(output))
		}
	}
	return nil
}

func listSmokeContainers(ctx context.Context, binary string, labels ...string) ([]string, error) {
	args := []string{"ps", "-aq", "--filter", "label=io.pandbox.tool-smoke=true"}
	for _, label := range labels {
		args = append(args, "--filter", "label="+label)
	}
	output, err := runOwnedCommand(ctx, exec.Command(binary, args...))
	if err != nil {
		return nil, fmt.Errorf("list smoke containers: %w: %s", err, boundedCommandOutput(output))
	}
	var ids []string
	for _, value := range strings.Fields(string(output)) {
		if validContainerID(value) {
			ids = append(ids, value)
		}
	}
	return ids, nil
}

type smokeMatchMode int

const (
	smokeMatchExact smokeMatchMode = iota
	smokeMatchPriorGeneration
	smokeMatchThroughGeneration
)

func smokeContainerMatches(ctx context.Context, binary, containerID, ownerScope string, artifact Artifact, mode smokeMatchMode) (bool, error) {
	output, err := runOwnedCommand(ctx, exec.Command(binary, "container", "inspect", "--format", "{{json .Config.Labels}}", containerID))
	if err != nil {
		return false, fmt.Errorf("inspect smoke container %s: %w: %s", containerID, err, boundedCommandOutput(output))
	}
	labels := map[string]string{}
	if err := json.Unmarshal(output, &labels); err != nil {
		return false, fmt.Errorf("decode smoke container %s labels: %w", containerID, err)
	}
	if labels["io.pandbox.tool-smoke"] != "true" || labels["io.pandbox.tool-owner"] != ownerScope || labels["io.pandbox.tool-build-key"] != artifact.BuildKey {
		return false, nil
	}
	generation, err := strconv.ParseInt(labels["io.pandbox.tool-generation"], 10, 64)
	if err != nil {
		return false, nil
	}
	candidate := artifact
	candidate.Claimant = labels["io.pandbox.tool-claimant"]
	candidate.Generation = generation
	if labels["io.pandbox.tool-attempt"] != buildAttemptIdentity(candidate) {
		return false, nil
	}
	switch mode {
	case smokeMatchPriorGeneration:
		return generation < artifact.Generation, nil
	case smokeMatchThroughGeneration:
		return generation <= artifact.Generation, nil
	default:
		return generation == artifact.Generation && candidate.Claimant == artifact.Claimant, nil
	}
}

func validContainerID(value string) bool {
	if len(value) < 12 || len(value) > 64 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func boundedCommandOutput(output []byte) string {
	const limit = 16 << 10
	if len(output) > limit {
		output = output[len(output)-limit:]
	}
	return strings.TrimSpace(string(output))
}

type commandOutput struct {
	mu   sync.Mutex
	data []byte
}

func (b *commandOutput) Write(value []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const limit = 16 << 10
	if len(value) >= limit {
		b.data = append(b.data[:0], value[len(value)-limit:]...)
	} else {
		if overflow := len(b.data) + len(value) - limit; overflow > 0 {
			copy(b.data, b.data[overflow:])
			b.data = b.data[:len(b.data)-overflow]
		}
		b.data = append(b.data, value...)
	}
	return len(value), nil
}

func (b *commandOutput) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.data...)
}

// runOwnedCommand owns the complete local process group and its output. A
// canceled build cannot keep Wait blocked by leaving a plugin process holding
// inherited pipes, and output memory is bounded independently of tool noise.
func runOwnedCommand(ctx context.Context, command *exec.Cmd) ([]byte, error) {
	return runOwnedCommandObserved(ctx, command, nil)
}

// Inspections parse only the complete structured result. Failed Docker
// commands expose their separate diagnostics to the existing classifiers.
func runOwnedInspection(ctx context.Context, command *exec.Cmd) ([]byte, error) {
	output, stderr, err := runMachineCommand(ctx, command)
	if err != nil {
		return stderr, err
	}
	return output, nil
}

func runOwnedCommandObserved(ctx context.Context, command *exec.Cmd, observer io.Writer) ([]byte, error) {
	output := &commandOutput{}
	var destination io.Writer = output
	if observer != nil {
		destination = io.MultiWriter(output, observer)
	}
	stderr := command.Stderr
	if stderr == nil {
		stderr = destination
	}
	err := runOwnedCommandStreams(ctx, command, destination, stderr)
	return output.Bytes(), err
}

func runOwnedCommandStreams(ctx context.Context, command *exec.Cmd, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	command.Stdout, command.Stderr = stdout, stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = time.Second
	if err := command.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		// Wait can finish after closing inherited pipes while a detached CLI
		// plugin in this attempt's process group is still alive. No subprocess
		// owned by a completed attempt may outlive this boundary.
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		return err
	case <-ctx.Done():
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
		timer := time.NewTimer(200 * time.Millisecond)
		defer timer.Stop()
		commandDone := false
		select {
		case <-done:
			commandDone = true
		case <-timer.C:
		}
		// Wrapper exit is not process-group exit. A child can ignore TERM and
		// redirect inherited stdio, so always execute the escalation boundary
		// before returning ownership to the caller.
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if !commandDone {
			<-done
		}
		return ctx.Err()
	}
}

// Only frozen third-party acquisition belongs to this stage. Runtime bytes,
// operation labels and all behavioral probes are added by the current assembly.
const codexDependencyDockerfile = `ARG BASE_IMAGE
ARG PREREQUISITE_IMAGE
FROM ${PREREQUISITE_IMAGE} AS dependencies
USER root
WORKDIR /bundle/codex
COPY package.json package-lock.json ./
RUN set -eu; npm ci --omit=dev --ignore-scripts=false; \
    test "$(node_modules/.bin/codex --version | head -n 1 | awk '{print $2}')" = "$(node -p 'require("./package.json").dependencies["@openai/codex"]')"; \
    chown -R sandbox:sandbox /bundle/codex
`

func codexDependencyKey(a Artifact, prerequisite string) (string, error) {
	if a.Platform != "linux/amd64" && a.Platform != "linux/arm64" {
		return "", errors.New("unsupported Codex dependency platform")
	}
	if !immutableDependencyReference.MatchString(prerequisite) && !immutableDependencyID.MatchString(prerequisite) {
		return "", errors.New("codex prerequisite identity is not immutable")
	}
	if a.Tool != "codex" || len(a.BuildInput) == 0 || a.BuildInputDigest != sha256Hex(a.BuildInput) {
		return "", errors.New("codex dependency input is missing or corrupt")
	}
	if err := validateCodexLockfile(a.BuildInput, a); err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Platform, Prerequisite, Version, Integrity, Source, Recipe string
		Lock                                                       []byte
	}{a.Platform, prerequisite, a.Version, a.Integrity, a.SourceURL, codexDependencyDockerfile, a.BuildInput})
	if err != nil {
		return "", err
	}
	return sha256Hex(data), nil
}

func materializeBuildContext(ctx context.Context, directory string, artifact Artifact) error {
	if !supportedRecipeRevision(artifact.RecipeRevision) {
		return fmt.Errorf("unsupported frozen tool recipe %q", artifact.RecipeRevision)
	}
	dockerfile := "ARG BASE_IMAGE\nFROM ${BASE_IMAGE}\n"
	if artifact.Tool == "codex" {
		dockerfile = codexDependencyDockerfile + "FROM ${BASE_IMAGE}\nCOPY --link --from=dependencies /bundle/codex /bundle/codex\n"
	}
	dockerfile += "ARG FROZEN_BASE_IMAGE\nARG PANDBOX_BUILD_KEY\nARG PANDBOX_RECIPE_REVISION\nLABEL io.pandbox.tool.base-image=${FROZEN_BASE_IMAGE} io.pandbox.tool.build-key=${PANDBOX_BUILD_KEY} io.pandbox.tool.recipe-revision=${PANDBOX_RECIPE_REVISION}\nUSER root\n"
	if artifact.Tool == "codex" {
		packageJSON := codexPackageJSON(artifact.Version)
		if err := os.WriteFile(filepath.Join(directory, "package.json"), packageJSON, 0o600); err != nil {
			return err
		}
		lockBytes := artifact.BuildInput
		if len(lockBytes) == 0 || artifact.BuildInputDigest != sha256Hex(lockBytes) {
			return errors.New("frozen Codex lockfile is missing or corrupt")
		}
		if err := os.WriteFile(filepath.Join(directory, "package-lock.json"), lockBytes, 0o600); err != nil {
			return err
		}
		for name, contents := range map[string][]byte{
			"codex_capability_probe_runner.mjs": codexCapabilityProbeRunner,
			"failure-diagnostics.mjs":           runtimeagent.FailureDiagnostics,
			"probe-failure-loader.mjs":          runtimeagent.ProbeFailureLoader,
			"codex_auth_consumer_probe.mjs":     codexAuthConsumerProbe,
			"codex_auth_probe_result.mjs":       codexAuthProbeResult,
			"codex_auth_tui_probe.mjs":          codexAuthTUIProbe,
			"codex_auth_appserver_probe.mjs":    codexAuthAppServerProbe,
			"codex_auth_owner_probe.mjs":        codexAuthOwnerProbe,
		} {
			if err := os.WriteFile(filepath.Join(directory, name), contents, 0o600); err != nil {
				return err
			}
		}
		if err := validateCodexLockfile(lockBytes, artifact); err != nil {
			return err
		}
		dockerfile += "WORKDIR /bundle/codex\nCOPY --chown=1000:1000 probe-failure-loader.mjs failure-diagnostics.mjs codex_auth_consumer_probe.mjs codex_auth_probe_result.mjs codex_auth_tui_probe.mjs codex_auth_appserver_probe.mjs codex_auth_owner_probe.mjs codex_capability_probe_runner.mjs ./\nARG PANDBOX_VERIFICATION_ATTEMPT\nRUN set -eu; test -n \"${PANDBOX_VERIFICATION_ATTEMPT}\"; " + codexCapabilityShellRunner + ` \
  export PANDBOX_PROBE_STAGE=build PANDBOX_PROBE_IDENTITY="$PANDBOX_BUILD_KEY" && \
  run_probe managed_exec --file /bundle/.pandbox-managed-exec-capability.json env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules node codex_auth_consumer_probe.mjs node_modules/.bin/codex --mode exec && \
  run_probe plain_tui --file /bundle/.pandbox-plain-tui-capability.json env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules node codex_auth_consumer_probe.mjs node_modules/.bin/codex --mode tui && \
  run_probe app_server --file /bundle/.pandbox-app-server-capability.json env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules node codex_auth_consumer_probe.mjs node_modules/.bin/codex --mode app-server && \
  run_probe auth_owner --file /bundle/.pandbox-auth-owner-capability.json setpriv --reuid=1000 --regid=1000 --clear-groups node codex_auth_owner_probe.mjs node_modules/.bin/codex && \
  run_probe observer --file /bundle/.pandbox-observer-capability.json env PANDBOX_RUNTIME_AGENT_NODE_MODULES=/opt/pandbox/runtime/node_modules setpriv --reuid=1000 --regid=1000 --clear-groups node /opt/pandbox/runtime/codex-artifact-observer-probe.mjs node_modules/.bin/codex && \
  rm probe-failure-loader.mjs failure-diagnostics.mjs codex_capability_probe_runner.mjs codex_auth_consumer_probe.mjs codex_auth_probe_result.mjs codex_auth_tui_probe.mjs codex_auth_appserver_probe.mjs codex_auth_owner_probe.mjs && mkdir -p /bundle/bin && ln -s ../codex/node_modules/.bin/codex /bundle/bin/codex && chown sandbox:sandbox /bundle /bundle/bin /bundle/.pandbox-*.json && chown -h sandbox:sandbox /bundle/bin/codex
`
	} else {
		dockerfile += "ARG SOURCE_INTEGRITY\nWORKDIR /tmp/glab-install\nCOPY glab.tar.gz ./\nRUN echo \"${SOURCE_INTEGRITY}  glab.tar.gz\" | sha256sum -c - && mkdir -p /bundle && tar -xzf glab.tar.gz -C /bundle bin/glab && test \"$(/bundle/bin/glab --version | head -n 1 | awk '{print $2}')\" = '" + artifact.Version + "' && chown -R sandbox:sandbox /bundle\n"
	}
	dockerfile += "USER sandbox\nWORKDIR /bundle\n"
	if err := os.WriteFile(filepath.Join(directory, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		return err
	}
	return nil
}

func validateCodexLockfile(lockBytes []byte, artifact Artifact) error {
	var lockDocument struct {
		Packages map[string]struct {
			Version   string `json:"version"`
			Integrity string `json:"integrity"`
			Resolved  string `json:"resolved"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(lockBytes, &lockDocument); err != nil {
		return fmt.Errorf("parse generated Codex lockfile: %w", err)
	}
	locked, ok := lockDocument.Packages["node_modules/@openai/codex"]
	if !ok || normalizeVersion(locked.Version) != artifact.Version || locked.Integrity != artifact.Integrity || locked.Resolved != artifact.SourceURL {
		return errors.New("generated Codex lockfile does not match frozen release integrity")
	}
	return nil
}

var errChecksumMissing = errors.New("archive checksum is missing")

func parseChecksum(body io.Reader, archive string) (string, error) {
	scanner := bufio.NewScanner(io.LimitReader(body, 2<<20))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == archive {
			return fields[0], nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", errChecksumMissing
}

func ValidateEndpoint(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return errors.New("metadata endpoint must be HTTPS")
	}
	return nil
}

func providerCatalogTransport(tool string, err error) error {
	return &ProviderError{Failure: CatalogFailure{Provider: ServiceConfig{}.ComponentKey("tools", tool).Source, Stage: "discovery", Code: "upstream_transport", Retryable: true, Message: "The version provider could not be reached. Saved versions remain available."}, Err: err}
}
