package tools

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"go.yaml.in/yaml/v3"
)

type unitProfileRepository interface {
	unitRepository
	ListDesiredEnvironmentProfiles(context.Context) ([]environment.Profile, error)
	SetToolCompositionDesired(context.Context, environment.Profile, environment.Resolution, time.Time) (bool, error)
	PublishToolComposition(context.Context, environment.Profile, environment.Resolution, time.Time) (bool, error)
	ConfirmToolUnitUse(context.Context, []artifact.ToolUnit) (bool, error)
	RecordToolUnitLoss(context.Context, artifact.ToolUnit) error
}

func (w *Worker) toolUnitDemand(ctx context.Context) (map[string]environment.PreparationOrder, error) {
	profiles, err := w.unitDemandProfiles(ctx)
	if err != nil {
		return nil, err
	}
	return ToolUnitDemand(profiles), nil
}

// unitDemandProfiles are the profiles whose targets demand tool units.
func (w *Worker) unitDemandProfiles(ctx context.Context) ([]environment.Profile, error) {
	repo := w.repository.(unitProfileRepository)
	profiles, err := repo.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		return nil, err
	}
	// A stored shipped target of a build whose pins are broken is not
	// worked on: its units would otherwise be locked live. Other profiles
	// keep their demand, shared units included.
	valid := profiles[:0]
	for _, profile := range profiles {
		if _, _, err := DefaultFirstTarget(profile, w.config.Service); err == nil {
			valid = append(valid, profile)
		}
	}
	return valid, nil
}

// latestOnlyDemand reports whether every profile that wants the unit selects
// its tool by Latest. Nobody can choose another version for it then, so a
// release without a build for the platform yet is waited for, not failed.
func latestOnlyDemand(profiles []environment.Profile, job ToolUnitJob) bool {
	wanted := false
	for _, profile := range profiles {
		target := profile.DesiredComposition()
		if target == nil || !slices.Contains(target.Composition.Keys, job.Key) {
			continue
		}
		for _, choice := range profile.TargetDefinition().Tools {
			if choice.ID == job.Input.Tool && choice.Selector.Kind != environment.SelectLatest {
				return false
			}
		}
		wanted = true
	}
	return wanted
}

func ToolUnitDemand(profiles []environment.Profile) map[string]environment.PreparationOrder {
	demand := map[string]environment.PreparationOrder{}
	for _, profile := range profiles {
		target := profile.DesiredComposition()
		if target == nil {
			continue
		}
		order := profile.PreparationOrder()
		for _, key := range target.Composition.Keys {
			order.ID = key
			if previous, exists := demand[key]; !exists || order.Compare(previous) < 0 {
				demand[key] = order
			}
		}
	}
	return demand
}

func (w *Worker) freezeNextToolUnit(ctx context.Context) error {
	profiles, err := w.unitDemandProfiles(ctx)
	if err != nil {
		return err
	}
	demand := ToolUnitDemand(profiles)
	if len(demand) == 0 {
		return nil
	}
	repo := w.repository.(unitProfileRepository)
	job, ok, err := repo.ClaimToolUnit(ctx, demand, UnitFreeze, w.id, w.now().UTC(), 4*time.Minute+5*time.Second)
	if err != nil || !ok {
		return err
	}
	bounded, stop := context.WithTimeout(ctx, 4*time.Minute)
	defer stop()
	var frozen MiseFrozenInput
	selection, shipped := w.shippedSelection(job.Input)
	if job.Browser != nil {
		_, frozen.BrowserPackage, frozen.BrowserLock, err = w.config.Browser.FreezeRecord(bounded, *job.Browser, *job.BrowserPin)
	} else if shipped {
		// The loader validated it already; the shipped bytes stand in for
		// mise only under the same checks.
		frozen, err = selection.Frozen, ValidateShippedToolInput(selection)
		if err != nil {
			err = &ClassifiedError{Class: FailureConfiguration, Code: DefaultPinsInvalid, Stage: UnitFreeze, Message: err.Error(), Err: err}
		}
	} else {
		input := environment.Tool{ID: job.Input.Tool, Version: job.Input.Version, Backend: job.Input.Backend,
			SourceIdentity: job.Input.SourceIdentity, SourceDigest: job.Input.Integrity}
		frozen, err = w.config.Mise.FreezeInput(bounded, []environment.Tool{input}, job.Input.Platform)
	}
	if err != nil {
		return w.failToolUnit(ctx, job, unitFreezeError(err, job.Source, latestOnlyDemand(profiles, job)), true)
	}
	if err := verifyUnitNPMPin(job.Input, frozen); err != nil {
		return w.failToolUnit(ctx, job, err, true)
	}
	encoded, err := json.Marshal(frozen)
	if err != nil {
		return w.failToolUnit(ctx, job, err, true)
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	applied, err := repo.SaveToolUnitInput(commit, job, encoded, sha256Hex(encoded), w.now().UTC())
	if err != nil || !applied {
		return errors.Join(err, ErrWorkerOwnership)
	}
	slog.InfoContext(ctx, "Tool unit inputs frozen", "event", "tool_unit_input_frozen", "key", job.Key, "tool", job.Input.Tool, "version", job.Input.Version, "shipped", shipped)
	return nil
}

// shippedSelection finds the shipped selection that determined these inputs
// on public sources. Its bundled lock bytes replace the live freeze, so a
// first install locks Default's tools without a version lookup.
func (w *Worker) shippedSelection(input artifact.ToolInputs) (PinnedSelection, bool) {
	if w.config.Service.CatalogSources["tools"] != "" {
		return PinnedSelection{}, false
	}
	pins, err := w.config.Service.defaultPins()
	if err != nil {
		return PinnedSelection{}, false
	}
	return pins.ForInputs(input)
}

func verifyUnitNPMPin(input artifact.ToolInputs, frozen MiseFrozenInput) error {
	name, npm := strings.CutPrefix(input.Backend, "npm:")
	if !npm || input.Integrity == "" {
		return nil
	}
	for path, contents := range frozen.DependencyLocks {
		if !strings.HasSuffix(path, "/aube-lock.yaml") {
			continue
		}
		var lock struct {
			Packages map[string]struct {
				Resolution struct {
					Integrity string
				}
			}
		}
		if yaml.Unmarshal(contents, &lock) == nil && lock.Packages[name+"@"+input.Version].Resolution.Integrity == input.Integrity {
			return nil
		}
	}
	return &ClassifiedError{Class: FailureIntegrity, Code: "unit_package_pin_mismatch", Stage: UnitFreeze,
		Message: "The tool lock does not match the npm package integrity in the catalog."}
}

// unitFreezeError classifies a failed freeze. latest says that only Latest
// selectors want the unit: a release with no build for the platform yet is
// then a wait, while an exact selection fails so its owner can pick another.
func unitFreezeError(cause error, source string, latest bool) error {
	var classified *ClassifiedError
	if errors.As(cause, &classified) {
		return cause
	}
	var mise *MiseCommandError
	if errors.As(cause, &mise) {
		if mise.Kind == miseFailureNoBuild && latest {
			// No source is down, so other versions from it keep working.
			return &ClassifiedError{Class: FailureInfrastructure, Code: "unit_platform_build_pending", Stage: UnitFreeze,
				Message: "Python " + mise.Version + " has no build for " + mise.TargetPlatform + " yet.", Err: cause}
		}
		if mise.Kind == miseFailureUnsupported || mise.Kind == miseFailureNoBuild || mise.Kind == miseFailureDependency || mise.Kind == miseFailureLaunch {
			return &ClassifiedError{Class: FailureConfiguration, Code: "unit_freeze_unsupported", Stage: UnitFreeze, Message: "The selected tool cannot be resolved by this installer.", Err: cause}
		}
		if mise.TimedOut || mise.Transient || mise.Kind == miseFailureUpstream {
			return &ClassifiedError{Class: FailureInfrastructure, Code: "unit_source_unavailable", Stage: UnitFreeze,
				Source: first(source, mise.Source), Message: "The tool source did not provide the locked inputs.", Err: cause}
		}
	}
	return unitLocalError("unit_freeze_failed", "The tool inputs could not be frozen.", cause)
}

func (w *Worker) buildNextToolUnit(ctx context.Context) error {
	ctx, release, held, err := w.acquirePreparation(ctx)
	if err != nil || !held {
		return err
	}
	defer release()
	if held := PreparationReservation(ctx); held.Recovery {
		if held.Kind == "unit" {
			return w.discardInterruptedToolUnit(ctx, held)
		}
		// Previous releases can leave a real image export in flight. Drain its
		// existing claim under the original rules before mounting any new unit.
		return w.recoverPreviousImageBuild(ctx)
	}
	if !w.config.UnitVolumes {
		return nil
	}
	repo := w.repository.(unitProfileRepository)
	// All accepted tool picks and retries visible once this worker owns the
	// slot participate in this dispatch. Later ones join the next dispatch.
	demand, err := w.toolUnitDemand(ctx)
	if err != nil || len(demand) == 0 {
		return err
	}
	job, ok, err := repo.ClaimToolUnit(ctx, demand, UnitBuild, w.id, w.now().UTC(), w.config.Lease-time.Second)
	if err != nil || !ok {
		return err
	}
	if err := w.preparationStage(ctx, Artifact{BuildKey: job.Key, Generation: job.Generation, CreatedAt: job.CreatedAt, LeaseExpiresAt: job.LeaseUntil}, "unit", job.Stage); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, w.config.BuildTimeout)
	defer cancel()
	builder := w.builder.(unitBuilder)
	if job.Attempt != nil {
		if err := builder.discardToolUnit(ctx, *job.Attempt, true); err != nil {
			return w.failToolUnit(ctx, job, err, false)
		}
	}
	attempt, err := builder.startToolUnit(ctx, job)
	if err != nil {
		return w.failToolUnit(ctx, job, err, true)
	}
	applied, err := repo.SaveToolUnitAttempt(ctx, job, attempt, w.now().UTC())
	if err != nil || !applied {
		return errors.Join(err, ErrWorkerOwnership)
	}
	job.Attempt = &attempt
	result, err := builder.buildToolUnit(ctx, job)
	if err != nil {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer stop()
		clearErr := builder.discardToolUnit(cleanup, attempt, true)
		var missing *appRuntime.ToolUnitUnavailable
		if clearErr == nil && job.Published != nil && errors.As(err, &missing) {
			return repo.RecordToolUnitLoss(cleanup, missing.Unit)
		}
		return w.failToolUnit(ctx, job, errors.Join(err, clearErr), clearErr == nil)
	}
	commit, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	applied, err = repo.CompleteToolUnit(commit, job, result, w.now().UTC())
	if err != nil || !applied {
		// The next exact claim discards unpublished resources. A lost reply
		// must never cause this worker to remove a published volume.
		return errors.Join(err, ErrWorkerOwnership)
	}
	slog.InfoContext(ctx, "Tool unit verified", "event", "tool_unit_verified", "key", job.Key, "tool", job.Input.Tool, "version", job.Input.Version,
		"volume", result.Unit.Volume, "probe_profile", result.ProbeProfile, "reused_installation", job.Published != nil)
	return nil
}

func (w *Worker) discardInterruptedToolUnit(ctx context.Context, slot PreparationSlot) error {
	repo := w.repository.(unitRepository)
	job, claimed, err := repo.ClaimInterruptedToolUnit(ctx, slot, w.id, w.now().UTC(), 25*time.Second)
	if err != nil || !claimed {
		return err
	}
	if err := w.preparationStage(ctx, Artifact{BuildKey: job.Key, Generation: job.Generation, CreatedAt: job.CreatedAt, LeaseExpiresAt: job.LeaseUntil}, "unit", "recovering"); err != nil {
		return err
	}
	bounded, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	var cleanupErr error
	if job.Attempt != nil {
		cleanupErr = w.builder.(unitBuilder).discardToolUnit(bounded, *job.Attempt, true)
	}
	if cleanupErr != nil {
		return w.failToolUnit(ctx, job, cleanupErr, false)
	}
	failure := unitLocalError("unit_attempt_interrupted", "The interrupted tool installation was discarded and will be rebuilt.", nil)
	return w.failToolUnit(ctx, job, failure, true)
}

func (w *Worker) failToolUnit(ctx context.Context, job ToolUnitJob, cause error, discarded bool) error {
	failure := classifyFailure(cause, job.Stage, Artifact{Tool: job.Input.Tool, Version: job.Input.Version, Generation: job.Generation})
	commit, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	applied, err := w.repository.(unitRepository).FailToolUnit(commit, job, failure, discarded, w.now().UTC())
	if err == nil && !applied {
		err = ErrWorkerOwnership
	}
	slog.WarnContext(ctx, "Tool unit preparation failed", "event", "tool_unit_failed", "tool", job.Input.Tool, "version", job.Input.Version,
		"stage", job.Stage, "code", failure.Code, "source", failure.Source, "retry", failure.Class == FailureInfrastructure)
	return errors.Join(cause, err)
}

const (
	codexPlainTUIUnverified = "Codex plain TUI capability is unverified"
	browserLockSource       = "npm"
	serviceImageSource      = "Docker Hub"
)

func miseBackendSource(backend string) string {
	switch {
	case strings.HasPrefix(backend, "npm:"):
		return browserLockSource
	case strings.HasPrefix(backend, "aqua:") || strings.HasPrefix(backend, "github:"):
		return "GitHub releases"
	case backend == "core:python":
		return "Python releases"
	case backend == "core:go":
		return "Go releases"
	default:
		return ""
	}
}

func toolUnitSource(backend string) string {
	if known := miseBackendSource(backend); known != "" {
		return known
	}
	switch backend {
	case "playwright":
		return browserLockSource
	case "core:node":
		return "Node.js releases"
	}
	return "mise " + strings.TrimSpace(backend)
}
