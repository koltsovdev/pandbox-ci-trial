package docker

import (
	"context"
	"errors"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

func (r *Runtime) verifyToolVolumes(ctx context.Context, base artifact.LocalImage, units []artifact.ToolUnit) error {
	if len(units) == 0 {
		return nil
	}
	engine, ok := r.engine.(interface {
		VolumeInspect(context.Context, string, client.VolumeInspectOptions) (client.VolumeInspectResult, error)
	})
	if !ok {
		return errors.New("docker volume API unavailable")
	}
	for _, unit := range units {
		missing := &appRuntime.ToolUnitUnavailable{Unit: unit}
		if unit.EngineID != base.EngineID {
			return missing
		}
		result, err := engine.VolumeInspect(ctx, unit.Volume, client.VolumeInspectOptions{})
		if errdefs.IsNotFound(err) {
			return missing
		}
		if err != nil {
			return err
		}
		volume := result.Volume
		if volume.Name != unit.Volume || volume.Driver != "local" || len(volume.Options) != 0 ||
			volume.Labels[installationLabel] != r.installationID || volume.Labels[managedLabel] != "true" ||
			volume.Labels[artifact.ToolUnitVolumeLabel] != unit.InstallKey || volume.Labels[artifact.ToolUnitAttemptLabel] != unit.AttemptID {
			return missing
		}
	}
	return nil
}
