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
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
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
	FailArtifact(context.Context, string, string, int64, string) (bool, error)
}

type WorkerControlRepository interface {
	WorkerState(context.Context) (WorkerState, error)
	RecordWorkerState(context.Context, WorkerState) error
	CompleteReconcile(context.Context, string, int64, time.Time) error
	CatalogState(context.Context, string, ServiceConfig) (CatalogState, error)
	Release(context.Context, string, string) (Release, error)
	Artifact(context.Context, string) (Artifact, error)
}

type workerHeartbeatRepository interface {
	TouchWorkerHeartbeat(context.Context, string, string, time.Time) error
}

type ReleaseProvider interface {
	Tool() string
	Discover(context.Context) ([]Release, string, error)
}

type ClassifiedError struct {
	Class      FailureClass
	Code       string
	Stage      string
	Message    string
	Details    string
	Source     string
	RetryAfter time.Duration
	Err        error
}

func (e *ClassifiedError) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}
func (e *ClassifiedError) Unwrap() error { return e.Err }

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
	UnitVolumes         bool
	Mise                interface {
		Registry(context.Context) ([]MiseRegistryEntry, error)
		Versions(context.Context, MiseRegistryEntry) (MiseVersionSnapshot, error)
		FreezeInput(context.Context, []environment.Tool, string) (MiseFrozenInput, error)
	}
	ServiceImages interface {
		Materialize(context.Context, environment.Service, string) error
		MaterializeCached(context.Context, environment.Service, string) error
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
	builder                  any
	config                   WorkerConfig
	id                       string
	now                      func() time.Time
	configurationFingerprint string
	cleanupMu                sync.Mutex
	reconcileMu              sync.Mutex
	catalogSourceCursor      int
	serviceImages            serviceImagePrefetch

	// retentionStep admits one retention step per worker; a busy step is
	// skipped, never waited for. Pass statistics are touched only inside it.
	retentionStep          sync.Mutex
	retentionStepBudget    time.Duration
	retentionMu            sync.Mutex
	retentionFailures      int
	retentionNotBefore     time.Time
	retentionStats         *retentionStats
	retentionOwnershipLost atomic.Bool

	toolUnitRetentionCursor    string
	nextToolUnitRetentionSweep time.Time

	// The shipped pins are part of the build, so their defect is reported once.
	defaultPinsReported atomic.Bool
	// preparationLog limits failures other records own to one log per change.
	preparationLog preparationLog
}

func NewWorker(repository WorkerRepository, providers []ReleaseProvider, builder any, config WorkerConfig) (*Worker, error) {
	if repository == nil || builder == nil || (len(providers) == 0 && config.Mise == nil) {
		return nil, errors.New("tool worker dependencies are required")
	}
	if config.UnitVolumes {
		_, storage := repository.(unitProfileRepository)
		_, builds := builder.(unitBuilder)
		if !storage || !builds || config.Mise == nil {
			return nil, errors.New("named tool units require their store and volume builder")
		}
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
	if w.config.Statistics != nil {
		loops.Go(func() { w.runFilesystemStatistics(ctx) })
	}
	loops.Go(func() { w.runStorageLoop(ctx) })
	loops.Go(func() { w.runHeartbeatLoop(ctx) })
	w.runPreparationSupervisor(ctx)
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

func (w *Worker) publishMiseRegistry(ctx context.Context) error {
	if w.config.Mise == nil {
		return errors.New("mise registry adapter unavailable")
	}
	repository, ok := w.repository.(interface {
		PublishMiseRegistry(context.Context, []MiseRegistryEntry, time.Time) error
	})
	if !ok {
		return errors.New("component registry repository unavailable")
	}
	entries, err := w.config.Mise.Registry(ctx)
	if err != nil {
		return err
	}
	return repository.PublishMiseRegistry(ctx, entries, w.now().UTC())
}

func (w *Worker) refreshRegistry(ctx context.Context, refreshBefore time.Time) {
	repository, ok := w.repository.(interface {
		ListPublishedComponentCatalogKeys(context.Context, string, time.Time) ([]ComponentCatalogKey, error)
		ComponentCatalogRepository
	})
	if !ok {
		slog.WarnContext(ctx, "Component catalog repository unavailable")
		return
	}
	keys := []ComponentCatalogKey{
		w.config.Service.ComponentKey("tools", "codex"),
		w.config.Service.ComponentKey("tools", "gitlab-cli"),
		w.config.Service.ComponentKey("tools", "github-cli"),
	}
	startupKeys := make(map[ComponentCatalogKey]bool)
	if !refreshBefore.IsZero() {
		list, stop := context.WithTimeout(ctx, CatalogHTTPTimeout)
		published, err := repository.ListPublishedComponentCatalogKeys(list, keys[0].Platform, w.now().UTC())
		stop()
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "Published component catalogs could not be listed for startup refresh", "error", err)
		}
		for _, key := range published {
			if key.Source != "" && key == w.config.Service.ComponentKey(key.Kind, key.ID) {
				startupKeys[key] = true
				if !slices.Contains(keys, key) {
					keys = append(keys, key)
				}
			}
		}
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return
		}
		request := CatalogRequest{Action: "ensure"}
		if startupKeys[key] {
			request.RefreshBefore = refreshBefore
		}
		queue, stop := context.WithTimeout(ctx, CatalogHTTPTimeout)
		_, err := repository.RequestComponentCatalog(queue, key, request, w.now().UTC())
		stop()
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "Component catalog refresh could not be queued", "kind", key.Kind, "component", key.ID, "error", err)
		}
	}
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
	if !w.config.UnitVolumes {
		return nil
	}
	return w.completeUnitReconcile(ctx, repository, state)
}

func (w *Worker) BuildOne(ctx context.Context) error {
	return w.buildNextToolUnit(ctx)
}

func (w *Worker) recoverPreviousImageBuild(ctx context.Context) error {
	slot := PreparationRecoveryTarget(ctx)
	if slot.BuildKey == "" {
		return ErrWorkerOwnership
	}
	reader, ok := w.repository.(interface {
		Artifact(context.Context, string) (Artifact, error)
	})
	if !ok {
		return ErrWorkerOwnership
	}
	a, err := reader.Artifact(ctx, slot.BuildKey)
	if errors.Is(err, session.ErrToolUnavailable) || err == nil && a.Status == ArtifactReady {
		return nil
	}
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, managedRecoveryAuthorityKey{}, managedRecoveryAuthority(w.confirmManagedRecoveryAuthority))
	if a.Status == ArtifactFailed {
		return w.cleanupRecoveredArtifact(ctx, a)
	}
	a, claimed, err := w.repository.ClaimArtifact(ctx, w.id, managedRestartRecoveryBudget+10*time.Second)
	if err != nil || !claimed {
		return err
	}
	if err := w.preparationStage(ctx, a, "build", "recovering"); err != nil {
		return err
	}
	if a.Attempt.HasManagedDrainFence() {
		observer, ok := w.builder.(interface {
			managedAttemptStopped(context.Context, Artifact) bool
		})
		if !ok || !observer.managedAttemptStopped(ctx, a) {
			return errors.New("the legacy Solve could not be confirmed stopped")
		}
		return w.retireStoppedManagedBuild(ctx, a)
	}
	_, err = w.failArtifact(ctx, a, &ClassifiedError{Class: FailureConfiguration, Code: "legacy_image_preparation_retired",
		Stage: a.Stage, Message: "The current worker prepares tool volumes for this profile."})
	return err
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
		w.logWorkspaceProfileFailures(ctx, artifact, failure, nil)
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
		failure.Source, failure.RetryAfter = classified.Source, classified.RetryAfter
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

func (w *Worker) cleanupOne(ctx context.Context) (bool, error) {
	repository, ok := w.repository.(artifactCleanupRepository)
	if !ok {
		return false, nil
	}
	w.cleanupMu.Lock()
	defer w.cleanupMu.Unlock()
	a, found, err := repository.ArtifactCleanupCandidate(ctx)
	if err != nil || !found {
		return found, err
	}
	return true, w.executeArtifactCleanup(ctx, a, repository)
}

func (w *Worker) executeArtifactCleanup(ctx context.Context, a Artifact, repository artifactCleanupRepository) (resultErr error) {
	cleaner, ok := w.builder.(artifactResourceCleaner)
	if !ok {
		return nil
	}
	operation := w.artifactOperation("cleanup_resources", a)
	defer func() { resultErr = operation.complete(ctx, resultErr) }()
	bounded, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	cleanupErr := cleaner.CleanupArtifactResources(bounded, a)
	if errors.Is(cleanupErr, errManagedSolveStopped) {
		return w.retireStoppedManagedBuild(ctx, a)
	}
	if cleanupErr != nil {
		delay, waiting := cleanupRetryDelay(a, cleanupErr)
		blocked := !waiting && a.CleanupAttempts+1 >= ArtifactCleanupMaxAttempts
		reason := SafeFailureReason(cleanupErr.Error())
		operation.reason = reason
		if blocked {
			operation = nil // The terminal transition logs its warning.
			return w.blockArtifactCleanup(ctx, repository, a, cleanupErr)
		}
		deferred, err := repository.DeferArtifactCleanup(ctx, a.BuildKey, a.Generation, a.CleanupAttempts, delay, reason)
		return cleanupDeferOutcome(w.artifactOperation("persist_cleanup_retry", a), deferred, err, cleanupErr)
	}
	operation = w.artifactOperation("complete_cleanup", a)
	completed, err := repository.CompleteArtifactCleanup(ctx, a.BuildKey, a.Generation)
	if err == nil && !completed {
		return errors.New("artifact cleanup state changed before completion")
	}
	if err == nil && a.EvictionRemoving() {
		w.logEviction(a, "removed", a.Eviction.Reason)
	}
	return err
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
	unitInstallNetwork  string
	unitInstallRegistry string
	EngineID            string
	Builder             string
	ManagedBuilder      bool
	BuilderOwner        string
	DockerBinary        string
	// OwnerScope is a stable installation identity. It makes a smoke container
	// recoverable after the worker dies before Docker writes --cidfile, without
	// allowing another installation (or CI job) to remove it.
	OwnerScope string
	// ImageLabels let the caller attach deployment-neutral ownership metadata
	// to every temporary Docker resource it creates, as well as to the produced
	// OCI artifact. Production can leave this empty; isolated CI uses it so a
	// canceled job's resources are reaped by the same job/slot fence.
	ImageLabels map[string]string
	// MacPhysicalCPUs is the host measurement supplied by the installer.
	MacPhysicalCPUs string
	// A configured worker waits for the Manager to record the pool, then
	// verifies the kernel limits before running each preparation unit.
	PoolRecord func(context.Context) (appRuntime.ResourcePoolRecord, error)
	PoolSlice  fs.FS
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

func capabilityProbeArchive(files map[string][]byte) ([]byte, error) {
	inputs := make(map[string]probeArchiveFile, len(files))
	for name, contents := range files {
		inputs[name] = probeArchiveBytes(contents)
	}
	var archive bytes.Buffer
	if err := writeCapabilityProbeArchive(&archive, inputs); err != nil {
		return nil, err
	}
	return archive.Bytes(), nil
}

type probeArchiveFile struct {
	reader io.Reader
	size   int64
}

func probeArchiveBytes(contents []byte) probeArchiveFile {
	return probeArchiveFile{reader: bytes.NewReader(contents), size: int64(len(contents))}
}

func writeCapabilityProbeArchive(output io.Writer, files map[string]probeArchiveFile) error {
	writer := tar.NewWriter(output)
	if err := writer.WriteHeader(&tar.Header{Name: "pandbox-probes/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file := files[name]
		header := &tar.Header{Name: "pandbox-probes/" + name, Mode: 0o755, Size: file.size, Typeflag: tar.TypeReg}
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		if _, err := io.Copy(writer, file.reader); err != nil {
			return err
		}
	}
	return writer.Close()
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

func buildxDependencyFailure(output []byte) bool {
	message := strings.ToLower(string(output))
	for _, marker := range []string{
		"connection refused",
		"connection reset by peer",
		"network is unreachable",
		"no route to host",
		"no such host",
		"temporary failure in name resolution",
		"eai_again",
		"etimedout",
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
