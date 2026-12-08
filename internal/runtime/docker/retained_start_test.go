package docker

import (
	"context"
	"errors"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	mounttypes "github.com/moby/moby/api/types/mount"
	volumetypes "github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

// retainedEngine is a stopped workspace and a service container with their
// volumes. Every engine method it does not define panics: recovery must not
// create, remove or restart anything.
type retainedEngine struct {
	engine
	running        map[string]bool
	startedAt      map[string]string
	volumes        map[string]volumetypes.Volume
	mounts         map[string][]containertypes.MountPoint
	labels         map[string]map[string]string
	starts         []string
	volumeErr      error
	onStart        func(*retainedEngine, string)
	volumeInspects int
}

func newRetainedEngine() *retainedEngine {
	e := &retainedEngine{
		running:   map[string]bool{"workspace": false, "service": false},
		startedAt: map[string]string{"workspace": "2026-11-11T20:00:00.1Z", "service": "2026-11-11T20:00:00.1Z"},
		volumes:   map[string]volumetypes.Volume{},
		mounts:    map[string][]containertypes.MountPoint{},
		labels:    map[string]map[string]string{},
	}
	for _, mount := range []struct{ destination, name string }{{"/workspace", "anon-workspace"}, {"/home/sandbox", "anon-home"}, {"/opt/pandbox/tools", "anon-tools"}, {"/var/lib/pandbox-runtime", "anon-runtime"}} {
		e.volumes[mount.name] = volumetypes.Volume{Name: mount.name, CreatedAt: "2026-11-01T00:00:00Z"}
		e.mounts["workspace"] = append(e.mounts["workspace"], containertypes.MountPoint{Type: mounttypes.TypeVolume, Name: mount.name, Destination: mount.destination})
	}
	e.mounts["workspace"] = append(e.mounts["workspace"], containertypes.MountPoint{Type: mounttypes.TypeBind, Source: "/host", Destination: "/run/bind"})
	e.labels["workspace"] = map[string]string{managedLabel: "true", installationLabel: "installation", sessionLabel: "session", roleLabel: workspaceRole, operationLabel: "operation", specFingerprintLabel: "fingerprint", runtimeProtocolLabel: appRuntime.AgentProtocolV1, runtimeContractLabel: "8"}
	serviceVolume := serviceVolumeName("session", "mongo")
	e.volumes[serviceVolume] = volumetypes.Volume{Name: serviceVolume, CreatedAt: "2026-11-01T00:00:00Z", Labels: map[string]string{managedLabel: "true", installationLabel: "installation", sessionLabel: "session", roleLabel: serviceVolumeRole, operationLabel: "operation", specFingerprintLabel: "fingerprint"}}
	e.mounts["service"] = []containertypes.MountPoint{{Type: mounttypes.TypeVolume, Name: serviceVolume, Destination: "/data/db"}}
	e.labels["service"] = map[string]string{managedLabel: "true", installationLabel: "installation", sessionLabel: "session", roleLabel: serviceRole, operationLabel: "operation", specFingerprintLabel: "fingerprint", "io.pandbox.service-id": "mongo", "io.pandbox.service-image": "mongo:7.0"}
	return e
}

func (e *retainedEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if id == serviceContainerName("session", "mongo") {
		id = "service"
	}
	labels, ok := e.labels[id]
	if !ok {
		return client.ContainerInspectResult{}, errdefs.ErrNotFound
	}
	image := "sha256:frozen"
	if id == "service" {
		image = "sha256:mongo"
	}
	return client.ContainerInspectResult{Container: containertypes.InspectResponse{ID: id, Image: image, Config: &containertypes.Config{Labels: labels}, Mounts: e.mounts[id],
		State: &containertypes.State{Running: e.running[id], StartedAt: e.startedAt[id], FinishedAt: "2026-11-11T23:02:17Z"}}}, nil
}

func (e *retainedEngine) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	e.starts = append(e.starts, id)
	e.running[id], e.startedAt[id] = true, "2026-11-12T01:45:02.9Z"
	if e.onStart != nil {
		e.onStart(e, id)
	}
	return client.ContainerStartResult{}, nil
}

func (e *retainedEngine) VolumeInspect(_ context.Context, name string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	e.volumeInspects++
	if e.volumeErr != nil {
		return client.VolumeInspectResult{}, e.volumeErr
	}
	volume, ok := e.volumes[name]
	if !ok {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	return client.VolumeInspectResult{Volume: volume}, nil
}

func (e *retainedEngine) ImageInspect(_ context.Context, reference string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{InspectResponse: imagetypes.InspectResponse{ID: "sha256:mongo", Config: &dockerspec.DockerOCIImageConfig{}}}, nil
}

func retainedWorkspaceIdentity() appRuntime.Sandbox {
	return appRuntime.Sandbox{ContainerID: "workspace", SessionID: "session", Role: appRuntime.RoleWorkspace, OperationID: "operation", SpecFingerprint: "fingerprint", ImageID: "sha256:frozen"}
}

func retainedServiceSpec() appRuntime.ServiceResourceSpec {
	return appRuntime.ServiceResourceSpec{ContainerID: "service", SessionID: "session", OperationID: "operation", SpecFingerprint: "fingerprint",
		Manifest: environment.Service{ID: "mongo", Version: "7.0", Image: "mongo:7.0", PlatformDigest: "sha256:mongo"}}
}

func TestRetainedWorkspaceStartsTheSameContainerWithTheSameVolumes(t *testing.T) {
	e := newRetainedEngine()
	r := &Runtime{engine: e, installationID: "installation"}
	before, err := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity())
	if err != nil {
		t.Fatal(err)
	}
	if before.Sandbox.Running || before.StartedAt != "2026-11-11T20:00:00.1Z" || len(before.Volumes) != 4 || before.Volumes[0].CreatedAt != "2026-11-01T00:00:00Z" {
		t.Fatalf("observation=%+v", before)
	}
	after, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), before.Volumes)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.starts) != 1 || e.starts[0] != "workspace" || !after.Sandbox.Running || after.StartedAt == before.StartedAt {
		t.Fatalf("starts=%v after=%+v", e.starts, after)
	}
	// Running already: no second start.
	if _, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), before.Volumes); err != nil || len(e.starts) != 1 {
		t.Fatalf("second start: %v starts=%v", err, e.starts)
	}
}

func TestRetainedWorkspaceRefusesMissingAndReplacedVolumes(t *testing.T) {
	t.Run("missing-before-start", func(t *testing.T) {
		e := newRetainedEngine()
		r := &Runtime{engine: e, installationID: "installation"}
		before, _ := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity())
		delete(e.volumes, "anon-home")
		if _, err := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity()); !errors.Is(err, appRuntime.ErrRetainedVolumeMissing) {
			t.Fatalf("inspect: %v", err)
		}
		if _, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), before.Volumes); !errors.Is(err, appRuntime.ErrRetainedVolumeMissing) || len(e.starts) != 0 {
			t.Fatalf("start: %v starts=%v", err, e.starts)
		}
	})
	t.Run("mount-absent", func(t *testing.T) {
		e := newRetainedEngine()
		e.mounts["workspace"] = e.mounts["workspace"][1:]
		r := &Runtime{engine: e, installationID: "installation"}
		if _, err := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity()); !errors.Is(err, appRuntime.ErrRetainedVolumeMissing) {
			t.Fatalf("inspect: %v", err)
		}
	})
	t.Run("replaced-before-start", func(t *testing.T) {
		e := newRetainedEngine()
		r := &Runtime{engine: e, installationID: "installation"}
		before, _ := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity())
		e.volumes["anon-workspace"] = volumetypes.Volume{Name: "anon-workspace", CreatedAt: "2026-11-12T01:00:00Z"}
		if _, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), before.Volumes); !errors.Is(err, appRuntime.ErrRetainedVolumeChanged) || len(e.starts) != 0 {
			t.Fatalf("start: %v starts=%v", err, e.starts)
		}
	})
	t.Run("created-by-the-start", func(t *testing.T) {
		// Docker created an empty volume when it started the container: the
		// creation time differs from the one observed before.
		e := newRetainedEngine()
		r := &Runtime{engine: e, installationID: "installation"}
		before, _ := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity())
		e.onStart = func(e *retainedEngine, _ string) {
			e.volumes["anon-workspace"] = volumetypes.Volume{Name: "anon-workspace", CreatedAt: "2026-11-12T01:45:02Z"}
		}
		if _, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), before.Volumes); !errors.Is(err, appRuntime.ErrRetainedVolumeChanged) {
			t.Fatalf("start: %v", err)
		}
	})
	t.Run("volume-api-unavailable-is-not-missing", func(t *testing.T) {
		e := newRetainedEngine()
		e.volumeErr = context.DeadlineExceeded
		r := &Runtime{engine: e, installationID: "installation"}
		_, err := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity())
		if err == nil || errors.Is(err, appRuntime.ErrRetainedVolumeMissing) || errors.Is(err, appRuntime.ErrRetainedVolumeChanged) {
			t.Fatalf("a timeout became a verdict: %v", err)
		}
	})
}

func TestRetainedWorkspaceRefusesAForeignContainer(t *testing.T) {
	for _, label := range []string{installationLabel, sessionLabel, operationLabel, specFingerprintLabel} {
		t.Run(label, func(t *testing.T) {
			e := newRetainedEngine()
			e.labels["workspace"][label] = "other"
			r := &Runtime{engine: e, installationID: "installation"}
			if _, err := r.StartRetainedWorkspace(t.Context(), retainedWorkspaceIdentity(), nil); err == nil || len(e.starts) != 0 {
				t.Fatalf("foreign %s: %v starts=%v", label, err, e.starts)
			}
		})
	}
	e := newRetainedEngine()
	delete(e.labels, "workspace")
	r := &Runtime{engine: e, installationID: "installation"}
	if _, err := r.InspectRetainedWorkspace(t.Context(), retainedWorkspaceIdentity()); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		t.Fatalf("missing container: %v", err)
	}
}

func TestRetainedServiceVerifiesItsDataVolume(t *testing.T) {
	e := newRetainedEngine()
	r := &Runtime{engine: e, installationID: "installation"}
	observed, err := r.InspectRetainedService(t.Context(), retainedServiceSpec())
	if err != nil {
		t.Fatal(err)
	}
	if len(observed.Volumes) != 1 || observed.Volumes[0].Destination != "/data/db" || observed.Volumes[0].Container != "mongo" {
		t.Fatalf("service volumes=%+v", observed.Volumes)
	}
	name := serviceVolumeName("session", "mongo")
	volume := e.volumes[name]
	volume.Labels = map[string]string{managedLabel: "true", installationLabel: "installation", sessionLabel: "other", roleLabel: serviceVolumeRole, operationLabel: "operation", specFingerprintLabel: "fingerprint"}
	e.volumes[name] = volume
	if _, err := r.InspectRetainedService(t.Context(), retainedServiceSpec()); !errors.Is(err, appRuntime.ErrRetainedVolumeChanged) {
		t.Fatalf("foreign volume: %v", err)
	}
	delete(e.volumes, name)
	if _, err := r.InspectRetainedService(t.Context(), retainedServiceSpec()); !errors.Is(err, appRuntime.ErrRetainedVolumeMissing) {
		t.Fatalf("missing volume: %v", err)
	}
	delete(e.labels, "service")
	if _, err := r.InspectRetainedService(t.Context(), retainedServiceSpec()); !errors.Is(err, appRuntime.ErrSandboxContainerMissing) {
		t.Fatalf("missing service container: %v", err)
	}
	if len(e.starts) != 0 {
		t.Fatalf("an inspection started something: %v", e.starts)
	}
}
