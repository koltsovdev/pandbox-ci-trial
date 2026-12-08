package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/storage"
	"golang.org/x/mod/semver"
)

const (
	Latest                       = "latest"
	ArtifactQueued               = "queued"
	ArtifactReserved             = "reserved"
	ArtifactBuilding             = "building"
	ArtifactReady                = "ready"
	ArtifactFailed               = "failed"
	ArtifactWorkspaceEnvironment = "workspace_environment"
	DefaultPlatform              = "linux/amd64"
	CurrentRecipeRevision        = "tool-bundle-v9"
)

var catalogOrder = []string{"codex", "gitlab-cli"}

var (
	ErrCatalogUnavailable  = errors.New("tool catalog is unavailable")
	ErrPreparationCapacity = errors.New("tool preparation capacity exhausted")
	ErrBuilderUnavailable  = errors.New("tool builder is unavailable")
	ErrRetryConflict       = errors.New("tool retry intent conflicts with the persisted operation")
	ErrLegacyImageRetry    = errors.New("legacy tool images are no longer built; retry preparation from the profile")
	ErrWorkerOwnership     = errors.New("tool worker no longer owns durable state")
)

const WorkerStateID = "tool-worker"

type FailureClass string

const (
	FailureInfrastructure FailureClass = "infrastructure"
	FailureBuild          FailureClass = "build"
	FailureIntegrity      FailureClass = "integrity"
	FailureConfiguration  FailureClass = "configuration"
	FailureCompatibility  FailureClass = "compatibility"
)

// Failure exposes a classified cause through authenticated diagnostics.
// Bounded process details are retained only in the installation database.
type Failure struct {
	Class      FailureClass  `bson:"class" json:"class"`
	Code       string        `bson:"code" json:"code"`
	Stage      string        `bson:"stage" json:"stage"`
	Message    string        `bson:"message" json:"message"`
	OccurredAt time.Time     `bson:"occurred_at" json:"occurred_at"`
	AttemptID  string        `bson:"attempt_id,omitempty" json:"attempt_id,omitempty"`
	Generation int64         `bson:"generation,omitempty" json:"generation,omitempty"`
	ExitCode   *int          `bson:"exit_code,omitempty" json:"exit_code,omitempty"`
	Details    string        `bson:"details,omitempty" json:"-"`
	Source     string        `bson:"source,omitempty" json:"source,omitempty"`
	RetryAfter time.Duration `bson:"retry_after,omitempty" json:"-"`
}

type RetryReceipt struct {
	OperationID        string    `bson:"operation_id" json:"operation_id"`
	ExpectedGeneration int64     `bson:"expected_generation" json:"expected_generation"`
	AppliedGeneration  int64     `bson:"applied_generation" json:"applied_generation"`
	CreatedAt          time.Time `bson:"created_at" json:"created_at"`
}

type WorkerState struct {
	Metadata     *WorkerCondition `bson:"metadata,omitempty" json:"metadata"`
	Builder      *WorkerCondition `bson:"builder,omitempty" json:"builder"`
	Materializer *WorkerCondition `bson:"materializer,omitempty" json:"materializer"`

	ID                       string     `bson:"_id" json:"-"`
	InstanceID               string     `bson:"instance_id" json:"instance_id"`
	ConfigurationFingerprint string     `bson:"configuration_fingerprint" json:"configuration_fingerprint"`
	Status                   string     `bson:"status" json:"status"`
	LastFailure              *Failure   `bson:"last_failure,omitempty" json:"last_failure,omitempty"`
	HeartbeatAt              time.Time  `bson:"heartbeat_at" json:"heartbeat_at"`
	LastSuccessfulRefresh    *time.Time `bson:"last_successful_refresh,omitempty" json:"last_successful_refresh,omitempty"`
	LastSuccessfulBuild      *time.Time `bson:"last_successful_build,omitempty" json:"last_successful_build,omitempty"`
	RequestedRevision        int64      `bson:"requested_revision" json:"requested_revision"`
	CompletedRevision        int64      `bson:"completed_revision" json:"completed_revision"`
	TargetBuildKeys          []string   `bson:"target_build_keys" json:"target_build_keys"`
	UpdatedAt                time.Time  `bson:"updated_at" json:"updated_at"`
	QueuedCount              int64      `bson:"-" json:"queued_count"`
	FailedCount              int64      `bson:"-" json:"failed_count"`
	Targets                  []Artifact `bson:"-" json:"targets,omitempty"`
}

type Release struct {
	ID             string    `bson:"_id" json:"-"`
	Tool           string    `bson:"tool" json:"tool"`
	Version        string    `bson:"version" json:"version"`
	Prerelease     bool      `bson:"prerelease" json:"prerelease"`
	PublishedAt    time.Time `bson:"published_at" json:"published_at"`
	SourceIdentity string    `bson:"source_identity" json:"-"`
	SourceURL      string    `bson:"source_url" json:"-"`
	Integrity      string    `bson:"integrity" json:"-"`
	Unavailable    string    `bson:"unavailable,omitempty" json:"unavailable_reason,omitempty"`
	CreatedAt      time.Time `bson:"created_at" json:"-"`
}

type CatalogState struct {
	ValidUntil    time.Time `bson:"-" json:"-"`
	Tool          string    `bson:"_id" json:"-"`
	LatestVersion string    `bson:"latest_version" json:"latest_version"`
	Stable        []string  `bson:"stable" json:"-"`
	Revision      int64     `bson:"revision" json:"revision"`
	CheckedAt     time.Time `bson:"checked_at" json:"checked_at"`
}

type MaterializationAttempt struct {
	Finished           bool                   `bson:"finished" json:"finished"`
	ID                 string                 `bson:"id" json:"id"`
	Locator            string                 `bson:"locator" json:"locator"`
	EngineID           string                 `bson:"engine_id" json:"engine_id"`
	BuilderContainerID string                 `bson:"builder_container_id,omitempty" json:"builder_container_id,omitempty"`
	Generation         int64                  `bson:"generation" json:"generation"`
	Claimant           string                 `bson:"claimant" json:"claimant"`
	Dispatched         bool                   `bson:"dispatched" json:"dispatched"`
	Candidate          *artifact.LocalImage   `bson:"candidate,omitempty" json:"candidate,omitempty"`
	Output             *MaterializationOutput `bson:"output,omitempty" json:"output,omitempty"`
}

// ResumesWithoutNewSolve reports whether preparation can continue from a
// dispatched attempt or its recorded result.
func (a *MaterializationAttempt) ResumesWithoutNewSolve() bool {
	return a != nil && a.Dispatched && (!a.Finished || a.Candidate != nil || a.Output != nil)
}

// The existing attempt owns both Solve and its local import. Acknowledged
// exporter metadata is retained before Pull, so a lost Pull reply never grants
// permission for another Solve. No mutable registry tag is recovery authority.
type MaterializationOutput struct {
	Repository string                `bson:"repository" json:"repository"`
	Metadata   localExporterMetadata `bson:"metadata" json:"metadata"`
}

type Artifact struct {
	LocalImage                artifact.LocalImage     `bson:"local_image,omitempty" json:"-"`
	Attempt                   *MaterializationAttempt `bson:"attempt,omitempty" json:"-"`
	VerificationRequested     bool                    `bson:"verification_requested,omitempty" json:"-"`
	VerificationRevision      int64                   `bson:"verification_revision,omitempty" json:"-"`
	VerificationAttempts      int64                   `bson:"verification_attempts,omitempty" json:"-"`
	VerificationNextAttemptAt *time.Time              `bson:"verification_next_attempt_at,omitempty" json:"-"`
	DependencyChecks          int64                   `bson:"dependency_checks" json:"-"`
	CycleStartedAt            time.Time               `bson:"cycle_started_at" json:"-"`
	CycleDeadline             time.Time               `bson:"cycle_deadline" json:"-"`
	ExecutionAttempts         int64                   `bson:"execution_attempts" json:"-"`
	Progress                  *ArtifactProgress       `bson:"progress,omitempty" json:"-"`

	BuildKey              string                  `bson:"_id" json:"build_key"`
	Kind                  string                  `bson:"kind,omitempty" json:"kind,omitempty"`
	Environment           *environment.Resolution `bson:"environment,omitempty" json:"-"`
	Tool                  string                  `bson:"tool,omitempty" json:"tool,omitempty"`
	Version               string                  `bson:"version,omitempty" json:"version,omitempty"`
	SourceIdentity        string                  `bson:"source_identity,omitempty" json:"-"`
	SourceURL             string                  `bson:"source_url,omitempty" json:"-"`
	Integrity             string                  `bson:"integrity,omitempty" json:"-"`
	Platform              string                  `bson:"platform" json:"-"`
	BaseImage             string                  `bson:"base_image" json:"-"`
	RecipeRevision        string                  `bson:"recipe_revision,omitempty" json:"-"`
	Priority              int                     `bson:"priority" json:"-"`
	AdmissionSlot         *int                    `bson:"admission_slot,omitempty" json:"-"`
	ReservationOwner      string                  `bson:"reservation_owner,omitempty" json:"-"`
	ReservationExpiresAt  *time.Time              `bson:"reservation_expires_at,omitempty" json:"-"`
	Status                string                  `bson:"status" json:"status"`
	Stage                 string                  `bson:"stage,omitempty" json:"stage,omitempty"`
	Image                 string                  `bson:"image,omitempty" json:"-"`
	Evidence              string                  `bson:"evidence,omitempty" json:"-"`
	ProbeProfile          string                  `bson:"probe_profile,omitempty" json:"-"`
	CodexCapabilities     *CodexCapabilityReport  `bson:"codex_capabilities,omitempty" json:"-"`
	BuildInput            []byte                  `bson:"build_input,omitempty" json:"-"`
	BuildInputDigest      string                  `bson:"build_input_digest,omitempty" json:"-"`
	Failure               string                  `bson:"failure,omitempty" json:"failure,omitempty"`
	LastFailure           *Failure                `bson:"last_failure,omitempty" json:"last_failure,omitempty"`
	FailureHistory        []Failure               `bson:"failure_history,omitempty" json:"-"`
	BuildFailureCount     int64                   `bson:"build_failure_count,omitempty" json:"-"`
	InfrastructureRetries int64                   `bson:"infrastructure_retries,omitempty" json:"-"`
	RetryReceipt          *RetryReceipt           `bson:"retry_receipt,omitempty" json:"-"`
	Claimant              string                  `bson:"claimant,omitempty" json:"-"`
	Generation            int64                   `bson:"generation" json:"-"`
	LeaseExpiresAt        *time.Time              `bson:"lease_expires_at,omitempty" json:"-"`
	NextAttemptAt         *time.Time              `bson:"next_attempt_at,omitempty" json:"-"`
	CleanupPending        bool                    `bson:"cleanup_pending,omitempty" json:"-"`
	CleanupAttempts       int64                   `bson:"cleanup_attempts,omitempty" json:"-"`
	CleanupNextAttemptAt  *time.Time              `bson:"cleanup_next_attempt_at,omitempty" json:"-"`
	CleanupFailure        string                  `bson:"cleanup_failure,omitempty" json:"-"`
	// CleanupBlocked is terminal: cleanup exhausted ArtifactCleanupMaxAttempts and
	// is no longer retried. Its last sanitized reason remains in CleanupFailure.
	CleanupBlocked                bool       `bson:"cleanup_blocked,omitempty" json:"-"`
	CleanupBlockedAt              *time.Time `bson:"cleanup_blocked_at,omitempty" json:"-"`
	CapabilityRetryPending        bool       `bson:"capability_retry_pending,omitempty" json:"-"`
	CapabilityRetryClaimant       string     `bson:"capability_retry_claimant,omitempty" json:"-"`
	CapabilityRetryGeneration     int64      `bson:"capability_retry_generation,omitempty" json:"-"`
	CapabilityRetryAttempts       int64      `bson:"capability_retry_attempts,omitempty" json:"-"`
	CapabilityRetryLeaseExpiresAt *time.Time `bson:"capability_retry_lease_expires_at,omitempty" json:"-"`
	CapabilityRetryNextAttemptAt  *time.Time `bson:"capability_retry_next_attempt_at,omitempty" json:"-"`
	CapabilityRetryFailure        string     `bson:"capability_retry_failure,omitempty" json:"-"`
	CreatedAt                     time.Time  `bson:"created_at" json:"-"`
	UpdatedAt                     time.Time  `bson:"updated_at" json:"-"`

	// TakeSeq counts confirmations by consumers that stored a root for this
	// artifact. A document written before retention has no counter, read as 0.
	TakeSeq  int64             `bson:"take_seq,omitempty" json:"-"`
	TakenAt  *time.Time        `bson:"taken_at,omitempty" json:"-"`
	Eviction *ArtifactEviction `bson:"eviction,omitempty" json:"-"`
	// RetentionHold is the reason the last retention pass kept this ready
	// generation. It is informational: every eviction decides again.
	RetentionHold *RetentionHold `bson:"retention_hold,omitempty" json:"-"`
	// ManualEviction is the owner's request to release this exact generation.
	ManualEviction *ManualEviction `bson:"manual_eviction,omitempty" json:"-"`
}

// RetentionHold records why a retention pass kept a ready generation.
type RetentionHold struct {
	Reason     string    `bson:"reason" json:"reason"`
	Generation int64     `bson:"generation" json:"generation"`
	ObservedAt time.Time `bson:"observed_at" json:"observed_at"`
}

// Manual eviction request states. A request names one generation; it never
// applies to another, and a request for a generation that is no longer ready
// is obsolete.
const (
	ManualEvictionRequested = "requested"
	ManualEvictionHeld      = "held"
	ManualEvictionChanged   = "changed"
)

// ErrManualEvictionStale refuses a request whose generation or image is no
// longer the ready one.
var ErrManualEvictionStale = storage.ErrSelectionStale

// ManualEviction is an owner's request to release one ready generation
// through the retention path. Held and Changed are decisions of the
// collector; an accepted eviction is recorded in Eviction with the reason
// "manual".
type ManualEviction struct {
	Generation  int64      `bson:"generation" json:"generation"`
	State       string     `bson:"state" json:"state"`
	Reason      string     `bson:"reason,omitempty" json:"reason,omitempty"`
	RequestedAt time.Time  `bson:"requested_at" json:"requested_at"`
	DecidedAt   *time.Time `bson:"decided_at,omitempty" json:"decided_at,omitempty"`
}

const (
	EvictionRemoving = "removing"
	EvictionEvicted  = "evicted"
)

// ArtifactEviction records the release of a ready image that no root holds.
// Generation and AttemptID fence it: an eviction of an older generation never
// applies to the current one, so a later Retry or rebuild is untouched.
type ArtifactEviction struct {
	Phase      string              `bson:"phase" json:"phase"`
	Reason     string              `bson:"reason" json:"reason"`
	Generation int64               `bson:"generation" json:"generation"`
	AttemptID  string              `bson:"attempt_id,omitempty" json:"attempt_id,omitempty"`
	LocalImage artifact.LocalImage `bson:"local_image" json:"local_image"`
	StartedAt  time.Time           `bson:"started_at" json:"started_at"`
	EvictedAt  *time.Time          `bson:"evicted_at,omitempty" json:"evicted_at,omitempty"`
}

// evictionOf returns the eviction that applies to the stored generation.
func (a Artifact) evictionOf() *ArtifactEviction {
	if a.Status != ArtifactFailed || a.Eviction == nil || a.Eviction.Generation != a.Generation {
		return nil
	}
	if a.Eviction.AttemptID != "" && (a.Attempt == nil || a.Attempt.ID != a.Eviction.AttemptID) && a.Eviction.Phase == EvictionRemoving {
		return nil
	}
	return a.Eviction
}

// Evicted reports a released artifact that is prepared again on demand. It is
// not an ordinary failure and is not retried by schedule.
func (a Artifact) Evicted() bool {
	e := a.evictionOf()
	return e != nil && e.Phase == EvictionEvicted && !a.CleanupPending
}

// EvictionRemoving reports an eviction whose image removal is not confirmed.
func (a Artifact) EvictionRemoving() bool {
	e := a.evictionOf()
	return e != nil && e.Phase == EvictionRemoving
}

// ConfirmOutcome is the result of a consumer's confirmation after it stored
// its root. Only Confirmed and Unmanaged permit use of the image.
type ConfirmOutcome string

const (
	ArtifactConfirmed ConfirmOutcome = "confirmed"
	// ArtifactUnmanaged means that no record has the named build key and no
	// record names the image as local_image or eviction.local_image: no
	// stored link ties the ref to a managed artifact now, so retention has
	// nothing of it to evict. Any such link makes an unmatched ref refused.
	ArtifactUnmanaged ConfirmOutcome = "unmanaged"
	ArtifactRefused   ConfirmOutcome = "refused"
)

type Repository interface {
	CatalogState(context.Context, string, ServiceConfig) (CatalogState, error)
	Release(context.Context, string, string) (Release, error)
	SearchReleases(context.Context, string, string, int, int) ([]Release, bool, error)
	RecentToolVersions(context.Context, string, string, []string, int) ([]string, error)
	EnsureArtifact(context.Context, Artifact, int) (Artifact, bool, error)
	Artifact(context.Context, string) (Artifact, error)
}

type PublicVersion struct {
	Version           string `json:"version"`
	Prerelease        bool   `json:"prerelease,omitempty"`
	ArtifactStatus    string `json:"artifact_status"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

type PublicTool struct {
	Name          string          `json:"name"`
	LatestVersion string          `json:"latest_version"`
	Latest        []PublicVersion `json:"latest_releases"`
	Recent        []PublicVersion `json:"previously_used"`
	CheckedAt     time.Time       `json:"checked_at"`
	Cached        bool            `json:"cached"`
	Versions      []string        `json:"versions,omitempty"`
}

type SearchResult struct {
	Versions []PublicVersion `json:"versions"`
	NextPage *int            `json:"next_page"`
}

type MiseToolSearchResult struct {
	Tools     []MiseRegistryEntry `json:"tools"`
	NextPage  *int                `json:"next_page"`
	CheckedAt time.Time           `json:"checked_at"`
}

type ServiceConfig struct {
	CatalogSources map[string]string
	BaseImage      string
	Platform       string
	RecipeRevision string
	MaxQueued      int
	// DefaultPins replaces the pins embedded in this build; nil uses them.
	DefaultPins func() (DefaultPins, error)
}

type Service struct {
	repository Repository
	config     ServiceConfig
	now        func() time.Time
}

func NewCatalogService(repository Repository, config ServiceConfig) (*Service, error) {
	config.BaseImage = strings.TrimSpace(config.BaseImage)
	if repository == nil || config.BaseImage == "" {
		return nil, errors.New("tool catalog dependencies are required")
	}
	if config.Platform == "" {
		config.Platform = DefaultPlatform
	}
	if config.RecipeRevision == "" {
		config.RecipeRevision = CurrentRecipeRevision
	}
	if !supportedRecipeRevision(config.RecipeRevision) {
		return nil, fmt.Errorf("unsupported tool recipe revision %q", config.RecipeRevision)
	}
	if config.MaxQueued <= 0 {
		config.MaxQueued = 64
	}
	return &Service{repository: repository, config: config, now: time.Now}, nil
}

func supportedRecipeRevision(revision string) bool {
	return revision == CurrentRecipeRevision
}

func (s *Service) BaseImage() string { return s.config.BaseImage }

// Resolve remains the constructor seam until the session service no longer
// accepts an image resolver. Profile resolution owns all V1 tool selection.
func (s *Service) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "", nil, errors.New("durable tool selection requires request context")
}

// artifactConfirmRepository is implemented by the durable artifact store.
type artifactConfirmRepository interface {
	ConfirmArtifact(context.Context, artifact.Ref) (ConfirmOutcome, error)
}

// ConfirmArtifactUse is called by a consumer after it durably stored a root
// that names ref and before it uses the image. It reports false when the
// exact generation is no longer ready, for example because retention released
// it; an error means the outcome is unknown and is never a refusal.
func (s *Service) ConfirmArtifactUse(ctx context.Context, ref artifact.Ref) (bool, error) {
	repository, ok := s.repository.(artifactConfirmRepository)
	if !ok {
		return false, errors.New("artifact confirmation is unavailable")
	}
	outcome, err := repository.ConfirmArtifact(ctx, ref)
	if err != nil {
		return false, err
	}
	return outcome == ArtifactConfirmed || outcome == ArtifactUnmanaged, nil
}

func (s *Service) ReadyMountedCodex(ctx context.Context) (artifact.LocalImage, *artifact.ToolUnit, error) {
	repo, ok := s.repository.(interface {
		ReadyMountedCodex(context.Context) (artifact.LocalImage, *artifact.ToolUnit, error)
	})
	if !ok {
		return artifact.LocalImage{}, nil, ErrCatalogUnavailable
	}
	return repo.ReadyMountedCodex(ctx)
}

func (s *Service) ConfirmToolUnitUse(ctx context.Context, units []artifact.ToolUnit) (bool, error) {
	repo, ok := s.repository.(interface {
		ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error)
	})
	if !ok {
		return false, errors.New("tool unit confirmation is unavailable")
	}
	return repo.ConfirmToolUnitUse(ctx, units)
}

func (s *Service) RecordToolUnitLoss(ctx context.Context, unit artifact.ToolUnit) error {
	repo, ok := s.repository.(interface {
		RecordToolUnitLoss(context.Context, artifact.ToolUnit) error
	})
	if !ok {
		return errors.New("tool unit recovery is unavailable")
	}
	return repo.RecordToolUnitLoss(ctx, unit)
}

// ArtifactForLocalImage finds the managed artifact that currently names local.
// It lets the owner of a binding stored before generations were recorded
// derive its exact Ref.
func (s *Service) ArtifactForLocalImage(ctx context.Context, local artifact.LocalImage) (artifact.Ref, bool, error) {
	repository, ok := s.repository.(interface {
		ArtifactByLocalImage(context.Context, artifact.LocalImage) (Artifact, bool, error)
	})
	if !ok {
		return artifact.Ref{}, false, errors.New("artifact lookup is unavailable")
	}
	a, found, err := repository.ArtifactByLocalImage(ctx, local)
	if err != nil || !found {
		return artifact.Ref{}, found, err
	}
	return artifact.Ref{BuildKey: a.BuildKey, Generation: a.Generation, LocalImage: a.LocalImage}, true, nil
}

func (s *Service) Catalog(ctx context.Context, ownerID string) ([]PublicTool, error) {
	result := make([]PublicTool, 0, len(catalogOrder))
	for _, name := range catalogOrder {
		state, err := s.repository.CatalogState(ctx, name, s.config)
		if err != nil {
			return nil, ErrCatalogUnavailable
		}
		now := s.now().UTC()
		cached := state.CheckedAt.IsZero() || state.CheckedAt.After(now) ||
			!state.ValidUntil.After(state.CheckedAt) || state.ValidUntil.After(state.CheckedAt.Add(CatalogObservationTTL)) ||
			!now.Before(state.ValidUntil)
		latest := make([]PublicVersion, 0, 3)
		for _, version := range state.Stable {
			if len(latest) == 3 {
				break
			}
			entry, err := s.publicVersion(ctx, name, version)
			if err != nil {
				return nil, err
			}
			latest = append(latest, entry)
		}
		recentVersions, _ := s.repository.RecentToolVersions(ctx, ownerID, name, state.Stable, 2)
		recent := make([]PublicVersion, 0, len(recentVersions))
		for _, version := range recentVersions {
			entry, err := s.publicVersion(ctx, name, version)
			if err == nil {
				recent = append(recent, entry)
			}
		}
		latestVersion := state.LatestVersion
		if cached {
			// Keep known exact releases searchable and selectable, but do not
			// present a stale alias as the current upstream latest.
			latestVersion = ""
		}
		result = append(result, PublicTool{Name: name, LatestVersion: latestVersion, Latest: latest, Recent: recent, CheckedAt: state.CheckedAt, Cached: cached})
	}
	return result, nil
}

func (s *Service) Search(ctx context.Context, tool, query string, page, perPage int) (SearchResult, error) {
	tool = normalizeTool(tool)
	if !supportedTool(tool) || page < 1 || perPage < 1 || perPage > 100 {
		return SearchResult{}, session.ErrInvalidInput
	}
	releases, more, err := s.repository.SearchReleases(ctx, tool, normalizeVersionQuery(query), page, perPage)
	if err != nil {
		return SearchResult{}, err
	}
	result := SearchResult{Versions: make([]PublicVersion, 0, len(releases))}
	for _, release := range releases {
		entry, entryErr := s.publicRelease(ctx, release)
		if entryErr != nil {
			return SearchResult{}, entryErr
		}
		result.Versions = append(result.Versions, entry)
	}
	if more {
		next := page + 1
		result.NextPage = &next
	}
	return result, nil
}

func (s *Service) SearchMiseTools(ctx context.Context, query string, page, perPage int) (MiseToolSearchResult, error) {
	if page < 1 || page > 10000 || perPage < 1 || perPage > 100 || len(query) > 200 {
		return MiseToolSearchResult{}, session.ErrInvalidInput
	}
	repository, ok := s.repository.(interface {
		MiseRegistry(context.Context) (MiseRegistryState, error)
	})
	if !ok {
		return MiseToolSearchResult{}, ErrCatalogUnavailable
	}
	state, err := repository.MiseRegistry(ctx)
	if err != nil {
		return MiseToolSearchResult{}, ErrCatalogUnavailable
	}
	items, next := pageItems(rankedMiseEntries(state.Entries, query), page, perPage)
	result := MiseToolSearchResult{Tools: items, NextPage: next, CheckedAt: state.CheckedAt}
	return result, nil
}

func (s *Service) publicVersion(ctx context.Context, tool, version string) (PublicVersion, error) {
	release, err := s.repository.Release(ctx, tool, version)
	if err != nil {
		return PublicVersion{}, err
	}
	return s.publicRelease(ctx, release)
}

func (s *Service) publicRelease(ctx context.Context, release Release) (PublicVersion, error) {
	entry := PublicVersion{Version: release.Version, Prerelease: release.Prerelease, UnavailableReason: release.Unavailable}
	artifact, err := s.repository.Artifact(ctx, BuildKey(release, s.config))
	if err == nil {
		entry.ArtifactStatus = artifact.Status
		if entry.ArtifactStatus == ArtifactReserved {
			entry.ArtifactStatus = ArtifactQueued
		}
		if artifact.Evicted() || artifact.EvictionRemoving() {
			// A released image is prepared again on demand; it did not fail.
			entry.ArtifactStatus = "will_be_prepared"
		}
	} else if release.Unavailable != "" {
		entry.ArtifactStatus = "unavailable"
	} else {
		entry.ArtifactStatus = "will_be_prepared"
	}
	return entry, nil
}

func BuildKey(release Release, config ServiceConfig) string {
	encoded, _ := json.Marshal([]string{release.Tool, release.Version, release.SourceIdentity, release.SourceURL, release.Integrity, config.Platform, config.BaseImage, config.RecipeRevision})
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func StableVersions(releases []Release) []string {
	stable := make([]Release, 0, len(releases))
	for _, release := range releases {
		if !release.Prerelease && release.Unavailable == "" {
			stable = append(stable, release)
		}
	}
	sort.SliceStable(stable, func(i, j int) bool {
		if stable[i].PublishedAt.Equal(stable[j].PublishedAt) {
			return semver.Compare("v"+stable[i].Version, "v"+stable[j].Version) > 0
		}
		return stable[i].PublishedAt.After(stable[j].PublishedAt)
	})
	result := make([]string, 0, len(stable))
	for _, release := range stable {
		result = append(result, release.Version)
	}
	return result
}

func normalizeTool(value string) string { return strings.ToLower(strings.TrimSpace(value)) }
func supportedTool(value string) bool   { return value == "codex" || value == "gitlab-cli" }
func normalizeVersion(value string) string {
	value = strings.TrimPrefix(strings.TrimSpace(value), "v")
	if !semver.IsValid("v" + value) {
		return ""
	}
	return value
}
func normalizeVersionQuery(value string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "v")
}

// ReportUnavailable forwards a consumer admission intent to the worker. Readers
// cannot invoke image mutation or invalidate evidence themselves.
func (s *Service) ReportUnavailable(ctx context.Context, key string, local artifact.LocalImage) error {
	repo, ok := s.repository.(interface {
		ReportUnavailable(context.Context, string, artifact.LocalImage) error
	})
	if !ok {
		return errors.New("artifact verification intents are unavailable")
	}
	return repo.ReportUnavailable(ctx, key, local)
}
