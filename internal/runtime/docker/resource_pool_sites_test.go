package docker

import (
	"context"
	"errors"
	"testing"

	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestResourceInventorySkipsThePoolParent(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	room := engine.add("room", workspaceLabels("room"), "/docker/"+repository.record.ContainerID, true)
	inventory, err := runtime.DiscoverResources(t.Context())
	if err != nil || len(inventory.Containers) != 1 || inventory.Containers[0].ID != room.id {
		t.Fatalf("inventory = %+v, err = %v", inventory.Containers, err)
	}
}

func TestResourcePoolServiceIsCreatedUnderTheParentOrNotAtAll(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	spec := appRuntime.ServiceResourceSpec{SessionID: "room", OperationID: "op", SpecFingerprint: "fp", Manifest: environment.Service{ID: "redis", Image: "redis@sha256:abc", PlatformDigest: "sha256:def"}}
	_, _ = runtime.ensureServiceContainer(t.Context(), spec)
	service := engine.find(serviceContainerName("room", "redis"))
	if service == nil || service.host.CgroupParent != "/docker/"+repository.record.ContainerID {
		t.Fatalf("service = %+v", service)
	}
	engine.find(repository.record.ContainerID).running = false
	engine.find(repository.record.ContainerID).started++
	service.running = true
	creates := engine.creates
	spec.Manifest.ID = "mongo"
	if _, err := runtime.ensureServiceContainer(t.Context(), spec); !errors.Is(err, appRuntime.ErrResourcePoolBlocked) || engine.creates != creates {
		t.Fatalf("created while the pool is lost: %v", err)
	}
}

// cancelEngine runs one execution in a workspace whose restart the pool
// refuses; Stop may be ignored, as a lost or false reply would be.
type cancelEngine struct {
	*poolTestEngine
	execRunning     bool
	stopIgnored     bool
	stops, restarts int
}

func (e *cancelEngine) ExecInspect(ctx context.Context, id string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
	if id == "user-exec" {
		return client.ExecInspectResult{ID: id, Running: e.execRunning}, nil
	}
	return e.poolTestEngine.ExecInspect(ctx, id, options)
}

func (e *cancelEngine) ContainerStop(_ context.Context, id string, _ client.ContainerStopOptions) (client.ContainerStopResult, error) {
	e.stops++
	if !e.stopIgnored {
		e.find(id).running, e.execRunning = false, false
	}
	return client.ContainerStopResult{}, nil
}

func (e *cancelEngine) ContainerRestart(context.Context, string, client.ContainerRestartOptions) (client.ContainerRestartResult, error) {
	e.restarts++
	return client.ContainerRestartResult{}, nil
}

func TestCancelledExecutionStopsASandboxItsPoolCannotRestart(t *testing.T) {
	for _, ignored := range []bool{false, true} {
		runtime, pool, repository := newPoolTestRuntime()
		runtime.PrepareResourcePool(t.Context())
		room := pool.add("room", workspaceLabels("room"), "/docker/"+repository.record.ContainerID, true)
		pool.find(repository.record.ContainerID).running = false
		engine := &cancelEngine{poolTestEngine: pool, execRunning: true, stopIgnored: ignored}
		runtime.engine = engine
		cause := errors.New("cancelled")
		err := runtime.failExecution(room.id, "user-exec", cause)
		if engine.restarts != 0 || engine.stops != 1 || !errors.Is(err, cause) {
			t.Fatalf("ignored=%v: restarts %d, stops %d, err %v", ignored, engine.restarts, engine.stops, err)
		}
		// Only a stop read back with the execution ended confirms the end.
		if unconfirmed := errors.Is(err, appRuntime.ErrTerminationUnconfirmed); unconfirmed != ignored || errors.Is(err, appRuntime.ErrSandboxContainerStopped) == ignored {
			t.Fatalf("ignored=%v: %v", ignored, err)
		}
	}
}

func TestSandboxLimitsReportThePool(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	limits := &memoryWorkspaceLimits{settings: appRuntime.WorkspaceLimitSettings{Revision: 1, CPUPercent: 100, MemoryGB: 18}}
	runtime.ConfigureWorkspaceLimits(limits, func() *appRuntime.EngineCapacity { return &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30} })
	runtime.PrepareResourcePool(t.Context())
	parent := "/docker/" + repository.record.ContainerID
	room := engine.add("room", workspaceLabels("room"), parent, true)
	redis := engine.add("redis", map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, roleLabel: serviceRole, sessionLabel: "room"}, parent, true)
	engine.add("owner", map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, roleLabel: loginRole}, "", true)
	state, err := runtime.WorkspaceLimits(t.Context())
	if err != nil || state.Pool == nil {
		t.Fatalf("state = %+v, err = %v", state, err)
	}
	pool := state.Pool
	// The 18 GB saved before the pool do not set a new sandbox's memory.
	if pool.Outcome != appRuntime.ResourcePoolProtected || pool.Applied == nil || pool.Sandbox == nil || pool.Budget == nil ||
		*pool.Sandbox != appRuntime.DefaultWorkspaceResources(*pool.Budget) ||
		pool.Containers == nil || *pool.Containers != (appRuntime.ResourcePoolCounts{Sandboxes: 1, Services: 1, Outside: 1}) {
		t.Fatalf("pool = %+v, sandbox = %+v, containers = %+v", pool, pool.Sandbox, pool.Containers)
	}
	// A parent that stopped or restarted since the last check is not shown
	// as protecting anything, and placement is no longer reported.
	engine.find(repository.record.ContainerID).running = false
	state, _ = runtime.WorkspaceLimits(t.Context())
	if state.Pool.Outcome != appRuntime.ResourcePoolNotConfirmed || state.Pool.Containers != nil || state.Pool.Usage != nil || state.Pool.Applied != nil {
		t.Fatalf("stopped parent = %+v", state.Pool)
	}
	engine.find(repository.record.ContainerID).running = true
	engine.find(repository.record.ContainerID).started++
	if state, _ = runtime.WorkspaceLimits(t.Context()); state.Pool.Outcome != appRuntime.ResourcePoolNotConfirmed {
		t.Fatalf("restarted parent = %+v", state.Pool)
	}
	engine.find(repository.record.ContainerID).running = false
	runtime.PrepareResourcePool(t.Context())
	state, _ = runtime.WorkspaceLimits(t.Context())
	if state.Pool.Outcome != appRuntime.ResourcePoolCloseSandboxes || len(state.Pool.Affected) != 1 || state.Pool.Containers != nil || state.Pool.Applied != nil {
		t.Fatalf("lost pool = %+v", state.Pool)
	}
	// Once the owner closes the room, the parent returns with its limits.
	room.running, redis.running = false, false
	runtime.PrepareResourcePool(t.Context())
	if state, _ = runtime.WorkspaceLimits(t.Context()); state.Pool.Outcome != appRuntime.ResourcePoolProtected || state.Pool.Applied == nil || *state.Pool.Applied != state.Pool.Budget.Budget {
		t.Fatalf("returned pool = %+v", state.Pool)
	}
}
