//go:build dockerintegration

package docker

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// TestDesktopPoolLiveUpgrade uses an isolated installation with a sleeping
// child. It exercises the real Engine's live update of an occupied parent,
// including the affinity of a process that predates the update.
func TestDesktopPoolLiveUpgrade(t *testing.T) {
	if os.Getenv("PANDBOX_TEST_DESKTOP_POOL") != "1" {
		t.Skip("requires an isolated Docker Desktop Engine")
	}
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Fatal("set PANDBOX_TEST_SANDBOX_IMAGE to the local sandbox base image")
	}
	r, err := Open(fmt.Sprintf("desktop-placement-%d", time.Now().UnixNano()), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	info, err := r.engineInfo(ctx)
	if err != nil || info.OperatingSystem != "Docker Desktop" || info.CgroupDriver != "cgroupfs" || info.CgroupVersion != "2" || info.NCPU < 2 {
		t.Fatalf("need Docker Desktop with cgroupfs v2 and at least two CPUs: %s %s %s %d %v",
			info.OperatingSystem, info.CgroupDriver, info.CgroupVersion, info.NCPU, err)
	}
	old, err := appRuntime.NewResourcePoolBudget(&appRuntime.EngineCapacity{CPUs: info.NCPU, MemoryBytes: info.MemTotal})
	if err != nil {
		t.Fatal(err)
	}
	r.ConfigureResourcePool(&memoryResourcePool{}, image, os.Getenv(appRuntime.MacPhysicalCPUsEnv))
	start := func(options client.ContainerCreateOptions) string {
		t.Helper()
		created, err := r.engine.ContainerCreate(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			if _, err := r.engine.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
				t.Error(err)
			}
		})
		if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	parent := start(r.poolParentOptions(old))
	record := appRuntime.ResourcePoolRecord{Revision: 1, ContainerID: parent}
	if saved, err := r.resourcePool.repository.SaveResourcePoolCAS(ctx, 0, record); err != nil || !saved {
		t.Fatalf("record parent: %v", err)
	}
	r.resourcePool.record = record
	if err := r.readPoolLimits(ctx, old); err != nil {
		t.Fatal(err)
	}
	path, err := record.CgroupParent()
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{managedLabel: "true", installationLabel: r.installationID, roleLabel: workspaceRole, sessionLabel: "live"}
	r.decorateResourceLabels(labels)
	host := sandboxProbeHostConfig("none", path)
	host.NanoCPUs, host.Memory, host.MemorySwap = 250_000_000, 256<<20, 256<<20
	child := start(client.ContainerCreateOptions{
		Config:     &containertypes.Config{Image: image, Labels: labels, Entrypoint: []string{"/bin/sleep"}, Cmd: []string{"120"}},
		HostConfig: host,
	})
	if err := r.confirmPoolMember(ctx, child); err != nil {
		t.Fatal(err)
	}
	if err := r.confirmPoolAffinity(ctx, child, fmt.Sprintf("0-%d", info.NCPU-1)); err != nil {
		t.Fatalf("initial child: %v", err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), poolProbeCleanup)
		defer stop()
		if err := r.removePoolProbe(cleanup, r.poolParentName()+"-probe"); err != nil {
			t.Error(err)
		}
	})
	started := func(id string) string {
		t.Helper()
		got, err := r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil || got.Container.State == nil || !got.Container.State.Running || got.Container.State.StartedAt == "" {
			t.Fatalf("cannot confirm running container %s: %v", id, err)
		}
		return got.Container.State.StartedAt
	}
	parentStart, childStart := started(parent), started(child)
	status := r.PrepareResourcePool(ctx)
	if status.State != appRuntime.ResourcePoolActive || status.ContainerID != parent || status.Budget == nil || status.Budget.CPUSet == "" {
		t.Fatalf("live update failed: %+v", status)
	}
	if err := r.confirmPoolAffinity(ctx, child, status.Budget.CPUSet); err != nil {
		t.Fatalf("existing child after update: %v", err)
	}
	verifyLiveCPUUpgrade(t, ctx, r, child, *status.Applied)
	if started(parent) != parentStart || started(child) != childStart {
		t.Fatal("CPU placement restarted the parent or its child")
	}
}

// Both live probes start one workspace with an old local CPU quota. Check
// Docker's readback, the kernel's quota and process continuity after upgrade.
func verifyLiveCPUUpgrade(t *testing.T, ctx context.Context, r *Runtime, id string, pool appRuntime.ResourceAmount) {
	t.Helper()
	inspect := func() containertypes.InspectResponse {
		t.Helper()
		result, err := r.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		c := result.Container
		if err != nil || c.HostConfig == nil || c.State == nil || !c.State.Running || c.State.StartedAt == "" {
			t.Fatalf("cannot inspect test workspace: %v", err)
		}
		return c
	}
	before := inspect()
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return nil })
	r.reconcilePoolCPU(ctx, 0)
	after := inspect()
	if r.ResourcePoolStatus().CPUUpdatePending || before.HostConfig.NanoCPUs >= pool.NanoCPUs ||
		after.HostConfig.NanoCPUs != pool.NanoCPUs || before.HostConfig.Memory != after.HostConfig.Memory ||
		before.HostConfig.MemorySwap != after.HostConfig.MemorySwap || after.State.StartedAt != before.State.StartedAt {
		t.Fatal("failed to migrate CPU in place while preserving memory")
	}
	raw, err := r.execIn(ctx, id, "cat /sys/fs/cgroup/cpu.max")
	if err != nil || strings.TrimSpace(raw) != fmt.Sprintf("%d 100000", pool.NanoCPUs/10_000) {
		t.Fatalf("unexpected upgraded quota %q: %v", raw, err)
	}
	t.Logf("live workspace CPU updated without restart or memory change, cpu.max=%s", strings.TrimSpace(raw))
}
