package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"log/slog"
	"sort"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
)

const codexPlainTUIUnverified = "Codex plain TUI capability is unverified"

type environmentProfileWorkerRepository interface {
	ClearEnvironmentFrozenInputCAS(context.Context, string, int64, string) (bool, error)
	ClaimEnvironmentPreparation(context.Context, environment.Profile, string, string, string, time.Time) (environment.PreparationWork, bool, error)
	FinishEnvironmentPreparation(context.Context, environment.Profile, environment.PreparationWork, *Failure, time.Time) (bool, error)
	ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error)
	SetEnvironmentDesiredCAS(context.Context, string, int64, environment.Resolution, time.Time) (bool, error)
	CompleteEnvironmentResolutionCAS(context.Context, string, int64, string, environment.Resolution, time.Time) (bool, error)
	FailEnvironmentResolutionCAS(context.Context, environment.Profile, string, time.Time) (bool, error)
	MarkEnvironmentRetryScheduledCAS(context.Context, string, int64, int64, string, time.Time) (bool, error)
	Artifact(context.Context, string) (Artifact, error)
}

func (w *Worker) reconcileEnvironmentProfile(ctx context.Context, repository environmentProfileWorkerRepository, profile environment.Profile, versions map[string]ComponentCatalog) (resultErr error) {
	var work *environment.PreparationWork
	var releasePreparation func()
	acquire := func(stage string) (bool, error) {
		prepared, release, acquired, err := w.acquireProfilePreparation(ctx, profile.ID, stage)
		if err == nil && acquired {
			ctx = prepared
			if releasePreparation == nil {
				releasePreparation = release
			}
		}
		return acquired, err
	}
	finishStep := func(failure *Failure) error {
		if work == nil {
			return nil
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		_, err := repository.FinishEnvironmentPreparation(cleanup, profile, *work, failure, w.now().UTC())
		work = nil
		return err
	}
	defer func() {
		if releasePreparation != nil {
			defer releasePreparation()
		}
		if work != nil {
			var failure *Failure
			if resultErr != nil {
				f := classifyFailure(resultErr, work.Stage, Artifact{})
				failure = &f
			}
			resultErr = errors.Join(resultErr, finishStep(failure))
		}
	}()
	// Preparation builds and verifies the target: the pending candidate when
	// there is one, otherwise the live definition.
	definition := profile.TargetDefinition()
	validUntil := time.Time{}
	resolve := func(kind, id string, selector environment.Selector) (ComponentRelease, error) {
		release, authority, err := ResolveComponentSelector(versions[kind+":"+id], selector, w.now())
		if !authority.IsZero() && (validUntil.IsZero() || authority.Before(validUntil)) {
			validUntil = authority
		}
		return release, err
	}
	failed := func(err error, reason string) error {
		if errors.Is(err, ErrCatalogPending) {
			preparetrace.Reason(ctx, "catalog_pending")
			return nil
		}
		_, storeErr := repository.FailEnvironmentResolutionCAS(ctx, profile, reason, w.now().UTC())
		return storeErr
	}
	var browser *environment.BrowserChoice
	var browserPackage, browserLock []byte
	var browserRelease ComponentRelease
	if choice := definition.Browser; choice != nil {
		release, err := resolve("browser", choice.ID, choice.Selector)
		if err != nil {
			return failed(err, "Playwright versions could not be resolved")
		}
		browserRelease = release
		frozen := *choice
		frozen.Version = release.Version
		frozen.Integrity = release.Integrity
		browser = &frozen
	}
	installer, err := WorkspaceInstallerIdentity(w.config.Service.Platform)
	if err != nil {
		return err
	}
	selected := make([]environment.Tool, 0, len(definition.Tools))
	for _, choice := range definition.Tools {
		release, err := resolve("tools", choice.ID, choice.Selector)
		if err != nil {
			return failed(err, "Versions could not be resolved for "+choice.ID)
		}
		selected = append(selected, environment.Tool{ID: choice.ID, Version: release.Version, Backend: release.Backend, SourceIdentity: release.SourceIdentity, SourceDigest: release.Integrity, CatalogRev: versions["tools:"+choice.ID].Revision})
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].ID < selected[j].ID })
	services := make([]environment.Service, 0, len(definition.Services))
	for _, choice := range definition.Services {
		release, err := resolve("services", choice.ID, choice.Selector)
		if err != nil {
			return failed(err, "Service versions could not be resolved for "+choice.ID)
		}
		if release.IndexDigest == "" || release.PlatformDigest == "" {
			return errors.New("service catalog identity is incomplete")
		}
		services = append(services, environment.Service{ID: choice.ID, Version: release.Version, Image: "docker.io/library/" + choice.ID + "@" + release.IndexDigest, PlatformDigest: release.PlatformDigest, MongoMode: choice.MongoMode})
	}
	sort.Slice(services, func(i, j int) bool { return services[i].ID < services[j].ID })
	var resolution environment.Resolution
	var input []byte
	var reused *Artifact
	observation := workspaceRuntimeObservation{}
	previous := profile.Desired
	contract := WorkspaceBuildContract()
	matches := previous != nil && previous.Platform == w.config.Service.Platform && previous.InstallerIdentity == installer && previous.BuildContract == contract && sameEnvironmentTools(previous.Tools, selected) && sameEnvironmentBrowser(previous.Browser, browser)
	sameBase := matches && previous.BaseImage == w.config.Service.BaseImage
	if matches && !sameBase {
		candidate, err := w.workspaceReuseCandidate(ctx, repository, profile)
		if err != nil {
			return err
		}
		if candidate != nil {
			presence := workspacePresenceKey{
				worker: w.id, base: w.config.Service.BaseImage, identity: previous.RuntimeIdentity,
				ref:                  artifact.Ref{BuildKey: candidate.BuildKey, Generation: candidate.Generation, LocalImage: candidate.LocalImage},
				verificationRevision: candidate.VerificationRevision,
			}
			if presence.confirmed(w.now()) {
				reused = candidate
			} else {
				// The live Engine lookup and runtime export use the same capacity
				// as a build. Keep the reservation if the profile needs to rebuild.
				preparetrace.Target(ctx, previous.WorkspaceBuildKey, previous.ArtifactGeneration)
				if acquired, err := acquire("runtime_identity"); err != nil || !acquired {
					return err
				}
				observation, err = w.observeWorkspaceReuse(ctx, presence)
				if err != nil || observation.outcome == "deferred" {
					if err == nil {
						preparetrace.Reason(ctx, "runtime_reuse_deferred")
					}
					return err
				}
				if observation.outcome == "reused" {
					reused = candidate
				}
			}
		}
	}
	if sameBase || reused != nil {
		resolution = *previous
		input = profile.FrozenInput
		resolution.Services = services
		resolution.Browser = browser
		resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, err = resolution.Identity()
		if err != nil {
			return err
		}
	} else {
		identity := environment.Resolution{Tools: selected, Browser: browser, Platform: w.config.Service.Platform, BaseImage: w.config.Service.BaseImage, BuildContract: contract, InstallerIdentity: installer}
		target, _, err := identity.Identity()
		if err != nil {
			return err
		}

		const stage = "freezing_inputs"
		preparetrace.Stage(ctx, stage)
		preparetrace.Target(ctx, target, 0)
		if profilePreparationParked(profile, stage, target) {
			preparetrace.Reason(ctx, "parked")
			return nil
		}
		if acquired, err := acquire(stage); err != nil || !acquired {
			return err
		}
		claimed, ok, err := repository.ClaimEnvironmentPreparation(ctx, profile, stage, target, w.id, w.now().UTC())
		if err != nil || !ok {
			if err == nil {
				preparetrace.Reason(ctx, "claim_declined")
			}
			return err
		}
		work = &claimed
		freezeCtx, stopFreeze := context.WithTimeout(ctx, min(4*time.Minute, claimed.Deadline.Sub(w.now())))
		defer stopFreeze()
		if browser != nil {
			if w.config.Browser == nil {
				return errors.New("browser lock freezer unavailable")
			}
			frozen, packageJSON, lock, err := w.config.Browser.FreezeRecord(freezeCtx, *browser, browserRelease)
			if err != nil {
				return &ClassifiedError{Class: FailureInfrastructure, Code: "browser_freeze_failed", Stage: "freezing_inputs", Message: "Playwright package lock could not be frozen.", Err: err}
			}
			browser = &frozen
			browserPackage = packageJSON
			browserLock = lock
		}
		frozen, err := w.config.Mise.FreezeInput(freezeCtx, selected, w.config.Service.Platform)
		if err != nil {
			class, code, message := FailureInfrastructure, "tool_freeze_failed", "The selected tool versions could not be frozen."
			var mise *MiseCommandError
			if errors.As(err, &mise) {
				switch mise.Kind {
				case miseFailureDependency, miseFailureLaunch:
					class, code, message = FailureConfiguration, "executor_unavailable", "The workspace tool executor could not freeze the selected versions."
				case miseFailureUnsupported:
					class, code, message = FailureConfiguration, "tool_version_unsupported", "The selected Python version is not available for this workspace platform."
				}
			}
			return &ClassifiedError{Class: class, Code: code, Stage: "freezing_inputs", Message: message, Err: err}
		}
		frozen.BrowserPackage, frozen.BrowserLock = browserPackage, browserLock
		input, err = json.Marshal(frozen)
		if err != nil {
			return err
		}
		// The observation is optional for a new build. Leave time to save the
		// already frozen inputs even if the Engine does not answer the probe.
		if deadline, bounded := ctx.Deadline(); observation.identity == "" && observation.outcome != "fallback" && (!bounded || time.Until(deadline) > workspaceRuntimeProbeTimeout+workspaceRuntimeSaveReserve) {
			observation, err = w.workspaceRuntimeIdentity(ctx, workspacePresenceKey{})
			if err != nil {
				return err
			}
			if observation.reason != "" {
				observation.outcome = "fallback"
				w.logWorkspaceRuntimeDecision(ctx, observation, target)
			}
		}
		resolution = environment.Resolution{ResolvedAt: w.now().UTC(), Platform: w.config.Service.Platform, BaseImage: w.config.Service.BaseImage, BuildContract: contract, InstallerIdentity: installer, Tools: selected, Browser: browser, Services: services, BuildInputDigest: sha256Hex(input), RuntimeIdentity: observation.identity}
		resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, err = resolution.Identity()
		if err != nil {
			return err
		}
	}
	// Exact-only profiles have no mutable-alias deadline. Latest profiles keep
	// the earliest actual catalog observation, including services and browsers.
	resolution.ResolvedAt = w.now().UTC()
	resolution.ValidUntil = validUntil
	resolution.FrozenInput = input
	resolution.ObservedDesiredAt = nil
	resolution.ObservedDesiredFingerprint = ""
	resolution.ObservedDesiredValidUntil = time.Time{}
	if profile.Desired != nil {
		observed := profile.Desired.ResolvedAt
		resolution.ObservedDesiredAt = &observed
		resolution.ObservedDesiredFingerprint = profile.Desired.EnvironmentFingerprint
		resolution.ObservedDesiredValidUntil = profile.Desired.ValidUntil
	}
	if work != nil {
		resolution.PreparationOwner = work.Claimant
		resolution.PreparationFence = work.Fence
	}
	preparetrace.Target(ctx, resolution.WorkspaceBuildKey, 0)
	if profile.Desired == nil || profile.Desired.EnvironmentFingerprint != resolution.EnvironmentFingerprint || !profile.Desired.ValidUntil.Equal(resolution.ValidUntil) {
		applied, err := repository.SetEnvironmentDesiredCAS(ctx, profile.ID, profile.Revision, resolution, w.now().UTC())
		if err != nil || !applied {
			if err == nil {
				preparetrace.Reason(ctx, "desired_cas_declined")
			}
			return err
		}
	} else {
		resolution.ResolvedAt = profile.Desired.ResolvedAt
	}
	if len(input) != 0 {
		priority := 60
		if profile.ID != environment.DefaultProfileID {
			priority = 70
		}
		artifact := Artifact{Kind: ArtifactWorkspaceEnvironment, BuildKey: resolution.WorkspaceBuildKey, Environment: &resolution, Platform: resolution.Platform, BaseImage: resolution.BaseImage, BuildInput: input, BuildInputDigest: resolution.BuildInputDigest, Priority: priority, Status: ArtifactQueued}
		if _, _, err := w.repository.EnsureArtifact(ctx, artifact, w.config.MaxQueued); err != nil {
			if errors.Is(err, ErrPreparationCapacity) {
				preparetrace.Reason(ctx, "queue_capacity")
				return nil
			}
			return err
		}
		if _, err := repository.ClearEnvironmentFrozenInputCAS(ctx, profile.ID, profile.Revision, resolution.EnvironmentFingerprint); err != nil {
			return err
		}
	}
	if err := finishStep(nil); err != nil {
		return err
	}
	resolution.PreparationOwner = ""
	resolution.PreparationFence = 0
	return w.publishEnvironmentProfile(ctx, repository, profile, resolution, reused)
}

func (w *Worker) workspaceRuntimeIdentity(parent context.Context, old workspacePresenceKey) (workspaceRuntimeObservation, error) {
	if err := parent.Err(); err != nil {
		return workspaceRuntimeObservation{}, err
	}
	builder, ok := w.builder.(interface {
		workspaceRuntimeIdentity(context.Context, context.Context, workspaceRuntimeRequest) (workspaceRuntimeObservation, error)
	})
	if !ok {
		return workspaceRuntimeObservation{outcome: "fallback", reason: "runtime_probe_unavailable"}, nil
	}
	deadline := time.Now().Add(workspaceRuntimeProbeTimeout)
	if end, bounded := parent.Deadline(); bounded && end.Add(-workspaceRuntimeSaveReserve).Before(deadline) {
		deadline = end.Add(-workspaceRuntimeSaveReserve)
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	if ctx.Err() != nil {
		return workspaceRuntimeObservation{outcome: "deferred"}, parent.Err()
	}
	request := workspaceRuntimeRequest{platform: w.config.Service.Platform, base: w.config.Service.BaseImage, now: w.now}
	if old.ref != (artifact.Ref{}) {
		request.worker = w.id
	}
	probe, err := builder.workspaceRuntimeIdentity(parent, ctx, request)
	if err != nil || old.ref == (artifact.Ref{}) || probe.outcome == "fallback" {
		return probe, err
	}
	if probe.outcome == "deferred" {
		// An actual export failure can still leave enough time to prove
		// that the old image is missing. A cached deferral does no inspection.
		if probe.reason != "" && probe.reason != workspaceRuntimeEngineUnavailable && ctx.Err() == nil {
			if reason, _ := w.inspectReusableWorkspace(ctx, old.ref.LocalImage); reason != "" {
				probe.outcome, probe.reason = "fallback", reason
			}
		}
		return probe, parent.Err()
	}
	if probe.identity != old.identity {
		probe.outcome, probe.reason = "fallback", "runtime_changed"
		return probe, nil
	}
	key := workspaceRuntimeAttemptKey{image: old.ref, verificationRevision: old.verificationRevision}
	inspection, err := observeWorkspaceRuntime(parent, ctx, key, w.now, func() (string, string, bool) {
		reason, err := w.inspectReusableWorkspace(ctx, old.ref.LocalImage)
		if err != nil {
			return "", "runtime_old_image_inspect_failed", false
		}
		return "", reason, reason != ""
	})
	inspection.engine = probe.engine
	inspection.identity = probe.identity
	return inspection, err
}

// workspaceReuseCandidate checks the stored proof of the previous generation.
func (w *Worker) workspaceReuseCandidate(ctx context.Context, repository environmentProfileWorkerRepository, profile environment.Profile) (*Artifact, error) {
	desired, ready := profile.Desired, profile.Ready
	if desired.RuntimeIdentity == "" || ready == nil || ready.RuntimeIdentity != desired.RuntimeIdentity ||
		profile.PendingDefinition != nil || profile.RetryRequested || len(profile.FrozenInput) != 0 || profile.Status == "failed" ||
		desired.WorkspaceBuildKey != ready.WorkspaceBuildKey || !profile.ReleaseEligible(w.now()) {
		return nil, nil
	}
	a, err := repository.Artifact(ctx, desired.WorkspaceBuildKey)
	if errors.Is(err, session.ErrToolUnavailable) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.Status != ArtifactReady || a.Kind != ArtifactWorkspaceEnvironment || a.CleanupPending ||
		a.BuildKey != desired.WorkspaceBuildKey || a.Generation != ready.ArtifactGeneration ||
		a.LocalImage != ready.LocalImage || a.Image != ready.WorkspaceImage ||
		a.BaseImage != desired.BaseImage || a.Platform != desired.Platform || a.BuildInputDigest != desired.BuildInputDigest ||
		a.Environment == nil || a.Environment.BuildContract != desired.BuildContract ||
		validateBuildResult(a, a.Image, a.Evidence) != nil {
		return nil, nil
	}
	proof, _ := ParseArtifactEvidence(a.Evidence)
	if proof.LocalImage != a.LocalImage {
		return nil, nil
	}
	for _, tool := range desired.Tools {
		if tool.ID == "codex" && (proof.Codex == nil || proof.Codex.PlainTUI.Status != CapabilityVerified) {
			return nil, nil
		}
	}
	return &a, nil
}

func (w *Worker) observeWorkspaceReuse(ctx context.Context, presence workspacePresenceKey) (workspaceRuntimeObservation, error) {
	observation, err := w.workspaceRuntimeIdentity(ctx, presence)
	if err != nil {
		return observation, err
	}
	if observation.outcome == "" {
		presence.remember(w.now())
		observation.outcome, observation.reason = "reused", "runtime_matches"
	}
	w.logWorkspaceRuntimeDecision(ctx, observation, presence.ref.BuildKey)
	return observation, nil
}

func (w *Worker) inspectReusableWorkspace(ctx context.Context, image artifact.LocalImage) (string, error) {
	inspector, ok := w.builder.(interface {
		InspectLocalImage(context.Context, artifact.LocalImage) error
	})
	if !ok {
		return "runtime_old_image_inspect_unavailable", nil
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := inspector.InspectLocalImage(bounded, image)
	var classified *ClassifiedError
	if errors.As(err, &classified) && classified.Stage == "local_image_verification" &&
		(classified.Code == "artifact_image_missing" || classified.Code == "artifact_engine_mismatch") {
		return classified.Code, nil
	}
	return "", err
}

func (w *Worker) logWorkspaceRuntimeDecision(ctx context.Context, observation workspaceRuntimeObservation, key string) {
	if observation.reason != "" {
		slog.InfoContext(ctx, "Workspace runtime reuse decision", "event", "workspace_runtime_reuse",
			"outcome", observation.outcome, "reason_code", observation.reason, "attempts", observation.attempts,
			"base", diagnostics.ID(w.config.Service.BaseImage), "engine", diagnostics.ID(observation.engine),
			"platform", diagnostics.ID(w.config.Service.Platform), "artifact_key", diagnostics.ID(key))
	}
}

func sameEnvironmentTools(a, b []environment.Tool) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index].ID != b[index].ID || a[index].Version != b[index].Version || a[index].Backend != b[index].Backend || a[index].SourceIdentity != b[index].SourceIdentity || a[index].SourceDigest != b[index].SourceDigest {
			return false
		}
	}
	return true
}

func sameEnvironmentBrowser(a, b *environment.BrowserChoice) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.ID == b.ID && a.Version == b.Version && a.Integrity == b.Integrity
}

// Avoid reserving a slot for a parked target. The claim still checks the
// current work and Retry intent before making any mutation.
func profilePreparationParked(profile environment.Profile, stage, target string) bool {
	work := profile.Work
	if work == nil || work.Stage != stage || work.Target != target {
		return false
	}
	retry := profile.RetryRequested && profile.RetryWorkFence == work.Fence
	return work.Phase == "idle" || work.Phase == "failed" && !retry
}

type profilePublicationOutcome string

const (
	profilePublicationDeferred    profilePublicationOutcome = "deferred"
	profilePublicationUnconfirmed profilePublicationOutcome = "unconfirmed"
	profilePublicationStale       profilePublicationOutcome = "stale_rejected"
	profilePublicationSucceeded   profilePublicationOutcome = "published"
)

func (w *Worker) publishEnvironmentProfile(ctx context.Context, repository environmentProfileWorkerRepository, profile environment.Profile, resolution environment.Resolution, reused *Artifact) error {
	var artifact Artifact
	if reused != nil {
		artifact = *reused
	} else {
		var err error
		artifact, err = repository.Artifact(ctx, resolution.WorkspaceBuildKey)
		if err != nil {
			if errors.Is(err, session.ErrToolUnavailable) {
				preparetrace.Reason(ctx, "artifact_absent")
				return nil
			}
			return err
		}
	}
	preparetrace.Target(ctx, artifact.BuildKey, artifact.Generation)
	if artifact.Kind != ArtifactWorkspaceEnvironment || artifact.Environment == nil || artifact.BuildKey != resolution.WorkspaceBuildKey {
		return errors.New("workspace artifact does not match profile resolution")
	}
	if profile.RetryRequested && profile.RetryWorkFence == 0 && (artifact.Status != ArtifactFailed || profile.RetryArtifactGeneration != artifact.Generation || profile.RetryFingerprint != resolution.EnvironmentFingerprint) {
		if _, err := repository.MarkEnvironmentRetryScheduledCAS(ctx, profile.ID, profile.Revision, profile.RetrySequence, resolution.EnvironmentFingerprint, w.now().UTC()); err != nil {
			return err
		}
	}
	retryTargets := profile.RetryRequested && profile.RetryFingerprint == resolution.EnvironmentFingerprint && profile.RetryArtifactGeneration == artifact.Generation
	if artifact.EvictionRemoving() {
		preparetrace.Reason(ctx, "artifact_evicting")
		// Cleanup still owns this attempt: preparation resumes after the
		// removal is confirmed. A profile Retry of this generation is the same
		// Retry as the operator's: it reopens a blocked or interrupted cleanup
		// of the same attempt with a fresh budget. While that cleanup is still
		// pending the Retry waits; once the removal is confirmed the released
		// artifact is prepared again below and the Retry is consumed.
		if retryTargets {
			return w.retryEnvironmentArtifact(ctx, repository, profile, resolution, artifact)
		}
		return nil
	}
	if artifact.Evicted() {
		// The Desired root asks for a released artifact: prepare it again now.
		// It did not fail, so the profile is not marked failed.
		requeue, ok := w.repository.(interface {
			RequeueEvictedArtifact(context.Context, string, int64, int) (Artifact, error)
		})
		if !ok {
			return errors.New("artifact requeue is unavailable")
		}
		if _, err := requeue.RequeueEvictedArtifact(ctx, artifact.BuildKey, artifact.Generation, w.config.MaxQueued); err != nil && !errors.Is(err, ErrRetryConflict) && !errors.Is(err, ErrPreparationCapacity) {
			return err
		}
		return nil
	}
	if artifact.Status == ArtifactFailed {
		if retryTargets {
			return w.retryEnvironmentArtifact(ctx, repository, profile, resolution, artifact)
		}
		if !profile.RetryRequested {
			if retried, err := w.autoRetryFailedArtifact(ctx, artifact); retried || err != nil {
				return err
			}
		}
		reason := artifact.Failure
		_, err := repository.FailEnvironmentResolutionCAS(ctx, profile, reason, w.now().UTC())
		return err
	}
	if artifact.Status != ArtifactReady {
		preparetrace.Reason(ctx, "artifact_not_ready")
		return nil
	}
	if err := validateBuildResult(artifact, artifact.Image, artifact.Evidence); err != nil {
		return fmt.Errorf("ready artifact verification failed: %w", err)
	}
	proof, _ := ParseArtifactEvidence(artifact.Evidence)
	for _, tool := range resolution.Tools {
		if tool.ID == "codex" && (proof.Codex == nil || proof.Codex.PlainTUI.Status != CapabilityVerified) {
			_, err := repository.FailEnvironmentResolutionCAS(ctx, profile, codexPlainTUIUnverified, w.now().UTC())
			return err
		}
		if tool.ID == "codex" {
			applyCodexEnvironmentBinding(&resolution, proof)
		}
	}
	// A metadata or selector update for an already-serving artifact does not
	// require another sandbox. A new image, generation, or service set does.
	sameRelease := profile.Ready != nil && profile.Ready.LocalImage == artifact.LocalImage &&
		profile.Ready.EnvironmentFingerprint == resolution.EnvironmentFingerprint &&
		(profile.Ready.ArtifactGeneration == 0 || profile.Ready.ArtifactGeneration == artifact.Generation)
	if sameRelease && profile.PublishedDefinition == profile.TargetDefinition().PublicationDefinition() &&
		profile.ReadyForCreate(w.now()) && profile.Ready.ValidUntil.Equal(resolution.ValidUntil) {
		preparetrace.Reason(ctx, "already_current")
		return nil
	}
	resolution.WorkspaceImage = artifact.Image
	resolution.LocalImage = artifact.LocalImage
	resolution.ArtifactGeneration = artifact.Generation
	publicationOutcome := profilePublicationUnconfirmed
	defer func() {
		if publicationOutcome == profilePublicationDeferred {
			return
		}
		level := slog.LevelInfo
		if publicationOutcome == profilePublicationUnconfirmed {
			level = slog.LevelWarn
		}
		attrs := profileLogIdentity(profile, resolution.EnvironmentFingerprint, artifact)
		attrs = append(attrs, slog.String("event", "environment_profile_publication"), slog.String("outcome", string(publicationOutcome)))
		slog.LogAttrs(ctx, level, "Environment profile publication", attrs...)
	}()
	if sameRelease {
		// Desired is already a stored retention root. Only metadata of an
		// already-serving image and service set can take this path.
		outcome, err := w.confirmExact(ctx, artifact)
		if err != nil {
			return err
		}
		if outcome != ArtifactConfirmed {
			publicationOutcome = profilePublicationStale
			return nil
		}
		published, err := repository.CompleteEnvironmentResolutionCAS(ctx, profile.ID, profile.Revision, resolution.EnvironmentFingerprint, resolution, w.now().UTC())
		if err != nil {
			return err
		}
		if !published {
			publicationOutcome = profilePublicationStale
			return nil
		}
	} else {
		outcome, err := w.confirmEnvironmentCandidate(ctx, repository, profile, resolution)
		publicationOutcome = outcome
		if err != nil || outcome != profilePublicationSucceeded {
			return err
		}
	}
	publicationOutcome = profilePublicationSucceeded
	if profile.Ready == nil || profile.Ready.LocalImage != resolution.LocalImage {
		// The replaced release may have lost its last root.
		w.requestRetention(ctx, "profile_published")
	}
	return nil
}

// retryEnvironmentArtifact applies a profile Retry to the failed artifact of
// its generation through the store's Retry, which also reopens the cleanup of
// an unfinished removal, and then marks the Retry scheduled. A conflict leaves
// the Retry pending for a later pass.
func (w *Worker) retryEnvironmentArtifact(ctx context.Context, repository environmentProfileWorkerRepository, profile environment.Profile, resolution environment.Resolution, artifact Artifact) error {
	retryRepository, ok := w.repository.(ArtifactRetryRepository)
	if !ok {
		return errors.New("artifact retry repository is unavailable")
	}
	operationID := fmt.Sprintf("environment-retry:%s:%d:%d", profile.ID, profile.Revision, profile.RetrySequence)
	if _, err := retryRepository.RetryArtifact(ctx, artifact.BuildKey, profile.RetryArtifactGeneration, operationID, w.config.MaxQueued); err != nil {
		if errors.Is(err, ErrRetryConflict) || errors.Is(err, ErrPreparationCapacity) {
			return nil
		}
		return err
	}
	_, err := repository.MarkEnvironmentRetryScheduledCAS(ctx, profile.ID, profile.Revision, profile.RetrySequence, resolution.EnvironmentFingerprint, w.now().UTC())
	return err
}

// autoRetryFailedArtifact requeues a failed candidate once its automatic retry
// time has passed. The profile keeps admitting its last verified release in
// the meantime; manual Retry remains available and uses its own receipt.
func (w *Worker) autoRetryFailedArtifact(ctx context.Context, artifact Artifact) (bool, error) {
	due, ok := ArtifactAutoRetryAt(artifact)
	if !ok || w.now().Before(due) {
		return false, nil
	}
	retryRepository, ok := w.repository.(ArtifactRetryRepository)
	if !ok {
		return false, nil
	}
	if _, err := retryRepository.RetryArtifact(ctx, artifact.BuildKey, artifact.Generation, artifactAutoRetryOperation(artifact), w.config.MaxQueued); err != nil {
		if errors.Is(err, ErrRetryConflict) || errors.Is(err, ErrPreparationCapacity) {
			return false, nil
		}
		return false, err
	}
	slog.Info("Failed environment candidate requeued", "event", "artifact_auto_retry", "outcome", "queued", "artifact_key", artifact.BuildKey, "artifact_generation", artifact.Generation, "reason_code", failureCode(artifact))
	return true, nil
}

func failureCode(artifact Artifact) string {
	if artifact.LastFailure == nil {
		return ""
	}
	return diagnostics.ID(artifact.LastFailure.Code)
}
