package docker

import (
	"context"
	"errors"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

type retainedProbe struct {
	runtime     *Runtime
	record      appRuntime.DeletedFiles
	volume      appRuntime.DisposableVolume
	containerID string
}

func (r *Runtime) retainedDiskPressure(ctx context.Context, record appRuntime.DeletedFiles) (bool, error) {
	engineID, err := r.codexHomeEngineID(ctx)
	if err != nil {
		return false, err
	}
	if engineID != record.EngineID || record.InstallationID != r.installationID {
		return false, appRuntime.ErrSandboxIdentityMismatch
	}
	engine, ok := r.engine.(ownerVolumeEngine)
	if !ok {
		return false, errors.New("docker volume API unavailable")
	}
	failure := errDiskCapacityUnavailable
	for _, ref := range record.Volumes {
		if err := r.verifyProbeVolume(ctx, engine, ref); err != nil {
			failure = errors.Join(failure, err)
			continue
		}
		probe := retainedProbe{runtime: r, record: record, volume: ref}
		pressure, err := probe.measure(ctx)
		if err == nil {
			return pressure, nil
		}
		failure = errors.Join(failure, err)
	}
	return false, failure
}

func (r *Runtime) verifyProbeVolume(ctx context.Context, engine ownerVolumeEngine, ref appRuntime.DisposableVolume) error {
	volume, err := r.inspectOwnerVolume(ctx, engine, ref.Name)
	if err != nil {
		return err
	}
	if !anonymousFileVolume(volume) || volume.Volume.CreatedAt != ref.CreatedAt {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	return nil
}

func (p *retainedProbe) name() string {
	return "pandbox-" + p.runtime.installationID + "-retained-" + p.record.ID
}

func (p *retainedProbe) labels() map[string]string {
	return map[string]string{managedLabel: "true", installationLabel: p.runtime.installationID,
		roleLabel: "retained-files-probe", sessionLabel: p.record.SessionID, operationLabel: p.record.ID}
}

func (p *retainedProbe) measure(ctx context.Context) (pressure bool, failure error) {
	if err := p.remove(ctx); err != nil {
		return false, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), retainedProbeCleanupTimeout)
		defer cancel()
		failure = errors.Join(failure, p.remove(cleanup))
	}()
	if err := p.start(ctx); err != nil {
		return false, err
	}
	return p.capacity(ctx)
}

func (p *retainedProbe) start(ctx context.Context) error {
	if err := p.runtime.checkMutation(ctx); err != nil {
		return err
	}
	created, err := p.runtime.engine.ContainerCreate(ctx, p.options())
	if err != nil {
		return err
	}
	p.containerID = created.ID
	if err := p.runtime.checkMutation(ctx); err != nil {
		return err
	}
	_, err = p.runtime.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{})
	return err
}

func (p *retainedProbe) options() client.ContainerCreateOptions {
	return client.ContainerCreateOptions{Name: p.name(), Config: &containertypes.Config{
		Image: p.record.ImageID, User: "1000:1000", Entrypoint: []string{"/bin/sleep"},
		Cmd: []string{retainedProbeLifetime.String()}, Labels: p.labels()},
		HostConfig: &containertypes.HostConfig{ReadonlyRootfs: true, NetworkMode: "none", CapDrop: []string{"ALL"},
			SecurityOpt: []string{"no-new-privileges:true"}, Mounts: []mounttypes.Mount{
				{Type: mounttypes.TypeVolume, Source: p.volume.Name, Target: "/retained", ReadOnly: true}}}}
}

func (p *retainedProbe) remove(ctx context.Context) error {
	inspected, err := p.runtime.engine.ContainerInspect(ctx, p.name(), client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if inspected.Container.Config == nil || !sameProbeLabels(inspected.Container.Config.Labels, p.labels()) {
		return appRuntime.ErrSandboxIdentityMismatch
	}
	if err := p.runtime.checkMutation(ctx); err != nil {
		return err
	}
	_, err = p.runtime.engine.ContainerRemove(ctx, inspected.Container.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}
