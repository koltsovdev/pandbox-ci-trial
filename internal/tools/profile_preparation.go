package tools

import (
	"encoding/json"
	"sort"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// ProjectProfilePreparation reports progress resolving a profile’s tool and service versions.
func ProjectProfilePreparation(profile environment.Profile, artifact *Artifact, catalogs map[string]ComponentCatalog, state WorkerState, now time.Time) (result environment.Profile) {
	defer func() { result = ProjectPreparationFailure(result, now).PublicAt(now) }()
	p := &environment.Preparation{ProfileRevision: profile.Revision, State: "queued", Stage: "resolving_versions", MaxAttempts: ArtifactMaxAttempts, ObservedAt: now, CatalogGenerations: map[string]int64{}}
	profile.Preparation = p
	fingerprint := ""
	if profile.Desired != nil {
		fingerprint = profile.Desired.EnvironmentFingerprint
		p.DesiredFingerprint = fingerprint
	}
	identity := []any{profile.ID, profile.Revision, fingerprint}
	dependencies := []string{}
	for key := range catalogs {
		dependencies = append(dependencies, key)
	}
	sort.Strings(dependencies)
	for _, key := range dependencies {
		c := catalogs[key]
		identity = append(identity, key, c.Refresh.Generation)
	}
	if artifact != nil {
		identity = append(identity, artifact.BuildKey, artifact.Generation, artifact.CycleStartedAt)
	}
	encoded, _ := json.Marshal(identity)
	p.Identity = sha256Hex(encoded)
	if profile.CandidateReady(now) && (artifact == nil || artifact.Status == ArtifactReady && profile.ReadyMatches(fingerprint, artifact.LocalImage, artifact.Generation)) {
		p.State = "ready"
		p.Stage = "ready"
		return profile
	}
	if artifact != nil && artifact.Status != ArtifactReady && profile.Ready != nil && artifact.BuildKey == profile.Ready.WorkspaceBuildKey {
		profile.Ready = nil
	}
	// Expired Latest must resolve again before a previously ready artifact can
	// imply current preparation, even when the workspace bytes happen to match.
	// Preparation describes the target: a pending candidate, else the live definition.
	definition := profile.TargetDefinition()
	unresolved := profile.UnitDesired == nil || definition.HasLatest() && !now.Before(profile.UnitDesired.ValidUntil)
	selectors := map[string]environment.Selector{}
	for _, item := range definition.Tools {
		selectors["tools:"+item.ID] = item.Selector
	}
	for _, item := range definition.Services {
		selectors["services:"+item.ID] = item.Selector
	}
	if item := definition.Browser; item != nil {
		selectors["browser:"+item.ID] = item.Selector
	}
	// A profile can wait for several catalogs. Pick its reported dependency
	// deterministically, with failures first and the latest cooldown among
	// failures, so an accepted Retry can schedule every failed dependency.
	var pending *CatalogRefresh
	var pendingSource string
	var pendingKey ComponentCatalogKey
	var pendingSelector environment.SelectorKind
	priority := func(phase string) int {
		switch phase {
		case CatalogFailed:
			return 4
		case CatalogRetryWait:
			return 3
		case CatalogRunning:
			return 2
		default:
			return 1
		}
	}
	if unresolved {
		for _, key := range dependencies {
			c := catalogs[key]
			if _, _, err := ResolveComponentSelector(c, selectors[key], now); err == nil {
				continue
			}
			refresh := c.ForSelector(selectors[key]).Refresh
			if refresh.Phase == CatalogFailed && refresh.Failure != nil && refresh.Failure.Retryable {
				refresh.Phase = CatalogRetryWait
				if refresh.ScheduledRefreshAt != nil {
					refresh.NextAttemptAt = refresh.ScheduledRefreshAt
				}
			}
			if refresh.Phase == CatalogFailed {
				p.CatalogGenerations[key] = refresh.Generation
			}
			laterCooldown := pending != nil && refresh.Phase == CatalogFailed && pending.Phase == CatalogFailed && refresh.RetryAt() != nil && (pending.RetryAt() == nil || refresh.RetryAt().After(*pending.RetryAt()))
			if pending == nil || priority(refresh.Phase) > priority(pending.Phase) || laterCooldown {
				pending = &refresh
				pendingSource = catalogSourceName(c.Key)
				pendingKey = c.Key
				pendingSelector = selectors[key].Kind
			}
		}
	}
	// Everything this projection waits on is a version lookup.
	p.Lookup = true
	if pending != nil {
		p.Component = componentMetadata(pendingKey.ID, pendingKey.Kind).Name
		// An exact pin already skips the latest lookup: the owner is told to
		// choose another version instead of to pin one.
		p.SelectorKind = string(pendingSelector)
		// Claims count page chunks. A resumed multi-page scan is still one
		// source attempt.
		p.Attempt = pending.Failures
		if pending.Phase == CatalogRunning || pending.Phase == CatalogQueued && pending.Attempts > 0 {
			p.Attempt++
		}
		p.ProgressRevision = pending.Fence
		if !pending.StartedAt.IsZero() {
			p.StageStartedAt = &pending.StartedAt
		}
		lastProgress := pending.ServedAt
		if pending.Failure != nil {
			p.ReasonCode = pending.Failure.Code
			p.Reason = pending.Failure.Message
			if pending.Failure.OccurredAt.After(lastProgress) {
				lastProgress = pending.Failure.OccurredAt
			}
			if failedAt := pending.Failure.OccurredAt; !failedAt.IsZero() {
				p.FailedAt = &failedAt
			}
		}
		if !lastProgress.IsZero() {
			p.LastProgressAt = &lastProgress
		}
		p.NextAttemptAt = pending.NextAttemptAt
		if pending.Phase == CatalogRunning || pending.Phase == CatalogRetryWait || pending.Phase == CatalogQueued && !pending.StartedAt.IsZero() {
			profile.Status, profile.Failure = "preparing", ""
		}
		switch pending.Phase {
		case CatalogFailed:
			p.State = "failed"
			p.RetryAvailableAt = pending.RetryAt()
			p.CanRetry = !profile.RetryRequested && (pending.RetryAt() == nil || !now.Before(*pending.RetryAt()))
			profile.Status = "failed"
			return profile
		case CatalogRetryWait:
			p.State = "retry_wait"
			p.Source = pendingSource
		case CatalogRunning:
			p.State = "running"
			if pending.LeaseUntil == nil || !now.Before(*pending.LeaseUntil) {
				p.State = "unknown"
				p.ReasonCode = "catalog_lease_expired"
				p.Reason = "The worker is resuming version discovery after an expired claim."
			}
		}
	}
	if profile.UnitDesired == nil && !profile.ReleaseEligible() && profile.Status == "failed" && profile.Failure != "" &&
		(unresolved || artifact != nil && artifact.Status == ArtifactReady) {
		p.State = "failed"
		p.Stage = "resolving_versions"
		if !unresolved {
			p.Stage = "service_images"
		}
		p.ReasonCode = "profile_preparation_failed"
		if profile.Failure == codexPlainTUIUnverified {
			p.Stage = "capability_probe"
			p.ReasonCode = "codex_plain_tui_unverified"
		}
		p.Reason = profile.Failure
		if failedAt := profile.UpdatedAt; !failedAt.IsZero() {
			p.FailedAt = &failedAt
		}
		available := profile.UpdatedAt.Add(ArtifactRetryCooldown)
		p.RetryAvailableAt = &available
		p.CanRetry = !profile.RetryRequested && !now.Before(available)
		return profile
	}
	if p.State == "queued" && (state.HeartbeatAt.IsZero() || now.Sub(state.HeartbeatAt) > WorkerLiveWindow) {
		p.State = "unknown"
		p.ReasonCode = "worker_unavailable"
		p.Reason = "The builder is not responding; checking preparation state."
	}
	return profile
}

// UpstreamWait is the persisted due time shared by work that needs a source.
type UpstreamWait struct {
	Source, Code, Reason string
	Due                  time.Time
}

func catalogSourceName(key ComponentCatalogKey) string {
	switch {
	case key.Kind == "services":
		return serviceImageSource
	case key.Kind == "browser" || key.ID == "codex" || key.ID == "claude":
		return browserLockSource
	case key.ID == "gitlab-cli":
		return "GitLab releases"
	default:
		return "mise versions"
	}
}
