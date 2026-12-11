package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	// ToolUnitRetentionPageSize bounds each maintenance read.
	ToolUnitRetentionPageSize      = 32
	toolUnitRetentionSweepInterval = 5 * time.Minute
)

type toolUnitRetentionRepository interface {
	ToolUnitRetentionCandidates(context.Context, string, time.Time) ([]ToolUnitJob, error)
	BeginToolUnitRetirement(context.Context, ToolUnitJob, time.Time) (bool, error)
	CompleteToolUnitRetirement(context.Context, ToolUnitJob) error
}

func (w *Worker) retainToolUnit(ctx context.Context) error {
	repo, ok := w.repository.(toolUnitRetentionRepository)
	if !ok || w.retentionOwnershipLost.Load() {
		return nil
	}
	now := w.now().UTC()
	if now.Before(w.nextToolUnitRetentionSweep) {
		return nil
	}
	ctx, stop := context.WithTimeout(ctx, 12*time.Second)
	defer stop()
	jobs, err := repo.ToolUnitRetentionCandidates(ctx, w.toolUnitRetentionCursor, now.Add(-10*time.Minute))
	if err != nil {
		return err
	}
	builder := w.builder.(unitBuilder)
	for _, job := range jobs {
		w.toolUnitRetentionCursor = job.Key
		claimed, err := repo.BeginToolUnitRetirement(ctx, job, now)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		if job.Attempt != nil {
			if err := builder.discardToolUnit(ctx, *job.Attempt, true); err != nil {
				return err
			}
		}
		if unit := job.Published; unit != nil {
			attempt := ToolUnitAttempt{ID: unit.AttemptID, EngineID: unit.EngineID, InstallKey: unit.InstallKey, Volume: unit.Volume}
			if err := builder.discardToolUnit(ctx, attempt, true); err != nil {
				return err
			}
		}
		return repo.CompleteToolUnitRetirement(ctx, job)
	}
	if len(jobs) < ToolUnitRetentionPageSize {
		w.toolUnitRetentionCursor = ""
		w.nextToolUnitRetentionSweep = w.now().UTC().Add(toolUnitRetentionSweepInterval)
	}
	return nil
}

func (b BuildxBuilder) unitVolumePresent(ctx context.Context, attempt ToolUnitAttempt, name string) (bool, error) {
	out, err := b.unitDocker(ctx, nil, "volume", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if missingUnitResource(out) {
			return false, nil
		}
		return false, unitLocalError("unit_volume_inspect_failed", "The named tool volume could not be inspected.", err)
	}
	var volume struct {
		Name, Driver string
		Labels       map[string]string
		Options      map[string]string
	}
	if json.Unmarshal(out, &volume) != nil || volume.Name != name || volume.Driver != "local" || len(volume.Options) != 0 ||
		!b.matchUnitLabels(volume.Labels, attempt) {
		return false, unitLocalError("unit_volume_owner_unknown", "The named tool volume's ownership could not be confirmed.", nil)
	}
	return true, nil
}

func (b BuildxBuilder) matchUnitLabels(observed map[string]string, attempt ToolUnitAttempt) bool {
	for label, value := range b.unitLabels(attempt) {
		if observed[label] != value {
			return false
		}
	}
	return true
}

func (b BuildxBuilder) removeUnitContainer(ctx context.Context, attempt ToolUnitAttempt, name string) error {
	out, err := b.unitDocker(ctx, nil, "container", "inspect", "--format", "{{json .}}", name)
	if err != nil {
		if missingUnitResource(out) {
			return nil
		}
		return unitLocalError("unit_container_inspect_failed", "A tool preparation container could not be inspected.", err)
	}
	var container struct {
		ID, Name string
		Config   struct{ Labels map[string]string }
	}
	if json.Unmarshal(out, &container) != nil || container.Name != "/"+name || !fullContainerID.MatchString(container.ID) ||
		!b.matchUnitLabels(container.Config.Labels, attempt) {
		return unitLocalError("unit_container_owner_unknown", "A tool preparation container's ownership could not be confirmed.", nil)
	}
	out, err = b.unitDocker(ctx, nil, "container", "rm", "-fv", container.ID)
	if err != nil && !missingUnitResource(out) {
		return unitLocalError("unit_container_remove_failed", "A tool preparation container could not be removed.", err)
	}
	return nil
}

func (b BuildxBuilder) removeUnitVolume(ctx context.Context, attempt ToolUnitAttempt, name string) error {
	present, err := b.unitVolumePresent(ctx, attempt, name)
	if err != nil || !present {
		return err
	}
	out, err := b.unitDocker(ctx, nil, "volume", "rm", name)
	if err != nil && !missingUnitResource(out) {
		return unitLocalError("unit_volume_remove_failed", "A staging tool volume could not be removed.", err)
	}
	return nil
}

// A replacement worker discards unpublished work under its new unit claim.
// Recovery never publishes an installation that outlived its writer's lease.
func (b BuildxBuilder) discardToolUnit(ctx context.Context, attempt ToolUnitAttempt, includeVolume bool) error {
	if !fullContainerID.MatchString(attempt.ID) || b.OwnerScope == "" ||
		(attempt.Volume != "" && attempt.Volume != b.unitName(attempt, "tool")) {
		return errors.New("invalid tool attempt to discard")
	}
	engine, err := b.engineIdentity(ctx)
	if err != nil {
		return err
	}
	if engine.EngineID != attempt.EngineID {
		return unitLocalError("unit_cleanup_engine_mismatch", "The tool attempt belongs to another Docker Engine.", nil)
	}
	for _, role := range []string{"install", "verify"} {
		if err := b.removeUnitContainer(ctx, attempt, b.unitName(attempt, role)); err != nil {
			return err
		}
	}
	if err := b.removeUnitVolume(ctx, attempt, b.unitName(attempt, "probe-state")); err != nil {
		return err
	}
	if includeVolume && attempt.Volume != "" {
		return b.removeUnitVolume(ctx, attempt, attempt.Volume)
	}
	return nil
}

func missingUnitResource(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "no such volume") || strings.Contains(text, "no such object") || strings.Contains(text, "no such container")
}
