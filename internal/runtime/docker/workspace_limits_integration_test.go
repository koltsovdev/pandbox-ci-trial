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

	"github.com/containerd/errdefs"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type disappearingLimitTarget struct {
	*client.Client
	id string
}

func (e *disappearingLimitTarget) ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error) {
	result, err := e.Client.ContainerList(ctx, options)
	if err != nil || e.id == "" {
		return result, err
	}
	_, err = e.ContainerRemove(ctx, e.id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	e.id = ""
	return result, err
}

func TestWorkspaceLimitsCreateAndLiveUpdateOnDocker(t *testing.T) {
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	runtime, err := Open(appRuntime.NewRequestID("workspace-limits"), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	capacity, err := runtime.DiscoverResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runtime.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity {
		return &appRuntime.EngineCapacity{CPUs: capacity.CPUs, MemoryBytes: capacity.MemoryBytes, ObservedAt: capacity.ObservedAt}
	})
	engine := runtime.engine.(*client.Client)
	cleanup := func(id string) {
		t.Helper()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := engine.ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !errdefs.IsNotFound(err) {
				t.Error(err)
			}
		})
	}
	create := func(t *testing.T, name string) appRuntime.Sandbox {
		t.Helper()
		workspace, err := createProvisionedWorkspace(t, ctx, runtime, appRuntime.SandboxSpec{
			SessionID: runtime.installationID + "-" + name, Image: image,
		})
		if workspace.ContainerID != "" {
			cleanup(workspace.ContainerID)
		}
		if err != nil {
			t.Fatal(err)
		}
		return workspace
	}
	running, stopped, vanishing := create(t, "running"), create(t, "stopped"), create(t, "vanishing")
	if _, err := engine.ContainerStop(ctx, stopped.ContainerID, client.ContainerStopOptions{Timeout: new(int)}); err != nil {
		t.Fatal(err)
	}
	assertDockerWorkspaceLimits(t, ctx, runtime, running, true, 0, 0)
	assertDockerWorkspaceLimits(t, ctx, runtime, stopped, false, 0, 0)
	createControl := func(role string, resources containertypes.Resources) string {
		t.Helper()
		labels := map[string]string{managedLabel: "true", installationLabel: runtime.installationID,
			roleLabel: role, sessionLabel: runtime.installationID + "-" + role}
		runtime.decorateResourceLabels(labels)
		created, err := engine.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:     &containertypes.Config{Image: image, Labels: labels},
			HostConfig: &containertypes.HostConfig{NetworkMode: "none", Resources: resources},
		})
		if err != nil {
			t.Fatal(err)
		}
		cleanup(created.ID)
		return created.ID
	}
	operator := createControl(appRuntime.RoleWorkspace, containertypes.Resources{CPUPeriod: 100_000, CPUQuota: 20_000})
	login := createControl(appRuntime.RoleLogin, containertypes.Resources{})
	sidecar := createControl("service", containertypes.Resources{})
	runtime.engine = &disappearingLimitTarget{Client: engine, id: vanishing.ContainerID}
	state, err := runtime.SaveWorkspaceLimits(ctx, 0, 10, 1)
	if err != nil || state.Settings.Revision != 1 || state.Apply == nil || state.Apply.Total == nil || *state.Apply.Total != 3 ||
		state.Apply.Applied != 2 || state.Apply.Unconfirmed != 0 || state.Apply.Failed != 1 || len(state.Apply.Issues) != 1 ||
		state.Apply.Issues[0].ContainerID != operator || state.Apply.Issues[0].Code != limitQuotaConflict {
		t.Fatalf("save = %+v, apply = %+v, err = %v", state, state.Apply, err)
	}
	quota := int64(capacity.CPUs) * 100_000_000
	assertDockerWorkspaceLimits(t, ctx, runtime, running, true, quota, 1<<30)
	assertDockerWorkspaceLimits(t, ctx, runtime, stopped, false, quota, 1<<30)
	if _, err := engine.ContainerStart(ctx, stopped.ContainerID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	assertDockerWorkspaceLimits(t, ctx, runtime, stopped, true, quota, 1<<30)
	fresh := create(t, "after-save")
	assertDockerWorkspaceLimits(t, ctx, runtime, fresh, true, quota, 1<<30)
	for _, id := range []string{operator, login, sidecar} {
		assertDockerWorkspaceLimits(t, ctx, runtime, appRuntime.Sandbox{ContainerID: id}, false, 0, 0)
	}
	inspected, err := engine.ContainerInspect(ctx, operator, client.ContainerInspectOptions{})
	if err != nil || inspected.Container.HostConfig.CPUPeriod != 100_000 || inspected.Container.HostConfig.CPUQuota != 20_000 {
		t.Fatalf("operator quota was not preserved: %v", err)
	}
	state, err = runtime.ReapplyWorkspaceLimits(ctx, 1)
	if err != nil || state.Settings.Revision != 1 || state.Apply.Applied != 3 || state.Apply.Failed != 1 {
		t.Fatalf("reapply = %+v, apply = %+v, err = %v", state, state.Apply, err)
	}
	t.Logf("PANDBOX_WORKSPACE_LIMITS_RECEIPT cpu_nano=%d memory=1073741824 swap=0 create=true running_update=true stopped_update=true vanished=excluded operator_quota=conflict", quota)

}

func assertDockerWorkspaceLimits(t *testing.T, ctx context.Context, runtime *Runtime, workspace appRuntime.Sandbox, running bool, cpu, memory int64) *containertypes.HostConfig {
	t.Helper()
	result, err := runtime.engine.ContainerInspect(ctx, workspace.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	host := result.Container.HostConfig
	if host == nil || host.NanoCPUs != cpu || host.Memory != memory || host.MemorySwap != memory || result.Container.State == nil || result.Container.State.Running != running {
		t.Fatalf("HostConfig/running limits for %s = %+v/%+v, want %d/%d/%t", workspace.ContainerID, host, result.Container.State, cpu, memory, running)
	}
	if !running {
		return host
	}
	resultCgroup, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: workspace.ContainerID, Timeout: 5 * time.Second,
		Argv: []string{"cat", "/sys/fs/cgroup/cpu.max", "/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory.swap.max"}})
	want := "max 100000 max max"
	if memory != 0 {
		want = fmt.Sprintf("%d 100000 %d 0", cpu/10_000, memory)
	}
	if got := strings.Join(strings.Fields(string(resultCgroup.Stdout)), " "); err != nil || resultCgroup.ExitCode != 0 || got != want {
		t.Fatalf("effective limits = %q, want %q, exit=%d error=%v", got, want, resultCgroup.ExitCode, err)
	}
	return host
}
