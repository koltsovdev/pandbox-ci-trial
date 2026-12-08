package docker

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

// Both login-owner cleanup and retained-file collection use the same exact
// identity rule. Callers establish authority over the recorded volume list.
func (r *Runtime) removeDisposableVolumes(ctx context.Context, engine ownerVolumeEngine, refs []appRuntime.DisposableVolume) error {
	for _, ref := range refs {
		if err := r.removeExactAnonymousVolume(ctx, engine, ref); err != nil {
			return err
		}
	}
	return nil
}

func anonymousVolumeLabels(labels map[string]string) bool {
	marker, anonymous := labels["com.docker.volume.anonymous"]
	return len(labels) == 0 || len(labels) == 1 && anonymous && marker == ""
}

func anonymousFileVolume(volume client.VolumeInspectResult) bool {
	return anonymousVolumeName.MatchString(volume.Volume.Name) && volume.Volume.Driver == "local" && volume.Volume.CreatedAt != "" && anonymousVolumeLabels(volume.Volume.Labels)
}

func (r *Runtime) removeExactAnonymousVolume(ctx context.Context, engine ownerVolumeEngine, ref appRuntime.DisposableVolume) error {
	started := time.Now()
	identity := slog.String("volume_id", diagnostics.ID(ref.Name))
	if !anonymousVolumeName.MatchString(ref.Name) || ref.CreatedAt == "" {
		return diagnostics.At("disposable_volume_identity", "volume_identity_mismatch", started, appRuntime.ErrSandboxIdentityMismatch, identity)
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	volume, err := r.inspectOwnerVolume(ctx, engine, ref.Name)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return diagnostics.At("disposable_volume_inspect", "volume_inspect_failed", started, err, identity)
	}
	if !anonymousFileVolume(volume) || volume.Volume.Name != ref.Name || volume.Volume.CreatedAt != ref.CreatedAt {
		return diagnostics.At("disposable_volume_identity", "volume_identity_mismatch", started, appRuntime.ErrSandboxIdentityMismatch, identity,
			slog.Bool("volume_labels_mismatch", !anonymousVolumeLabels(volume.Volume.Labels)), slog.Bool("volume_creation_mismatch", volume.Volume.CreatedAt != ref.CreatedAt))
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	started = time.Now()
	_, err = engine.VolumeRemove(ctx, ref.Name, client.VolumeRemoveOptions{Force: false})
	if err != nil && !errdefs.IsNotFound(err) {
		return diagnostics.At("disposable_volume_remove", "volume_remove_failed", started, err, identity)
	}
	_, err = r.inspectOwnerVolume(ctx, engine, ref.Name)
	if !errdefs.IsNotFound(err) {
		return diagnostics.At("disposable_volume_absence", "volume_absence_unconfirmed", started, errors.Join(appRuntime.ErrTerminationUnconfirmed, err), identity)
	}
	return nil
}
