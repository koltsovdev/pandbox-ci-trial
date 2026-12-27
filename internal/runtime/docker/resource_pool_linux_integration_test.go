//go:build linux && dockerintegration

package docker

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// TestSystemdPoolLive exercises the production admission and delegation
// checks on a disposable installation prepared by the Linux test driver.
func TestSystemdPoolLive(t *testing.T) {
	installation := os.Getenv("PANDBOX_TEST_SLICE_INSTALLATION")
	if installation == "" {
		t.Skip("requires a dedicated systemd test host")
	}
	record := appRuntime.ResourcePoolRecord{Revision: 1, SystemdSlice: appRuntime.PoolSliceName(installation)}
	parent, err := record.CgroupParent()
	if err != nil {
		t.Fatal(err)
	}
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Fatal("missing probe image")
	}
	r, err := Open(installation, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
	defer cancel()
	store := &memoryResourcePool{}
	r.ConfigureResourcePool(store, image, "")
	r.resourcePool.slice = os.DirFS("/sys/fs/cgroup/" + parent)
	status := r.PrepareResourcePool(ctx)
	if os.Getenv("PANDBOX_TEST_SLICE_INVALID") == "1" {
		if status.Reason != "slice_unverified" || status.State != appRuntime.ResourcePoolBlocked || store.saves != 0 {
			t.Fatalf("invalid slice was accepted or failed for another reason: %+v", status)
		}
		return
	}
	if status.State != appRuntime.ResourcePoolActive || store.record != record {
		t.Fatalf("activation: %+v", status)
	}
	workspace, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "lab", Image: image}, installation)
	if err != nil {
		t.Fatal(err)
	}
	service := serviceContainerOptions(r, appRuntime.ServiceResourceSpec{SessionID: "lab", Manifest: environment.Service{ID: "mongo"}})
	var weight, legacyID string
	for _, role := range []string{workspaceRole, workspaceRole, serviceRole} {
		labels := map[string]string{managedLabel: "true", installationLabel: installation, roleLabel: role, sessionLabel: "lab"}
		admission, err := r.admitPoolCreate(ctx, labels)
		if err != nil || admission.parent != parent {
			t.Fatalf("%s admission: %+v %v", role, admission, err)
		}
		host := sandboxProbeHostConfig("none", admission.parent)
		host.CPUShares = service.HostConfig.CPUShares
		if role == workspaceRole {
			host.CPUShares = workspace.HostConfig.CPUShares
			poolWorkspaceResources(&host.Resources, admission.budget)
			if host.NanoCPUs != status.Applied.NanoCPUs {
				t.Fatal("an unsaved workspace cannot use the full shared CPU quota")
			}
		}
		if legacyID == "" {
			host.NanoCPUs = 250_000_000
		}
		created, err := r.engine.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:     &containertypes.Config{Image: image, Labels: labels, Entrypoint: []string{"/bin/sleep"}, Cmd: []string{"80"}},
			HostConfig: host,
		})
		if err != nil {
			t.Fatal(err)
		}
		if legacyID == "" {
			legacyID = created.ID
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if _, err := r.engine.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true}); err != nil {
				t.Error(err)
			}
		})
		if err := r.admitPoolStart(ctx, created.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := r.confirmPoolMember(ctx, created.ID); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile("/sys/fs/cgroup/" + parent + "/docker-" + created.ID + ".scope/cpu.weight")
		actual := strings.TrimSpace(string(raw))
		if err != nil || actual == "" || (weight != "" && weight != actual) {
			t.Fatalf("%s weight %q, workspace weight %q: %v", role, actual, weight, err)
		}
		weight = actual
		t.Logf("verified %s in %s/docker-%s.scope, shares=%d weight=%s", role, parent, created.ID, host.CPUShares, weight)
	}
	view := r.resourcePoolView(ctx)
	if view.Outcome != appRuntime.ResourcePoolProtected || view.Usage == nil || view.Usage.MemoryBytes <= 0 {
		t.Fatalf("no kernel usage for the occupied slice: %+v", view)
	}
	r.ConfigureResourcePool(store, image, "")
	r.resourcePool.slice = os.DirFS("/sys/fs/cgroup/" + parent)
	if status := r.PrepareResourcePool(ctx); status.State != appRuntime.ResourcePoolActive || store.saves != 1 {
		t.Fatalf("lost the saved slice on Manager recovery: %+v", status)
	}
	verifyLiveCPUUpgrade(t, ctx, r, legacyID, *status.Applied)
}
