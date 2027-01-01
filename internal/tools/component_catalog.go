package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

var (
	ErrComponentUnsupported    = errors.New("component is unsupported")
	ErrComponentCatalogAbsent  = errors.New("component catalog is absent")
	ErrCatalogRevisionConflict = errors.New("component catalog revision changed")
)

const (
	CatalogIdle             = "idle"
	CatalogQueued           = "queued"
	CatalogRunning          = "running"
	CatalogRetryWait        = "retry_wait"
	CatalogFailed           = "failed"
	CatalogMaxRecords       = 12000
	CatalogMaxPages         = 100
	CatalogMaxFailedTargets = 100
	CatalogChunkPages       = 5
	CatalogHTTPTimeout      = 10 * time.Second
	CatalogChunkTimeout     = 30 * time.Second
	CatalogRequestBudget    = 10 * time.Minute
	CatalogLease            = 45 * time.Second
	CatalogObservationTTL   = time.Hour
)

// Source is a server-owned adapter/configuration identity, never a URL supplied
// by the browser. Platform remains part of the key even for shared metadata.
type ComponentCatalogKey struct {
	Kind     string `bson:"kind" json:"kind"`
	ID       string `bson:"component_id" json:"id"`
	Source   string `bson:"source" json:"-"`
	Platform string `bson:"platform" json:"-"`
}

func (k ComponentCatalogKey) StorageID() string {
	b, _ := json.Marshal([]string{k.Kind, k.ID, k.Source, k.Platform})
	h := sha256.Sum256(b)
	return "component:" + hex.EncodeToString(h[:])
}

// Endpoint overrides change catalog authority. Manager, worker and CLI use
// the same identity without exposing provider URLs or credentials in DTOs.
func CatalogSourcesForEndpoints(codexURL, gitlabURL string) map[string]string {
	codexURL = strings.TrimSpace(codexURL)
	gitlabURL = strings.TrimSpace(gitlabURL)
	if codexURL == "" {
		codexURL = "https://registry.npmjs.org/@openai%2Fcodex"
	}
	if gitlabURL == "" {
		gitlabURL = "https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases?per_page=100"
	}
	if codexURL == "https://registry.npmjs.org/@openai%2Fcodex" && gitlabURL == "https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases?per_page=100" {
		return nil
	}
	return map[string]string{"tools": "mise-v1-" + sha256Hex([]byte(codexURL+"\x00"+gitlabURL))}
}

func (c ServiceConfig) ComponentKey(kind, id string) ComponentCatalogKey {
	if kind == "tools" && id == "glab" {
		id = "gitlab-cli"
	}
	platform := c.Platform
	if platform == "" {
		platform = DefaultPlatform
	}
	source := map[string]string{"tools": "mise-v1", "services": dockerHubCatalogSource, "browser": "npm-playwright-v1"}[kind]
	if configured := c.CatalogSources[kind]; configured != "" {
		source = configured
	}
	return ComponentCatalogKey{Kind: kind, ID: id, Source: source, Platform: platform}
}

type ComponentRelease struct {
	Version        string `bson:"version" json:"version"`
	Backend        string `bson:"backend,omitempty" json:"-"`
	SourceIdentity string `bson:"source_identity,omitempty" json:"-"`
	SourceURL      string `bson:"source_url,omitempty" json:"-"`
	Integrity      string `bson:"integrity,omitempty" json:"-"`
	IndexDigest    string `bson:"index_digest,omitempty" json:"-"`
	PlatformDigest string `bson:"platform_digest,omitempty" json:"-"`
}

type ComponentLatest struct {
	Release    ComponentRelease `bson:"release" json:"-"`
	ObservedAt time.Time        `bson:"observed_at" json:"observed_at"`
	ValidUntil time.Time        `bson:"valid_until" json:"valid_until"`
}

type CatalogFailure struct {
	Operation  *DiscoveryOperation `bson:"operation,omitempty" json:"-"`
	Diagnostic *CatalogDiagnostic  `bson:"diagnostic,omitempty" json:"-"`
	Provider   string              `bson:"provider" json:"-"`
	Code       string              `bson:"code" json:"code"`
	Stage      string              `bson:"stage" json:"-"`
	HTTPStatus int                 `bson:"http_status,omitempty" json:"-"`
	Page       int                 `bson:"page,omitempty" json:"-"`
	Retryable  bool                `bson:"retryable" json:"-"`
	RetryAfter time.Duration       `bson:"retry_after,omitempty" json:"-"`
	Message    string              `bson:"message" json:"message"`
	OccurredAt time.Time           `bson:"occurred_at" json:"occurred_at"`
}

type ProviderError struct {
	Failure CatalogFailure
	Err     error
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("%s %s: %s (HTTP %d, page %d): %v", e.Failure.Provider, e.Failure.Stage, e.Failure.Code, e.Failure.HTTPStatus, e.Failure.Page, e.Err)
}
func (e *ProviderError) Unwrap() error { return e.Err }

type CorePublication struct {
	Releases []Release        `bson:"releases"`
	Latest   *ComponentLatest `bson:"latest"`
}

type CatalogContinuation struct {
	ScanComplete    bool               `bson:"scan_complete" json:"-"`
	PendingCore     *CorePublication   `bson:"pending_core,omitempty" json:"-"`
	Next            string             `bson:"next,omitempty" json:"-"`
	Page            int                `bson:"page" json:"page"`
	Visited         []string           `bson:"visited" json:"-"`
	Releases        []ComponentRelease `bson:"releases" json:"-"`
	LatestAlias     *ComponentRelease  `bson:"latest_alias,omitempty" json:"-"`
	AliasObservedAt time.Time          `bson:"alias_observed_at,omitempty" json:"-"`
	Exact           string             `bson:"exact,omitempty" json:"-"`
	// HistoryLimited records that the provider's anonymous pagination ceiling
	// ended the scan: releases cover only the newest window of tags.
	HistoryLimited bool `bson:"history_limited,omitempty" json:"-"`
}

type CatalogRefresh struct {
	ScheduledRefreshAt *time.Time          `bson:"scheduled_refresh_at,omitempty" json:"scheduled_refresh_at,omitempty"`
	Phase              string              `bson:"phase" json:"phase"`
	Generation         int64               `bson:"generation" json:"generation"`
	Fence              int64               `bson:"fence" json:"-"`
	Claimant           string              `bson:"claimant,omitempty" json:"-"`
	LeaseUntil         *time.Time          `bson:"lease_until,omitempty" json:"-"`
	Attempts           int64               `bson:"attempts" json:"attempts"`
	Failures           int64               `bson:"failures" json:"-"`
	ServedAt           time.Time           `bson:"served_at" json:"-"`
	StartedAt          time.Time           `bson:"started_at" json:"started_at"`
	Deadline           time.Time           `bson:"deadline" json:"-"`
	NextAttemptAt      *time.Time          `bson:"next_attempt_at,omitempty" json:"next_attempt_at,omitempty"`
	RetryAvailableAt   *time.Time          `bson:"retry_available_at,omitempty" json:"-"`
	Failure            *CatalogFailure     `bson:"failure,omitempty" json:"failure,omitempty"`
	Continuation       CatalogContinuation `bson:"continuation" json:"-"`
}

// Terminal results belong to their lookup target, not to every selector sharing
// this catalog. They are outcomes, not queued jobs or additional lease owners.
type CatalogTargetFailure struct {
	Refresh CatalogRefresh `bson:"refresh" json:"-"`
}

// RetryAt preserves the explicit cooldown independently of automatic retries.
func (r CatalogRefresh) RetryAt() *time.Time {
	if r.RetryAvailableAt != nil && (r.NextAttemptAt == nil || r.RetryAvailableAt.After(*r.NextAttemptAt)) {
		return r.RetryAvailableAt
	}
	return r.NextAttemptAt
}

type ComponentCatalog struct {
	ID            string                 `bson:"_id" json:"-"`
	FailedTargets []CatalogTargetFailure `bson:"failed_targets,omitempty" json:"-"`
	Key           ComponentCatalogKey    `bson:"key" json:"-"`
	Revision      int64                  `bson:"revision" json:"revision"`
	Releases      []ComponentRelease     `bson:"releases" json:"-"`
	Latest        *ComponentLatest       `bson:"latest,omitempty" json:"latest,omitempty"`
	Complete      bool                   `bson:"complete" json:"complete"`
	// HistoryLimited: the last complete scan ended at the provider's history
	// ceiling, so Releases cover only the newest window plus saved releases.
	HistoryLimited bool           `bson:"history_limited,omitempty" json:"-"`
	PublishedAt    *time.Time     `bson:"published_at,omitempty" json:"published_at,omitempty"`
	FullScanAt     *time.Time     `bson:"full_scan_at,omitempty" json:"full_scan_at,omitempty"`
	Refresh        CatalogRefresh `bson:"refresh" json:"refresh"`
}

// ComponentCatalogState is how far a catalog is, without its releases.
type ComponentCatalogState struct {
	Revision int64
	Phase    string
	// Attempts tells a repeated failure from an unchanged wait.
	Attempts int64
}

func (c ComponentCatalog) Fresh(now time.Time) bool {
	return c.Latest != nil && now.Before(c.Latest.ValidUntil)
}

// ForLookup projects only the failure of this target. A different target's
// terminal outcome cannot fail this lookup; its active work can still be joined.
func (c ComponentCatalog) ForLookup(exact string) ComponentCatalog {
	if c.Refresh.Continuation.Exact == exact {
		return c
	}
	for _, target := range c.FailedTargets {
		if target.Refresh.Continuation.Exact == exact {
			c.Refresh = target.Refresh
			return c
		}
	}
	if c.Refresh.Phase == CatalogFailed {
		c.Refresh = CatalogRefresh{Phase: CatalogIdle, Generation: c.Refresh.Generation}
	}
	return c
}

func (c ComponentCatalog) ForSelector(selector environment.Selector) ComponentCatalog {
	exact := ""
	if selector.Kind == environment.SelectExact {
		exact = selector.Version
	}
	return c.ForLookup(exact)
}

type CatalogRequest struct {
	Action             string    `json:"action"`
	ExpectedGeneration int64     `json:"expected_generation,omitempty"`
	Exact              string    `json:"-"`
	RefreshBefore      time.Time `json:"-"` // Startup refreshes fresh observations older than this.
}

type CatalogHistoryProgress struct {
	Pages   int  `json:"pages"`
	Scanned bool `json:"scanned"`
}
type ComponentVersionResult struct {
	HistoryProgress   CatalogHistoryProgress `json:"history_progress"`
	ServerTime        time.Time              `json:"server_time"`
	Versions          []MiseVersion          `json:"versions"`
	SavedReleaseCount int                    `json:"saved_release_count"`
	LatestVersion     *string                `json:"latest_version"`
	Revision          int64                  `json:"catalog_revision"`
	Complete          bool                   `json:"complete"`
	Fresh             bool                   `json:"fresh"`
	PublishedAt       *time.Time             `json:"published_at"`
	Latest            *ComponentLatest       `json:"latest"`
	Refresh           CatalogRefresh         `json:"refresh"`
	RetryAfterMS      int64                  `json:"retry_after_ms"`
	Total             *int                   `json:"total_count,omitempty"`
	NextPage          *int                   `json:"next_page"`
	CheckedAt         time.Time              `json:"checked_at"`
	Backend           string                 `json:"backend,omitempty"`
}

type ComponentCatalogRepository interface {
	ReadComponentCatalog(context.Context, ComponentCatalogKey) (ComponentCatalog, error)
	RequestComponentCatalog(context.Context, ComponentCatalogKey, CatalogRequest, time.Time) (ComponentCatalog, error)
}

type ComponentCatalogWorkerRepository interface {
	ComponentCatalogRepository
	ClaimComponentCatalog(context.Context, string, string, time.Time, time.Duration) (ComponentCatalog, bool, error)
	PublishComponentCatalogChunk(context.Context, ComponentCatalog, CatalogChunk, time.Time) (bool, error)
	FailComponentCatalog(context.Context, ComponentCatalog, CatalogFailure, time.Time) (bool, error)
}

type CatalogChunk struct {
	Releases     []ComponentRelease
	Latest       *ComponentLatest
	Continuation CatalogContinuation
	Complete     bool
	ExactOnly    bool
	Failure      *CatalogFailure
	CoreReleases []Release
}

type CatalogDiscoverer interface {
	DiscoverComponentChunk(context.Context, ComponentCatalog, time.Time) (CatalogChunk, error)
}

// UpstreamRetryDelay applies to consecutive failures of an external source.
// The caller persists the due time so polling and restarts cannot move it.
func UpstreamRetryDelay(failures int64, hint time.Duration) time.Duration {
	return upstreamRetryDelay(failures, hint, rand.Float64())
}

func upstreamRetryDelay(failures int64, hint time.Duration, jitter float64) time.Duration {
	steps := [...]time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}
	delay := steps[max(1, min(failures, int64(len(steps))))-1]
	return max(hint, min(time.Hour, delay+time.Duration(float64(delay)*0.1*jitter)))
}

func MergeComponentReleases(previous, incoming []ComponentRelease) ([]ComponentRelease, error) {
	items := make(map[string]ComponentRelease, len(previous)+len(incoming))
	for _, r := range previous {
		items[r.Version] = r
	}
	for _, r := range incoming {
		if strings.TrimSpace(r.Version) == "" {
			return nil, errors.New("empty component release")
		}
		items[r.Version] = r
	}
	if len(items) > CatalogMaxRecords {
		return nil, errors.New("component catalog record limit exceeded")
	}
	versions := make([]MiseVersion, 0, len(items))
	for version := range items {
		versions = append(versions, MiseVersion{Version: version})
	}
	versions = rankedVersions(versions, "")
	out := make([]ComponentRelease, 0, len(items))
	for _, v := range versions {
		out = append(out, items[v.Version])
	}
	return out, nil
}

var ErrCatalogPending = errors.New("component catalog refresh is pending")

// Admission authority belongs to the original observation, never reconcile time.
func ResolveComponentSelector(c ComponentCatalog, selector environment.Selector, now time.Time) (ComponentRelease, time.Time, error) {
	component := ""
	if c.Key.Kind != "" {
		component = c.Key.Kind + ":" + c.Key.ID
	}
	if err := selector.Validate(); err != nil {
		return ComponentRelease{}, time.Time{}, preparationError("invalid_version_selector", preparationStageResolving, component, err)
	}
	if selector.Kind == environment.SelectLatest {
		if c.Fresh(now) {
			return c.Latest.Release, c.Latest.ValidUntil, nil
		}
	} else {
		for _, release := range c.Releases {
			if release.Version == selector.Version {
				return release, time.Time{}, nil
			}
		}
	}
	refresh := c.ForSelector(selector).Refresh
	if refresh.Phase == CatalogFailed && (refresh.Failure == nil || !refresh.Failure.Retryable) {
		return ComponentRelease{}, time.Time{}, catalogPreparationError(component, refresh.Failure)
	}
	return ComponentRelease{}, time.Time{}, ErrCatalogPending
}

// ScheduledRefreshDue recovers retryable failures parked by older workers and
// the permanent failures a migration below reopens. Current transient failures
// stay in retry_wait and keep their generation.
func (r CatalogRefresh) ScheduledRefreshDue(now time.Time) bool {
	if r.Phase != CatalogFailed || r.Failure == nil || !r.Failure.Retryable && !migratedCatalogFailure(*r.Failure) {
		return false
	}
	at := r.Failure.OccurredAt.Add(upstreamRetryDelay(r.Failures, r.Failure.RetryAfter, 0))
	if r.NextAttemptAt != nil {
		at = *r.NextAttemptAt
	}
	if r.ScheduledRefreshAt != nil {
		at = *r.ScheduledRefreshAt
	}
	return !r.Failure.OccurredAt.IsZero() && !now.Before(at)
}

// catalogFailureMigrations reopen permanent failures that older workers
// recorded and current adapters no longer treat as permanent. Each predicate
// lives with its adapter and documents when it can be removed. Failure backoff
// bounds any repeat.
var catalogFailureMigrations = []func(CatalogFailure) bool{dockerHubCeilingDenialMigration}

func migratedCatalogFailure(f CatalogFailure) bool {
	for _, migrated := range catalogFailureMigrations {
		if migrated(f) {
			return true
		}
	}
	return false
}
