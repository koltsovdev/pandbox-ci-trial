package docker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	volumetypes "github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

type ownerStorageEngine struct {
	*retentionEngine
	volumes                map[string]volumetypes.Volume
	mounts                 []containertypes.MountPoint
	policy                 containertypes.RestartPolicyMode
	lostUpdate, lostVolume bool
	volumeRemovals         []string
}

func newOwnerStorageEngine() (*ownerStorageEngine, appRuntime.Sandbox) {
	base, expected := ownedRetentionEngine()
	base.containerLabels[roleLabel] = appRuntime.RoleLogin
	expected.Role = appRuntime.RoleLogin
	return &ownerStorageEngine{retentionEngine: base, policy: containertypes.RestartPolicyUnlessStopped, volumes: map[string]volumetypes.Volume{}}, expected
}
func (e *ownerStorageEngine) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	v, err := e.failureEngine.ContainerInspect(ctx, id, o)
	if err != nil {
		return v, err
	}
	v.Container.HostConfig = &containertypes.HostConfig{RestartPolicy: containertypes.RestartPolicy{Name: e.policy}}
	v.Container.Mounts = e.mounts
	return v, nil
}
func (e *ownerStorageEngine) ContainerUpdate(_ context.Context, _ string, o client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	e.policy = o.RestartPolicy.Name
	if e.lostUpdate {
		return client.ContainerUpdateResult{}, context.DeadlineExceeded
	}
	return client.ContainerUpdateResult{}, nil
}
func (e *ownerStorageEngine) VolumeInspect(_ context.Context, name string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	v, ok := e.volumes[name]
	if !ok {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	return client.VolumeInspectResult{Volume: v}, nil
}
func (e *ownerStorageEngine) VolumeCreate(_ context.Context, o client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	v := volumetypes.Volume{Name: o.Name, Labels: o.Labels, CreatedAt: "2026-10-16T00:00:00Z", Driver: "local", Scope: "local"}
	e.volumes[o.Name] = v
	if e.lostVolume {
		return client.VolumeCreateResult{}, context.DeadlineExceeded
	}
	return client.VolumeCreateResult{Volume: v}, nil
}
func (e *ownerStorageEngine) VolumeRemove(_ context.Context, name string, o client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	if o.Force {
		return client.VolumeRemoveResult{}, errors.New("forced private volume removal")
	}
	e.volumeRemovals = append(e.volumeRemovals, name)
	delete(e.volumes, name)
	return client.VolumeRemoveResult{}, nil
}
func TestCodexHomeCreationAdoptionAndReplacementStorageLifetime(t *testing.T) {
	for _, kind := range []string{"new", "adopted"} {
		t.Run(kind, func(t *testing.T) {
			e, expected := newOwnerStorageEngine()
			e.lostVolume = true
			r := &Runtime{engine: e, installationID: "test-installation"}
			home, err := r.EnsureCodexOwnerHome(t.Context(), "connection")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "adopted" {
				name := strings.Repeat("a", 64)
				e.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: "2026-10-16T00:00:00Z", Driver: "local", Scope: "local"}
				e.mounts = []containertypes.MountPoint{{Type: mounttypes.TypeVolume, Name: name, Destination: "/home/sandbox", RW: true}}
				home, err = r.AdoptCodexOwnerHome(t.Context(), expected, "connection")
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := r.VerifyCodexOwnerHome(t.Context(), home); err != nil {
				t.Fatal(err)
			}
			spec := appRuntime.SandboxSpec{SessionID: "replacement", Image: "image", Role: appRuntime.RoleLogin, AgentRuntime: true, CodexAuthOwner: true, CodexAuthProjection: true, PrivateHome: &home}
			options, err := buildCreateOptions(spec, r.installationID)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := options.Config.Volumes["/home/sandbox"]; ok {
				t.Fatal("replacement allocated another anonymous private home")
			}
			found := false
			for _, m := range options.HostConfig.Mounts {
				if m.Target == "/home/sandbox" {
					found = m.Source == home.Volume && !m.ReadOnly
				}
			}
			if !found {
				t.Fatal("private home was not reused")
			}
			ephemeral := strings.Repeat("e", 64)
			e.volumes[ephemeral] = volumetypes.Volume{Name: ephemeral, CreatedAt: "2026-10-16T01:00:00Z", Driver: "local", Scope: "local"}
			e.mounts = append(e.mounts, containertypes.MountPoint{Type: mounttypes.TypeVolume, Name: ephemeral, Destination: "/var/lib/pandbox-runtime", RW: true})
			e.removeMakesMissing = true
			if err := r.Delete(t.Context(), expected); err != nil {
				t.Fatal(err)
			}
			if e.removeOptions.RemoveVolumes {
				t.Fatal("instance deletion may destroy adopted home")
			}
			if _, ok := e.volumes[ephemeral]; ok {
				t.Fatal("transient runtime volume leaked")
			}
			if _, ok := e.volumes[home.Volume]; !ok {
				t.Fatal("credentials removed during replacement")
			}
			if err := r.DisposeCodexOwnerHome(t.Context(), home); err != nil {
				t.Fatal(err)
			}
			if _, ok := e.volumes[home.Volume]; ok {
				t.Fatal("explicit disposal did not remove home")
			}
		})
	}
}
func TestCodexHomeAdoptionRejectsUnknownForeignAndAmbiguousStorage(t *testing.T) {
	for _, kind := range []string{"missing_mount", "duplicate_mount", "bind", "readonly", "foreign_installation", "foreign_image", "foreign_volume", "foreign_engine", "replaced_volume", "inspect_unknown"} {
		t.Run(kind, func(t *testing.T) {
			e, expected := newOwnerStorageEngine()
			name := strings.Repeat("b", 64)
			e.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: "2026-10-16T00:00:00Z", Driver: "local", Scope: "local"}
			e.mounts = []containertypes.MountPoint{{Type: mounttypes.TypeVolume, Name: name, Destination: "/home/sandbox", RW: true}}
			switch kind {
			case "missing_mount":
				e.mounts = nil
			case "duplicate_mount":
				e.mounts = append(e.mounts, e.mounts[0])
			case "bind":
				e.mounts[0].Type = mounttypes.TypeBind
			case "readonly":
				e.mounts[0].RW = false
			case "foreign_installation":
				e.containerLabels[installationLabel] = "foreign"
			case "foreign_image":
				e.containerImage = "other"
			case "foreign_volume":
				v := e.volumes[name]
				v.Labels = map[string]string{installationLabel: "foreign"}
				e.volumes[name] = v
			case "inspect_unknown":
				e.containerInspectErr = context.DeadlineExceeded
			}
			r := &Runtime{engine: e, installationID: "test-installation"}
			home, err := r.AdoptCodexOwnerHome(t.Context(), expected, "connection")
			if kind == "foreign_engine" {
				if err != nil {
					t.Fatal(err)
				}
				home.EngineID = "another-engine"
				err = r.VerifyCodexOwnerHome(t.Context(), home)
			}
			if kind == "replaced_volume" {
				if err != nil {
					t.Fatal(err)
				}
				v := e.volumes[name]
				v.CreatedAt = "2026-10-17T00:00:00Z"
				e.volumes[name] = v
				err = r.VerifyCodexOwnerHome(t.Context(), home)
			}
			if err == nil {
				t.Fatal("unproven private store accepted")
			}
			if len(e.volumeRemovals) != 0 || len(e.containerEvents) != 0 {
				t.Fatal("failed observation mutated resources")
			}
		})
	}
}
func TestCodexPredecessorStopDisablesRestartAndResolvesLostAcknowledgements(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost_acknowledgments", true: "unknown_stop"}[unknown], func(t *testing.T) {
			e, expected := newOwnerStorageEngine()
			e.lostUpdate = true
			e.stopErr = context.DeadlineExceeded
			if unknown {
				e.afterStop = func() {}
			}
			r := &Runtime{engine: e, installationID: "test-installation"}
			err := r.StopCodexOwner(t.Context(), expected)
			if unknown {
				if !errors.Is(err, appRuntime.ErrTerminationUnconfirmed) {
					t.Fatal(err)
				}
			} else if err != nil || *e.containerRunning || e.policy != containertypes.RestartPolicyDisabled {
				t.Fatal("stop proof", err)
			}
			if e.removeOptions.Force {
				t.Fatal("stop removed predecessor")
			}
		})
	}
}

func TestStaleInstanceCannotRemoveReplacedTransientVolume(t *testing.T) {
	e, expected := newOwnerStorageEngine()
	e.removed = true
	name := strings.Repeat("f", 64)
	expected.DisposableVolumes = []appRuntime.DisposableVolume{{Name: name, CreatedAt: "old-creation"}}
	e.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: "new-creation", Driver: "local", Scope: "local"}
	r := &Runtime{engine: e, installationID: "test-installation"}
	if err := r.Delete(t.Context(), expected); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
		t.Fatal("stale cleanup accepted", err)
	}
	if len(e.volumeRemovals) != 0 {
		t.Fatal("stale cleanup removed another resource")
	}
}

func TestCodexTransientCleanupAcceptsOnlyTheDockerAnonymousMarker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		labels  map[string]string
		allowed bool
	}{
		{"legacy-unlabeled", nil, true},
		{"engine-anonymous", map[string]string{"com.docker.volume.anonymous": ""}, true},
		{"foreign-owner", map[string]string{installationLabel: "foreign"}, false},
		{"extra-label", map[string]string{"com.docker.volume.anonymous": "", "foreign": "true"}, false},
		{"invalid-marker", map[string]string{"com.docker.volume.anonymous": "foreign"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, expected := newOwnerStorageEngine()
			name, created := strings.Repeat("e", 64), "2026-10-16T01:00:00Z"
			e.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: created, Driver: "local", Scope: "local", Labels: tc.labels}
			expected.DisposableVolumes = []appRuntime.DisposableVolume{{Name: name, CreatedAt: created}}
			r := &Runtime{engine: e, installationID: "test-installation"}
			err := r.removeOwnerDisposableVolumes(t.Context(), expected)
			if tc.allowed {
				if err != nil {
					t.Fatal(err)
				}
				if _, exists := e.volumes[name]; exists {
					t.Fatal("owned transient volume leaked")
				}
				if err := r.removeOwnerDisposableVolumes(t.Context(), expected); err != nil {
					t.Fatal("lost removal acknowledgment is not replayable", err)
				}
			} else {
				if !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || len(e.volumeRemovals) != 0 {
					t.Fatal("foreign volume was not protected", err)
				}
			}
		})
	}
}
func TestAuthImageVerificationUsesOnlyItsCanonicalRoleContract(t *testing.T) {
	e, _ := newOwnerStorageEngine()
	e.imageLabels = map[string]string{runtimeContractLabel: appRuntime.CurrentContractDigest()}
	r := &Runtime{engine: e, installationID: "test-installation"}
	if err := r.VerifyRoleRuntimeImage(t.Context(), "image", appRuntime.RoleLogin); !errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
		t.Fatal("workspace label accepted for auth", err)
	}
	e.imageLabels[authContractLabel] = appRuntime.ContractDigestForRole(appRuntime.RoleLogin)
	e.imageLabels[runtimeContractLabel] = "different-workspace-contract"
	if err := r.VerifyRoleRuntimeImage(t.Context(), "image", appRuntime.RoleLogin); err != nil {
		t.Fatal("workspace tuning vetoed unchanged auth contract", err)
	}
}

func TestUnitBackedCodexOwnerDeleteRemovesOnlyItsProjection(t *testing.T) {
	engine, expected := newOwnerStorageEngine()
	projection := strings.Repeat("d", 64)
	const home, tool = "pandbox-owner-home", "pandbox-tool-unit"
	engine.mounts = []containertypes.MountPoint{
		{Type: mounttypes.TypeVolume, Name: projection, Destination: "/run/pandbox", RW: true},
		{Type: mounttypes.TypeVolume, Name: tool, Destination: "/opt/pandbox/environment/units/" + strings.Repeat("a", 64)},
		{Type: mounttypes.TypeVolume, Name: home, Destination: "/home/sandbox", RW: true},
	}
	for _, mount := range engine.mounts {
		engine.volumes[mount.Name] = volumetypes.Volume{Name: mount.Name, CreatedAt: "2026-10-19T00:00:00Z", Driver: "local", Scope: "local"}
	}
	r := &Runtime{engine: engine, installationID: "test-installation"}
	observed, err := r.Inspect(t.Context(), expected.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	if got := observed.DisposableVolumes; len(got) != 1 || got[0].Name != projection {
		t.Fatalf("expected authority for the projection volume only, got %+v", got)
	}
	if err := r.Delete(t.Context(), observed); err != nil {
		t.Fatal(err)
	}
	if _, exists := engine.volumes[projection]; exists {
		t.Fatal("login projection volume leaked")
	}
	for _, name := range []string{home, tool} {
		if _, exists := engine.volumes[name]; !exists {
			t.Fatalf("persistent volume %q was removed", name)
		}
	}
}

type transientCleanupFailureEngine struct {
	*ownerStorageEngine
	loseContainerReply, failVolume, keepVolume bool
}

func (e *transientCleanupFailureEngine) ContainerRemove(ctx context.Context, id string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	result, err := e.ownerStorageEngine.ContainerRemove(ctx, id, options)
	if err != nil {
		return result, err
	}
	e.removed = true
	if e.loseContainerReply {
		e.loseContainerReply = false
		return result, context.DeadlineExceeded
	}
	return result, nil
}
func (e *transientCleanupFailureEngine) VolumeRemove(ctx context.Context, name string, options client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	if e.failVolume {
		e.failVolume = false
		return client.VolumeRemoveResult{}, errors.New("injected volume removal error")
	}
	if e.keepVolume {
		return client.VolumeRemoveResult{}, nil
	}
	return e.ownerStorageEngine.VolumeRemove(ctx, name, options)
}
func TestOwnerDeletionReusesDurableVolumeAuthorityAfterContainerDisappears(t *testing.T) {
	for _, failure := range []string{"lost-container-reply", "volume-error", "false-volume-ack"} {
		t.Run(failure, func(t *testing.T) {
			base, expected := newOwnerStorageEngine()
			name, home, neighbor := strings.Repeat("d", 64), strings.Repeat("a", 64), strings.Repeat("b", 64)
			for _, v := range []string{name, home, neighbor} {
				base.volumes[v] = volumetypes.Volume{Name: v, CreatedAt: "2026-10-19T00:00:00Z", Driver: "local", Scope: "local"}
			}
			base.mounts = []containertypes.MountPoint{{Type: mounttypes.TypeVolume, Name: name, Destination: "/workspace", RW: true}, {Type: mounttypes.TypeVolume, Name: home, Destination: "/home/sandbox", RW: true}}
			e := &transientCleanupFailureEngine{ownerStorageEngine: base, loseContainerReply: failure == "lost-container-reply", failVolume: failure == "volume-error", keepVolume: failure == "false-volume-ack"}
			r := &Runtime{engine: e, installationID: "test-installation"}
			observed, err := r.Inspect(t.Context(), expected.ContainerID)
			if err != nil {
				t.Fatal(err)
			}
			expected.DisposableVolumes = append([]appRuntime.DisposableVolume(nil), observed.DisposableVolumes...)
			if len(expected.DisposableVolumes) != 1 {
				t.Fatal("private home leaked into transient authority")
			}
			if err = r.Delete(t.Context(), expected); err == nil {
				t.Fatal("uncertain cleanup reported success")
			}
			if !base.removed {
				t.Fatal("fixture did not remove container")
			}
			if _, exists := base.volumes[name]; !exists {
				t.Fatal("failure fixture unexpectedly removed volume")
			}
			e.keepVolume = false
			restarted := &Runtime{engine: e, installationID: "test-installation"}
			if err = restarted.Delete(t.Context(), expected); err != nil {
				t.Fatal("retry lost cleanup authority", err)
			}
			if _, exists := base.volumes[name]; exists {
				t.Fatal("owned volume leaked")
			}
			for _, v := range []string{home, neighbor} {
				if _, exists := base.volumes[v]; !exists {
					t.Fatal("private/neighbor volume removed")
				}
			}
			if base.removeOptions.RemoveVolumes {
				t.Fatal("login removal bypassed verified volume cleanup")
			}
		})
	}
}
