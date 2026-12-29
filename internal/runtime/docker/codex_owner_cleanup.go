package docker

import (
	"context"
	"errors"
	"time"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Disable auto-restart before stop. Read-back, not an acknowledgment, fences the
// old writer across manager and Docker restarts. Unknown outcomes block admission.
func (r *Runtime) StopCodexOwner(ctx context.Context, expected appRuntime.Sandbox) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if expected.ContainerID == "" || expected.OperationID == "" || expected.SpecFingerprint == "" || expected.ImageID == "" || expected.Role != appRuntime.RoleLogin {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	actual, err := r.Inspect(ctx, expected.ContainerID)
	if errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sandboxIdentityMatches(actual, expected) || actual.ContainerID != expected.ContainerID {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	engine, ok := r.engine.(interface {
		ContainerUpdate(context.Context, string, client.ContainerUpdateOptions) (client.ContainerUpdateResult, error)
	})
	if !ok {
		return errors.New("docker restart-policy API unavailable")
	}
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	_, updateErr := engine.ContainerUpdate(ctx, expected.ContainerID, client.ContainerUpdateOptions{RestartPolicy: &containertypes.RestartPolicy{Name: containertypes.RestartPolicyDisabled}})
	observed, err := r.engine.ContainerInspect(ctx, expected.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return errors.Join(updateErr, err)
	}
	if observed.Container.ID != expected.ContainerID || observed.Container.HostConfig == nil || observed.Container.HostConfig.RestartPolicy.Name != containertypes.RestartPolicyDisabled || observed.Container.HostConfig.AutoRemove {
		return errors.Join(updateErr, appRuntime.ErrTerminationUnconfirmed)
	}
	_, err = r.Stop(ctx, expected)
	if err != nil {
		return err
	}
	observed, err = r.engine.ContainerInspect(ctx, expected.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	if observed.Container.ID != expected.ContainerID || observed.Container.State == nil || observed.Container.State.Running || observed.Container.State.Restarting || observed.Container.HostConfig == nil || observed.Container.HostConfig.RestartPolicy.Name != containertypes.RestartPolicyDisabled {
		return appRuntime.ErrTerminationUnconfirmed
	}
	return nil
}
func (r *Runtime) DisposeCodexOwnerHome(ctx context.Context, home appRuntime.CodexOwnerHome) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	if err := r.VerifyCodexOwnerHome(ctx, home); err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return err
	}
	engine := r.engine.(ownerVolumeEngine)
	// Docker refuses removal while any container still references the home.
	_, err := engine.VolumeRemove(ctx, home.Volume, client.VolumeRemoveOptions{Force: false})
	return err
}
func disposableOwnerMount(m containertypes.MountPoint) bool {
	if string(m.Type) != "volume" || !anonymousVolumeName.MatchString(m.Name) {
		return false
	}
	switch m.Destination {
	case "/workspace", "/opt/pandbox/tools", "/var/lib/pandbox-runtime", "/run/pandbox":
		return true
	}
	return false
}
func (r *Runtime) removeOwnerDisposableVolumes(ctx context.Context, sandbox appRuntime.Sandbox) error {
	if sandbox.Role != appRuntime.RoleLogin || len(sandbox.DisposableVolumes) == 0 {
		return nil
	}
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return errors.New("docker volume API unavailable")
	}
	if sandbox.OperationID == "" || sandbox.SpecFingerprint == "" || sandbox.ImageID == "" {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return r.removeDisposableVolumes(ctx, engine, sandbox.DisposableVolumes)
}
