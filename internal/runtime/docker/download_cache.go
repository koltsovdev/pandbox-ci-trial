package docker

import (
	"context"
	"errors"
	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

const downloadCacheRole = "npm-download-cache"

func downloadCacheName(installation, owner string) string {
	return "pandbox-" + installation + "-npm-" + projectsetup.CacheOwnerID(owner)[:24]
}
func (r *Runtime) EnsureDownloadCache(ctx context.Context, owner string) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}

	name := downloadCacheName(r.installationID, owner)
	ownerIdentity := projectsetup.CacheOwnerID(owner)
	// Shared cache lifetime has no session label, operation, or session-delete fence.
	expected := map[string]string{managedLabel: "true", installationLabel: r.installationID, roleLabel: downloadCacheRole, "io.pandbox.cache-owner": ownerIdentity}
	r.decorateResourceLabels(expected)
	verify := func(labels map[string]string) error {
		for key, value := range expected {
			if labels[key] != value {
				return appRuntime.ErrSandboxIdentityMismatch
			}
		}
		if labels[sessionLabel] != "" {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		return nil
	}
	return r.ensureOwnedVolume(ctx, name, expected, verify)
}

// ensureOwnedVolume recovers both service storage and shared download cache creation.
// A lost Docker acknowledgement is resolved by an exact ownership read-back.
func (r *Runtime) ensureOwnedVolume(ctx context.Context, name string, labels map[string]string, verify func(map[string]string) error) error {
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return notDispatchedFault(errors.New("docker volume API is unavailable"))
	}
	inspected, err := engine.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err == nil {
		return verify(inspected.Volume.Labels)
	}
	if !errdefs.IsNotFound(err) {
		return notDispatchedFault(err)
	}
	if err := r.checkMutation(ctx); err != nil {
		return notDispatchedFault(err)
	}
	_, createErr := engine.VolumeCreate(ctx, client.VolumeCreateOptions{Name: name, Labels: labels})
	if createErr != nil && !errdefs.IsConflict(createErr) && appRuntime.PermanentProvisioningError(createErr) {
		return rejectedMutationFault(createErr)
	}
	inspected, err = engine.VolumeInspect(ctx, name, client.VolumeInspectOptions{})
	if err != nil {
		return unknownMutationFault(errors.Join(createErr, err))
	}
	return verify(inspected.Volume.Labels)
}
func (r *Runtime) verifyDownloadCache(ctx context.Context, owner string) error {
	engine, ok := r.engine.(serviceEngine)
	if !ok {
		return errors.New("docker volume API is unavailable")
	}
	value, err := engine.VolumeInspect(ctx, downloadCacheName(r.installationID, owner), client.VolumeInspectOptions{})
	if err != nil {
		return err
	}
	labels := value.Volume.Labels
	if labels[managedLabel] != "true" || labels[installationLabel] != r.installationID || labels[roleLabel] != downloadCacheRole || labels["io.pandbox.cache-owner"] != projectsetup.CacheOwnerID(owner) || labels[sessionLabel] != "" {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}
