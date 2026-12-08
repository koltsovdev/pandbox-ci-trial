package docker

import (
	"context"
	"errors"
	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
	"sync"
	"testing"
)

type cacheEngine struct {
	*failureEngine
	serviceEngine
	mu      sync.Mutex
	volumes map[string]volume.Volume
	creates int
	lost    bool
}

func (e *cacheEngine) VolumeInspect(_ context.Context, name string, _ client.VolumeInspectOptions) (client.VolumeInspectResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.volumes[name]
	if !ok {
		return client.VolumeInspectResult{}, errdefs.ErrNotFound
	}
	return client.VolumeInspectResult{Volume: v}, nil
}
func (e *cacheEngine) VolumeCreate(_ context.Context, o client.VolumeCreateOptions) (client.VolumeCreateResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.volumes[o.Name]; !ok {
		e.creates++
		e.volumes[o.Name] = volume.Volume{Name: o.Name, Labels: o.Labels}
	}
	if e.lost {
		return client.VolumeCreateResult{}, errors.New("Docker acknowledgement lost")
	}
	return client.VolumeCreateResult{Volume: e.volumes[o.Name]}, nil
}
func TestDownloadCacheLostResponseConcurrencyAndOwnership(t *testing.T) {
	e := &cacheEngine{failureEngine: &failureEngine{}, volumes: map[string]volume.Volume{}, lost: true}
	r := &Runtime{engine: e, installationID: "installation"}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.EnsureDownloadCache(context.Background(), "owner"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if e.creates != 1 {
		t.Fatal("duplicate cache create", e.creates)
	}
	name := downloadCacheName("installation", "owner")
	v := e.volumes[name]
	if v.Labels[sessionLabel] != "" || v.Labels[operationLabel] != "" || v.Labels[roleLabel] != downloadCacheRole {
		t.Fatal("session deletion owns cache", v.Labels)
	}
	if err := r.EnsureDownloadCache(context.Background(), "other-owner"); err != nil || e.creates != 2 {
		t.Fatal("owner cache isolation", err, e.creates)
	}
	v.Labels[installationLabel] = "foreign"
	e.volumes[name] = v
	if err := r.EnsureDownloadCache(context.Background(), "owner"); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
		t.Fatal("foreign cache accepted", err)
	}
	spec := appRuntime.SandboxSpec{SessionID: "new", Image: "image", AgentRuntime: true, DownloadCacheOwner: "owner"}
	options, err := buildCreateOptions(spec, "installation")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range options.HostConfig.Mounts {
		if m.Target == "/var/cache/pandbox/npm" {
			found = m.Source == name
		}
	}
	if !found {
		t.Fatal("workspace does not mount owner's download cache")
	}
	spec.Role = appRuntime.RoleLogin
	if _, err := buildCreateOptions(spec, "installation"); err == nil {
		t.Fatal("auth-owner accepted workspace cache")
	}
}

func TestContextProjectionUsesOwnedWorkspaceAnonymousVolume(t *testing.T) {
	workspace, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "new", Image: "image", AgentRuntime: true}, "installation")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := workspace.Config.Volumes["/run/pandbox"]; !ok || !workspace.HostConfig.ReadonlyRootfs {
		t.Fatal("context projection is unavailable on a read-only workspace root")
	}
	login, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "login", Image: "image", AgentRuntime: true, Role: appRuntime.RoleLogin, CodexAuthOwner: true}, "installation")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := login.Config.Volumes["/run/pandbox"]; ok {
		t.Fatal("workspace context was mounted into login")
	}
}
