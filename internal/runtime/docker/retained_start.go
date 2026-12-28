package docker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

// The workspace data a retained workspace container must still mount: the
// repository, the home directory and the installed tools. Docker would create
// a missing volume again, empty, on start.
var retainedWorkspaceMounts = []string{"/workspace", "/home/sandbox", "/opt/pandbox/tools"}

type retainedVolumeEngine interface {
	VolumeInspect(context.Context, string, client.VolumeInspectOptions) (client.VolumeInspectResult, error)
}

func (r *Runtime) retainedVolumeEngine() (retainedVolumeEngine, error) {
	engine, ok := r.engine.(retainedVolumeEngine)
	if !ok {
		return nil, errors.New("docker volume API is unavailable")
	}
	return engine, nil
}

// InspectRetainedWorkspace observes a workspace container of expected's
// durable identity and every volume it mounts. It creates nothing.
func (r *Runtime) InspectRetainedWorkspace(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.RetainedContainer, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if expected.ContainerID == "" || expected.SessionID == "" || expected.OperationID == "" || expected.SpecFingerprint == "" || expected.ImageID == "" {
		return appRuntime.RetainedContainer{}, errors.New("complete durable workspace identity is required")
	}
	sandbox, err := r.Inspect(ctx, expected.ContainerID)
	if err != nil {
		return appRuntime.RetainedContainer{}, err
	}
	if sandbox.ContainerID != expected.ContainerID || normalizedRole(sandbox.Role) != appRuntime.RoleWorkspace || !sandboxIdentityMatches(sandbox, expected) {
		return appRuntime.RetainedContainer{}, appRuntime.ErrSandboxIdentityMismatch
	}
	inspected, err := r.engine.ContainerInspect(ctx, expected.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return appRuntime.RetainedContainer{}, errors.Join(appRuntime.ErrSandboxContainerMissing, err)
		}
		return appRuntime.RetainedContainer{}, err
	}
	if inspected.Container.ID != expected.ContainerID {
		return appRuntime.RetainedContainer{}, appRuntime.ErrSandboxIdentityMismatch
	}
	volumes, err := r.retainedVolumes(ctx, inspected, "workspace")
	if err != nil {
		return appRuntime.RetainedContainer{}, err
	}
	for _, destination := range retainedWorkspaceMounts {
		if !mountsVolumeAt(volumes, destination) {
			return appRuntime.RetainedContainer{}, fmt.Errorf("%w: no volume at %s", appRuntime.ErrRetainedVolumeMissing, destination)
		}
	}
	return retainedContainer(sandbox, inspected, volumes), nil
}

// StartRetainedWorkspace starts the stopped workspace container only when the
// volumes it mounts are still want, and checks them again after the start.
// A running container is returned as observed, without a start.
func (r *Runtime) StartRetainedWorkspace(ctx context.Context, expected appRuntime.Sandbox, want []appRuntime.RetainedVolume) (appRuntime.RetainedContainer, error) {
	if err := r.checkMutation(ctx); err != nil {
		return appRuntime.RetainedContainer{}, err
	}
	before, err := r.InspectRetainedWorkspace(ctx, expected)
	if err != nil {
		return before, err
	}
	if before.Sandbox.Running {
		r.forgetSharedFailure(expected.ContainerID)
		return before, nil
	}
	if !appRuntime.RetainedVolumesMatch(want, before.Volumes, "workspace") {
		return before, appRuntime.ErrRetainedVolumeChanged
	}
	if err := r.checkMutation(ctx); err != nil {
		return before, err
	}
	if err := r.admitPoolStart(ctx, expected.ContainerID); err != nil {
		return before, err
	}
	startCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, err = r.engine.ContainerStart(startCtx, expected.ContainerID, client.ContainerStartOptions{})
	cancel()
	if err != nil {
		return before, fmt.Errorf("start retained workspace: %w", err)
	}
	after, err := r.InspectRetainedWorkspace(ctx, expected)
	if err != nil {
		return after, err
	}
	if !appRuntime.RetainedVolumesMatch(want, after.Volumes, "workspace") {
		return after, appRuntime.ErrRetainedVolumeChanged
	}
	r.forgetSharedFailure(expected.ContainerID)
	r.audit("retained_workspace_started", after.Sandbox, nil)
	return after, nil
}

// InspectRetainedService observes one service container and its data
// volume. Both must carry this sandbox's labels; the volume must exist and be
// mounted at the service's data directory. It creates nothing.
func (r *Runtime) InspectRetainedService(ctx context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.RetainedContainer, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := validateServiceSpec(spec); err != nil {
		return appRuntime.RetainedContainer{}, err
	}
	name := spec.ContainerID
	if name == "" {
		name = serviceContainerName(spec.SessionID, spec.Manifest.ID)
	}
	inspected, err := r.engine.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return appRuntime.RetainedContainer{}, errors.Join(appRuntime.ErrSandboxContainerMissing, err)
		}
		return appRuntime.RetainedContainer{}, err
	}
	if spec.ContainerID != "" && inspected.Container.ID != spec.ContainerID {
		return appRuntime.RetainedContainer{}, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := r.verifyServiceContainerImage(ctx, inspected, spec); err != nil {
		return appRuntime.RetainedContainer{}, err
	}
	engine, err := r.retainedVolumeEngine()
	if err != nil {
		return appRuntime.RetainedContainer{}, err
	}
	volumeName := serviceVolumeName(spec.SessionID, spec.Manifest.ID)
	volume, err := engine.VolumeInspect(ctx, volumeName, client.VolumeInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return appRuntime.RetainedContainer{}, fmt.Errorf("%w: %s", appRuntime.ErrRetainedVolumeMissing, volumeName)
		}
		return appRuntime.RetainedContainer{}, err
	}
	if volume.Volume.Name != volumeName || r.verifyResourceLabels(volume.Volume.Labels, spec.SessionID, serviceVolumeRole, spec.OperationID, spec.SpecFingerprint) != nil {
		return appRuntime.RetainedContainer{}, fmt.Errorf("%w: %s", appRuntime.ErrRetainedVolumeChanged, volumeName)
	}
	var mounted *appRuntime.RetainedVolume
	for _, m := range inspected.Container.Mounts {
		if m.Type == mounttypes.TypeVolume && m.Name == volumeName {
			mounted = &appRuntime.RetainedVolume{Container: spec.Manifest.ID, Destination: m.Destination, Name: m.Name, CreatedAt: volume.Volume.CreatedAt}
		}
	}
	if mounted == nil {
		return appRuntime.RetainedContainer{}, fmt.Errorf("%w: %s is not mounted", appRuntime.ErrRetainedVolumeChanged, volumeName)
	}
	sandbox := appRuntime.Sandbox{ContainerID: inspected.Container.ID, SessionID: spec.SessionID, Role: serviceRole, OperationID: spec.OperationID, SpecFingerprint: spec.SpecFingerprint, ImageID: inspected.Container.Image}
	return retainedContainer(sandbox, inspected, []appRuntime.RetainedVolume{*mounted}), nil
}

// retainedVolumes lists the volume mounts of a container with each volume's
// creation time. A volume that no longer exists is ErrRetainedVolumeMissing;
// any other failure is returned as it is (temporary).
func (r *Runtime) retainedVolumes(ctx context.Context, inspected client.ContainerInspectResult, container string) ([]appRuntime.RetainedVolume, error) {
	engine, err := r.retainedVolumeEngine()
	if err != nil {
		return nil, err
	}
	var volumes []appRuntime.RetainedVolume
	for _, m := range inspected.Container.Mounts {
		if m.Type != mounttypes.TypeVolume {
			continue
		}
		if m.Name == "" {
			return nil, fmt.Errorf("%w: unnamed volume at %s", appRuntime.ErrRetainedVolumeMissing, m.Destination)
		}
		volume, err := engine.VolumeInspect(ctx, m.Name, client.VolumeInspectOptions{})
		if err != nil {
			if errdefs.IsNotFound(err) {
				return nil, fmt.Errorf("%w: %s at %s", appRuntime.ErrRetainedVolumeMissing, m.Name, m.Destination)
			}
			return nil, err
		}
		if volume.Volume.Name != m.Name {
			return nil, fmt.Errorf("%w: %s", appRuntime.ErrRetainedVolumeChanged, m.Name)
		}
		volumes = append(volumes, appRuntime.RetainedVolume{Container: container, Destination: m.Destination, Name: m.Name, CreatedAt: volume.Volume.CreatedAt})
	}
	return volumes, nil
}

func retainedContainer(sandbox appRuntime.Sandbox, inspected client.ContainerInspectResult, volumes []appRuntime.RetainedVolume) appRuntime.RetainedContainer {
	result := appRuntime.RetainedContainer{Sandbox: sandbox, Volumes: volumes}
	if state := inspected.Container.State; state != nil {
		result.Sandbox.Running = state.Running
		result.StartedAt, result.FinishedAt = state.StartedAt, state.FinishedAt
	}
	return result
}

func mountsVolumeAt(volumes []appRuntime.RetainedVolume, destination string) bool {
	for _, volume := range volumes {
		if volume.Destination == destination {
			return true
		}
	}
	return false
}

var _ appRuntime.RetainedRuntime = (*Runtime)(nil)
