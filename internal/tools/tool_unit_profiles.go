package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

const unitExportConflict = "The selected tools provide incompatible executables or environment settings. Edit the profile to choose a compatible set."

// ProjectToolComposition reports a unit target's progress. config supplies
// the pins that recognise Default's shipped first target.
func ProjectToolComposition(profile environment.Profile, rows map[string]ToolUnitJob, waits map[string]UpstreamWait, worker WorkerState, config ServiceConfig, now time.Time) environment.Profile {
	target := profile.UnitDesired
	p := &environment.Preparation{ProfileRevision: profile.Revision, DesiredFingerprint: target.EnvironmentFingerprint,
		State: "queued", Stage: "waiting_for_tools", ObservedAt: now}
	profile.Preparation = p
	identity := []any{profile.ID, profile.Revision, p.DesiredFingerprint}
	var active, sourceRow ToolUnitJob
	var source UpstreamWait
	priority := 0
	checked := *target.Composition
	checked.Units = make([]artifact.ToolUnit, 0, len(checked.Keys))
	for _, key := range target.Composition.Keys {
		row := rows[key]
		identity = append(identity, key, row.Generation)
		if unit := row.ReadyUnit(); unit != nil && row.Verification == target.Composition.Verification {
			checked.Units = append(checked.Units, *unit)
			continue
		}
		switch {
		case row.Status == ArtifactFailed && priority < 3:
			active, priority = row, 3
		case row.Status == ArtifactBuilding && priority < 2:
			active, priority = row, 2
		case priority == 0:
			active, priority = row, 1
		}
		if wait := waits[row.AcquisitionSource()]; wait.Due.After(source.Due) {
			source, sourceRow = wait, row
		}
	}
	encoded, _ := json.Marshal(identity)
	p.Identity = sha256Hex(encoded)
	allUnitsReady := len(checked.Units) == len(checked.Keys)
	if allUnitsReady && !checked.Ready() {
		p.State, p.Stage, p.ReasonCode, p.Reason = "failed", "failed", "tool_exports_conflict", unitExportConflict
		return profile.PublicAt(now)
	}
	if release := profile.PublishedComposition(); release != nil && release.EnvironmentFingerprint == target.EnvironmentFingerprint &&
		profile.PendingDefinition == nil && allUnitsReady &&
		(!profile.Definition.HasLatest() || currentRelease(profile, release, config, now) && currentRelease(profile, target, config, now)) {
		p.State, p.Stage = "ready", "ready"
		return profile.PublicAt(now)
	}
	p.Stage = first(active.Stage, p.Stage)
	p.Component = unitFailureSubject(active)
	if p.Stage == "waiting_for_builder" {
		p.Stage = "waiting_for_tools"
	}
	p.ArtifactGeneration, p.ProgressRevision = active.Generation, active.Generation
	p.Attempt, p.InfrastructureRetries = active.Failures, active.Failures
	if !active.UpdatedAt.IsZero() {
		p.LastProgressAt = &active.UpdatedAt
	}
	if active.LastFailure != nil {
		p.ReasonCode, p.Reason = active.LastFailure.Code, active.LastFailure.Message
		if failedAt := active.LastFailure.OccurredAt; !failedAt.IsZero() {
			p.FailedAt = &failedAt
		}
	}
	switch {
	case priority == 3:
		p.State, p.CanRetry = "failed", !profile.RetryRequested
		// Name the component, so the user knows which version to change.
		// Display only: Identity and Retry use keys and generations.
		if p.Reason != "" {
			p.Reason = unitFailureSubject(active) + " — " + p.Reason
		}
	case priority == 2:
		p.State = "running"
		p.Attempt++
		if active.LeaseUntil == nil || !now.Before(*active.LeaseUntil) {
			p.State, p.ReasonCode, p.Reason = "unknown", "unit_lease_expired", "The builder is resuming tool preparation."
		}
	case !source.Due.IsZero():
		// The reported delay belongs to the row whose source it is.
		p.State, p.Source, p.ReasonCode, p.Reason, p.NextAttemptAt = "retry_wait", source.Source, source.Code, source.Reason, &source.Due
		p.Component = unitFailureSubject(sourceRow)
		// The failure time belongs to the unit this wait names.
		p.FailedAt = nil
		if sourceRow.LastFailure != nil && !sourceRow.LastFailure.OccurredAt.IsZero() {
			failedAt := sourceRow.LastFailure.OccurredAt
			p.FailedAt = &failedAt
		}
	case active.NextAttempt != nil && now.Before(*active.NextAttempt):
		p.State, p.NextAttemptAt = "retry_wait", active.NextAttempt
	case worker.HeartbeatAt.IsZero() || now.Sub(worker.HeartbeatAt) > WorkerLiveWindow:
		p.State, p.ReasonCode, p.Reason = "unknown", "worker_unavailable", "The builder is not responding; checking preparation state."
	}
	return ProjectPreparationFailure(profile, now).PublicAt(now)
}

// currentRelease: a Latest release or target is current while its
// observation authorizes it, and Default's shipped one until discovery
// replaces it.
func currentRelease(profile environment.Profile, r *environment.Resolution, config ServiceConfig, now time.Time) bool {
	return now.Before(r.ValidUntil) || ShippedDefaultTarget(profile, r, config)
}

func unitFailureSubject(job ToolUnitJob) string {
	kind := "tools"
	if job.Browser != nil {
		kind = "browser"
	}
	return strings.TrimSpace(componentMetadata(job.Input.Tool, kind).Name + " " + job.Input.Version)
}

type unitProfileBase struct {
	Verification artifact.ToolUnitVerification
	ABI          string
}

type unitProfilePass struct {
	base    unitProfileBase
	rows    map[string]ToolUnitJob
	ensured map[string]bool
}

func (w *Worker) completeUnitReconcile(ctx context.Context, control WorkerControlRepository, state WorkerState) error {
	repo := w.repository.(unitProfileRepository)
	profiles, err := repo.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		return err
	}
	for _, profile := range profiles {
		if profile.ID != environment.DefaultProfileID {
			continue
		}
		target := profile.DesiredComposition()
		if target == nil {
			return ErrCatalogPending
		}
		release := profile.PublishedComposition()
		if release == nil || release.EnvironmentFingerprint != target.EnvironmentFingerprint {
			return nil
		}
		// The display reads Default's shipped first target as current. An
		// explicit reconcile asks for more: an upstream observation that
		// still authorizes both the target and the publication when the
		// acknowledgement is written.
		observed := func(now time.Time) bool {
			return !profile.Definition.HasLatest() || now.Before(release.ValidUntil) && now.Before(target.ValidUntil)
		}
		if !observed(w.now().UTC()) {
			return nil
		}
		inspection, stop := context.WithTimeout(ctx, 5*time.Second)
		verification, _, err := w.builder.(unitBuilder).toolUnitBase(inspection, w.config.Service.BaseImage)
		stop()
		if err != nil || release.Composition.Verification != verification {
			return err
		}
		rows, err := repo.ListToolUnits(ctx, target.Composition.Keys)
		if err != nil {
			return err
		}
		if ready := ProjectToolComposition(profile, rows, nil, state, w.config.Service, w.now().UTC()).Preparation; ready == nil || ready.State != "ready" {
			return nil
		}
		available, err := repo.ConfirmToolUnitUse(ctx, release.Composition.Units)
		if err != nil || !available {
			return err
		}
		now := w.now().UTC()
		if !observed(now) {
			return nil
		}
		return control.CompleteReconcile(ctx, w.id, state.RequestedRevision, now)
	}
	return ErrCatalogPending
}

// reconcileToolComposition reports whether the target is recorded. A pending
// catalog is no outcome: nothing failed and nothing was decided.
func (w *Worker) reconcileToolComposition(ctx context.Context, profile environment.Profile, catalogs map[string]ComponentCatalog, pass *unitProfilePass) (bool, error) {
	now := w.now().UTC()
	resolution, jobs, err := resolveToolComposition(profile.TargetDefinition(), catalogs, pass.base, now)
	if errors.Is(err, ErrCatalogPending) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return w.applyToolComposition(ctx, profile, resolution, jobs, pass, now)
}

// reconcileShippedDefault takes Default's first target from the shipped pins
// instead of the catalogs; from there it is the ordinary path.
func (w *Worker) reconcileShippedDefault(ctx context.Context, profile environment.Profile, pins DefaultPins, pass *unitProfilePass) (bool, error) {
	now := w.now().UTC()
	resolution, jobs, err := resolveShippedComposition(profile.TargetDefinition(), pins, pass.base, now)
	if err != nil {
		return false, err
	}
	return w.applyToolComposition(ctx, profile, resolution, jobs, pass, now)
}

// applyToolComposition records a resolved target, ensures its units and
// publishes it once every unit is verified. It reports whether the target is
// recorded: written now, or already recorded unchanged.
func (w *Worker) applyToolComposition(ctx context.Context, profile environment.Profile, resolution environment.Resolution, jobs []ToolUnitJob, pass *unitProfilePass, now time.Time) (bool, error) {
	repo := w.repository.(unitProfileRepository)
	desired := profile.UnitDesired
	if desired != nil && desired.Composition != nil && profile.RetryRequested && len(profile.RetryCatalogGenerations) == 0 && profile.RetryFingerprint == desired.EnvironmentFingerprint {
		snapshot := ProjectToolComposition(profile, pass.rows, nil, WorkerState{}, w.config.Service, now)
		if snapshot.Preparation.Identity == profile.RetryIdentity {
			for _, key := range desired.Composition.Keys {
				if job := pass.rows[key]; job.Status == ArtifactFailed {
					if err := repo.RetryToolUnit(ctx, job, now); err != nil {
						return false, preparationStoreError(preparationStageRetry, "tools:"+job.Input.Tool, err)
					}
				}
			}
		}
		_, err := w.repository.(environmentProfileWorkerRepository).MarkEnvironmentRetryScheduledCAS(ctx, profile.ID, profile.Revision,
			profile.RetrySequence, profile.RetryFingerprint, now)
		return false, preparationStoreError(preparationStageRetry, "", err)
	}
	if desired != nil && desired.EnvironmentFingerprint == resolution.EnvironmentFingerprint &&
		desired.ValidUntil.Equal(resolution.ValidUntil) && desired.Composition != nil &&
		desired.Composition.Definition == resolution.Composition.Definition {
		resolution.ResolvedAt = desired.ResolvedAt
	} else {
		applied, err := repo.SetToolCompositionDesired(ctx, profile, resolution, now)
		if err != nil || !applied {
			return false, preparationStoreError(preparationStageTarget, "", err)
		}
		profile.UnitDesired = &resolution
	}
	for _, job := range jobs {
		if pass.ensured[job.Key] || pass.rows[job.Key].Verification == job.Verification {
			continue
		}
		if err := repo.EnsureToolUnit(ctx, job, now); err != nil {
			return true, preparationStoreError(preparationStageUnits, "tools:"+job.Input.Tool, err)
		}
		pass.ensured[job.Key] = true
	}
	units := make([]artifact.ToolUnit, 0, len(jobs))
	for _, job := range jobs {
		row := pass.rows[job.Key]
		unit := row.ReadyUnit()
		if unit == nil || row.Verification != pass.base.Verification {
			return true, nil
		}
		units = append(units, *unit)
		if row.Codex != nil {
			applyCodexEnvironmentBinding(&resolution, ArtifactEvidence{Codex: row.Codex, ProbeProfile: row.ProbeProfile})
		}
	}
	composition := *resolution.Composition
	composition.Units = units
	resolution.Composition = &composition
	if !composition.Ready() {
		// The public view derives the collision from these same unit manifests.
		return true, nil
	}
	// Service images do not gate publication. The prefetch reports their
	// state beside this pass, and session start keeps its own recheck.
	if ready := profile.PublishedComposition(); ready != nil && ready.ReleaseID() == resolution.ReleaseID() &&
		ready.ValidUntil.Equal(resolution.ValidUntil) && profile.PendingDefinition == nil {
		return true, nil
	}
	// Desired has already rooted these keys. Take the exact generations
	// before publishing the profile, fencing an in-flight retention scan.
	ok, err := repo.ConfirmToolUnitUse(ctx, units)
	if err != nil || !ok {
		return true, preparationStoreError(preparationStagePublishing, "", err)
	}
	_, err = repo.PublishToolComposition(ctx, profile, resolution, w.now().UTC())
	return true, preparationStoreError(preparationStagePublishing, "", err)
}

func resolveToolComposition(definition environment.Definition, catalogs map[string]ComponentCatalog, base unitProfileBase, now time.Time) (environment.Resolution, []ToolUnitJob, error) {
	return composeToolResolution(definition, base, now, func(key string, selector environment.Selector) (ComponentRelease, time.Time, int64, error) {
		release, until, err := ResolveComponentSelector(catalogs[key], selector, now)
		var classified *PreparationError
		if errors.As(err, &classified) && classified.Component == "" {
			named := *classified
			named.Component = key
			err = &named
		}
		return release, until, catalogs[key].Revision, err
	})
}

// releaseSource gives the release a selector resolves to, the time its
// observation stops authorizing it (zero when nothing was observed) and the
// catalog revision it came from.
type releaseSource func(key string, selector environment.Selector) (ComponentRelease, time.Time, int64, error)

func composeToolResolution(definition environment.Definition, base unitProfileBase, now time.Time, source releaseSource) (environment.Resolution, []ToolUnitJob, error) {
	local := base.Verification.Base
	recipe, err := unitRecipeIdentity(local.Platform)
	if err != nil {
		return environment.Resolution{}, nil, preparationError("platform_unsupported", preparationStageResolving, "", err)
	}
	resolution := environment.Resolution{ResolvedAt: now, Platform: local.Platform, LocalImage: local, BaseImage: local.ImageID,
		WorkspaceImage: local.ImageID, BuildContract: base.Verification.Runtime, InstallerIdentity: recipe,
		Tools: []environment.Tool{}, Services: []environment.Service{},
		Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Verification: base.Verification, Keys: []string{}}}
	jobs := make([]ToolUnitJob, 0, len(definition.Tools)+1)
	revisions := map[string]int64{}
	resolve := func(key string, selector environment.Selector) (ComponentRelease, error) {
		release, until, revision, err := source(key, selector)
		if !until.IsZero() && (resolution.ValidUntil.IsZero() || until.Before(resolution.ValidUntil)) {
			resolution.ValidUntil = until
		}
		revisions[key] = revision
		return release, err
	}
	jobFor := func(tool, backend string, release ComponentRelease) ToolUnitJob {
		abi := base.ABI
		if strings.HasPrefix(backend, "npm:") || backend == "playwright" {
			// These executables bind explicitly to the prerequisite Node.
			abi += ":node22"
		}
		input := artifact.ToolInputs{Platform: local.Platform, Backend: backend, Tool: tool, Version: release.Version,
			SourceIdentity: release.SourceIdentity, Integrity: release.Integrity, Recipe: recipe, BaseABI: abi}
		return ToolUnitJob{Key: input.QueueKey(), Input: input, Verification: base.Verification, Source: toolUnitSource(backend)}
	}
	selected := slices.Clone(definition.Tools)
	slices.SortFunc(selected, func(a, b environment.ToolChoice) int { return strings.Compare(a.ID, b.ID) })
	for _, choice := range selected {
		key := "tools:" + choice.ID
		release, err := resolve(key, choice.Selector)
		if err != nil {
			return environment.Resolution{}, nil, err
		}
		jobs = append(jobs, jobFor(choice.ID, release.Backend, release))
		resolution.Tools = append(resolution.Tools, environment.Tool{ID: choice.ID, Backend: release.Backend, Version: release.Version,
			SourceIdentity: release.SourceIdentity, SourceDigest: release.Integrity, CatalogRev: revisions[key]})
	}
	if choice := definition.Browser; choice != nil {
		release, err := resolve("browser:"+choice.ID, choice.Selector)
		if err != nil {
			return environment.Resolution{}, nil, err
		}
		frozen := *choice
		frozen.Version, frozen.Integrity = release.Version, release.Integrity
		job := jobFor(choice.ID, "playwright", release)
		job.Browser, job.BrowserPin = &frozen, &release
		jobs = append(jobs, job)
		resolution.Browser = &frozen
	}
	for _, job := range jobs {
		resolution.Composition.Keys = append(resolution.Composition.Keys, job.Key)
	}
	services := slices.Clone(definition.Services)
	slices.SortFunc(services, func(a, b environment.ServiceChoice) int { return strings.Compare(a.ID, b.ID) })
	for _, choice := range services {
		release, err := resolve("services:"+choice.ID, choice.Selector)
		if err != nil {
			return environment.Resolution{}, nil, err
		}
		if release.IndexDigest == "" || release.PlatformDigest == "" {
			return environment.Resolution{}, nil, preparationError("service_identity_incomplete", preparationStageResolving, "services:"+choice.ID, nil)
		}
		resolution.Services = append(resolution.Services, environment.Service{ID: choice.ID, Version: release.Version,
			Image: "docker.io/library/" + choice.ID + "@" + release.IndexDigest, PlatformDigest: release.PlatformDigest, MongoMode: choice.MongoMode})
	}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, err = resolution.Identity()
	resolution.BuildInputDigest = resolution.WorkspaceBuildKey
	if err != nil {
		return resolution, jobs, preparationError("resolution_identity_failed", preparationStageResolving, "", err)
	}
	return resolution, jobs, nil
}
