package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/preparationlimits"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type memoryWorkspaceLimits struct {
	mu       sync.Mutex
	settings appRuntime.WorkspaceLimitSettings
}

func (s *memoryWorkspaceLimits) LoadWorkspaceLimits(context.Context) (appRuntime.WorkspaceLimitSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings, nil
}

func (s *memoryWorkspaceLimits) SaveWorkspaceLimitsCAS(_ context.Context, expected int64, settings appRuntime.WorkspaceLimitSettings) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings.Revision != expected {
		return false, nil
	}
	s.settings = settings
	return true, nil
}

type workspaceLimitTestEngine struct {
	*failureEngine
	id           string
	limits       containertypes.Resources
	updateCalls  int
	beforeUpdate func()
}

func (e *workspaceLimitTestEngine) ContainerCreate(ctx context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	_, err := e.failureEngine.ContainerCreate(ctx, options)
	e.limits = options.HostConfig.Resources
	e.containerInspectErr = nil
	return client.ContainerCreateResult{ID: e.id}, err
}

func (e *workspaceLimitTestEngine) ContainerInspect(ctx context.Context, id string, opt client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	result, err := e.failureEngine.ContainerInspect(ctx, id, opt)
	result.Container.ID = e.id
	result.Container.HostConfig = &containertypes.HostConfig{Resources: e.limits}
	return result, err
}

func (e *workspaceLimitTestEngine) ContainerUpdate(_ context.Context, _ string, opt client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	e.updateCalls++
	if e.beforeUpdate != nil {
		e.beforeUpdate()
	}
	e.limits.NanoCPUs, e.limits.Memory, e.limits.MemorySwap = opt.Resources.NanoCPUs, opt.Resources.Memory, opt.Resources.MemorySwap
	return client.ContainerUpdateResult{}, nil
}

func newWorkspaceLimitTestRuntime() (*Runtime, *workspaceLimitTestEngine, *memoryWorkspaceLimits) {
	engine := &workspaceLimitTestEngine{failureEngine: &failureEngine{containerInspectErr: errdefs.ErrNotFound}, id: strings.Repeat("a", 64)}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	repo := &memoryWorkspaceLimits{}
	runtime.ConfigureWorkspaceLimits(repo, func() *appRuntime.EngineCapacity {
		return &appRuntime.EngineCapacity{CPUs: 4, MemoryBytes: 8 << 30}
	})
	return runtime, engine, repo
}

func TestWorkspaceLimitsCreateOnlyAfterSaveAndOnlyForWorkspace(t *testing.T) {
	for _, test := range []struct {
		name, role  string
		configured  bool
		cpu, memory int64
	}{
		{name: "default", role: appRuntime.RoleWorkspace},
		{name: "workspace", role: appRuntime.RoleWorkspace, configured: true, cpu: 4_000_000_000, memory: 3 << 30},
		{name: "login", role: appRuntime.RoleLogin, configured: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, engine, _ := newWorkspaceLimitTestRuntime()
			if test.configured {
				if _, err := runtime.SaveWorkspaceLimits(t.Context(), 0, 100, 3); err != nil {
					t.Fatal(err)
				}
			} else if _, err := runtime.ReapplyWorkspaceLimits(t.Context(), 0); !errors.Is(err, appRuntime.ErrWorkspaceLimitsUnset) {
				t.Fatalf("reapply without a save = %v", err)
			}
			spec := workspaceSpec(test.name)
			spec.Role = test.role
			created, err := runtime.EnsureSandbox(t.Context(), appRuntime.ProvisioningSpec(spec))
			if err != nil || created.Outcome != appRuntime.OutcomeConfirmed {
				t.Fatalf("create = %+v %v", created, err)
			}
			got := engine.containerOptions.HostConfig.Resources
			if got.NanoCPUs != test.cpu || got.Memory != test.memory || got.MemorySwap != test.memory || engine.updateCalls != 0 || !test.configured && engine.listCalls != 0 {
				t.Fatalf("create limits CPU=%d memory=%d swap=%d, lists=%d updates=%d", got.NanoCPUs, got.Memory, got.MemorySwap, engine.listCalls, engine.updateCalls)
			}
		})
	}
}

func TestLoginAndCodexOwnerGetThePreparationEnvelopeWithAPool(t *testing.T) {
	runtime, engine, _ := newWorkspaceLimitTestRuntime()
	runtime.ConfigureResourcePool(&memoryResourcePool{}, "sha256:runtime", "")
	runtime.resourcePool.set(appRuntime.ResourcePoolUnavailable, "cgroup_v1", nil)
	spec := workspaceSpec("login")
	spec.Role = appRuntime.RoleLogin
	if created, err := runtime.EnsureSandbox(t.Context(), appRuntime.ProvisioningSpec(spec)); err != nil || created.Outcome != appRuntime.OutcomeConfirmed {
		t.Fatalf("create = %+v %v", created, err)
	}
	got := engine.containerOptions.HostConfig.Resources
	if got.NanoCPUs != preparationlimits.MaxNanoCPUs || got.Memory != preparationlimits.Memory || got.MemorySwap != got.Memory || got.CgroupParent != "" {
		t.Fatalf("owner limits = CPU %d, memory %d, swap %d, parent %q", got.NanoCPUs, got.Memory, got.MemorySwap, got.CgroupParent)
	}
}

func TestWorkspaceLimitsCreateRechecksRevisionAfterInventoryWalk(t *testing.T) {
	runtime, engine, _ := newWorkspaceLimitTestRuntime()
	if _, err := runtime.SaveWorkspaceLimits(t.Context(), 0, 80, 4); err != nil {
		t.Fatal(err)
	}
	engine.afterCreate = func() {
		setting, err := runtime.SaveWorkspaceLimits(t.Context(), 1, 10, 1)
		if err != nil || setting.Apply == nil || setting.Apply.Total == nil || *setting.Apply.Total != 0 {
			t.Fatalf("concurrent save = %+v %v", setting, err)
		}
	}
	created, err := runtime.EnsureWorkspace(t.Context(), workspaceSpec("late-create"))
	if err != nil || created.Outcome != appRuntime.OutcomeConfirmed {
		t.Fatalf("create = %+v %v", created, err)
	}
	if engine.containerOptions.HostConfig.NanoCPUs != 3_200_000_000 || engine.limits.NanoCPUs != 400_000_000 || engine.limits.Memory != 1<<30 || engine.updateCalls != 1 {
		t.Fatalf("stale create was not brought to the saved revision: CPU=%d memory=%d updates=%d", engine.limits.NanoCPUs, engine.limits.Memory, engine.updateCalls)
	}
}

type twoWorkspaceLimitTestEngine struct {
	*workspaceLimitTestEngine
	existing *workspaceLimitTestEngine
}

func (e *twoWorkspaceLimitTestEngine) ContainerInspect(ctx context.Context, id string, opt client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if id == e.existing.id {
		return e.existing.ContainerInspect(ctx, id, opt)
	}
	return e.workspaceLimitTestEngine.ContainerInspect(ctx, id, opt)
}

func (e *twoWorkspaceLimitTestEngine) ContainerUpdate(ctx context.Context, id string, opt client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	if id == e.existing.id {
		return e.existing.ContainerUpdate(ctx, id, opt)
	}
	return e.workspaceLimitTestEngine.ContainerUpdate(ctx, id, opt)
}

func TestWorkspaceLimitSaveKeepsGateUntilDispatchedUpdateReturns(t *testing.T) {
	runtime, newWorkspace, repo := newWorkspaceLimitTestRuntime()
	existing := &workspaceLimitTestEngine{
		failureEngine: &failureEngine{containerLabels: map[string]string{managedLabel: "true", installationLabel: runtime.installationID,
			roleLabel: appRuntime.RoleWorkspace, sessionLabel: "existing"}},
		id: strings.Repeat("b", 64),
	}
	newWorkspace.containerRunning = new(bool)
	newWorkspace.listed = []containertypes.Summary{{ID: existing.id, Labels: existing.containerLabels}}
	runtime.engine = &twoWorkspaceLimitTestEngine{workspaceLimitTestEngine: newWorkspace, existing: existing}
	started, finish := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	existing.beforeUpdate = func() {
		if existing.updateCalls == 1 {
			close(started)
			<-finish
		}
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	type outcome struct {
		state appRuntime.WorkspaceLimitsState
		err   error
	}
	first := make(chan outcome, 1)
	go func() {
		state, err := runtime.SaveWorkspaceLimits(ctx, 0, 20, 1)
		first <- outcome{state, err}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first update did not start")
	}
	stop()
	select {
	case got := <-first:
		if got.err != nil || got.state.Apply == nil || got.state.Apply.Unconfirmed != 1 || got.state.Apply.Applied != 0 {
			t.Fatalf("interrupted save = %+v %v", got.state, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller could not stop waiting for an update")
	}
	createCtx, cancelCreate := context.WithTimeout(t.Context(), time.Second)
	defer cancelCreate()
	spec := workspaceSpec("created-during-update")
	created, err := runtime.EnsureWorkspace(createCtx, spec)
	if err != nil || created.Outcome != appRuntime.OutcomeConfirmed {
		t.Fatalf("matching workspace Create waited for the unrelated update: %+v %v", created, err)
	}
	identity := appRuntime.OperationIdentity{SessionID: spec.SessionID, OperationID: spec.OperationID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Image}
	result, err := runtime.EnsureInitialWorkspaceStart(createCtx, created.Sandbox, identity)
	if err != nil || result.Outcome != appRuntime.OutcomeConfirmed || count(newWorkspace.containerEvents, "start") != 1 ||
		newWorkspace.updateCalls != 0 || newWorkspace.limits.NanoCPUs != 800_000_000 || newWorkspace.limits.Memory != 1<<30 {
		t.Fatalf("matching workspace did not start with revision 1: %+v %v", result, err)
	}
	wait, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := runtime.SaveWorkspaceLimits(wait, 1, 50, 2); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second revision overtook an in-flight update: %v", err)
	}
	if saved, _ := repo.LoadWorkspaceLimits(t.Context()); saved.Revision != 1 {
		t.Fatalf("later revision was persisted early: %+v", saved)
	}
	release()
	newWorkspace.listed = append(newWorkspace.listed, containertypes.Summary{ID: newWorkspace.id, Labels: newWorkspace.containerLabels})
	state, err := runtime.SaveWorkspaceLimits(t.Context(), 1, 50, 2)
	if err != nil || state.Settings.Revision != 2 || state.Apply == nil || state.Apply.Applied != 2 ||
		existing.limits.NanoCPUs != 2_000_000_000 || newWorkspace.limits.NanoCPUs != 2_000_000_000 {
		t.Fatalf("second save did not apply after the gate opened: %+v %v", state, err)
	}
}

func TestWorkspaceLimitsTrackEngineCPUsWithoutChangingRevision(t *testing.T) {
	runtime, engine, repo := newWorkspaceLimitTestRuntime()
	capacity := &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 8 << 30}
	runtime.ConfigureWorkspaceLimits(repo, func() *appRuntime.EngineCapacity { return capacity })
	if _, err := runtime.SaveWorkspaceLimits(t.Context(), 0, 80, 2); err != nil {
		t.Fatal(err)
	}
	capacity.CPUs = 6
	spec := workspaceSpec("resized-engine")
	engine.containerRunning = new(bool)
	created, err := runtime.EnsureWorkspace(t.Context(), spec)
	if err != nil || created.Outcome != appRuntime.OutcomeConfirmed || engine.containerOptions.HostConfig.NanoCPUs != 4_800_000_000 {
		t.Errorf("Create after 10→6 CPUs: %+v %v, quota=%d", created, err, engine.containerOptions.HostConfig.NanoCPUs)
	}
	capacity.CPUs = 8
	identity := appRuntime.OperationIdentity{SessionID: spec.SessionID, OperationID: spec.OperationID, SpecFingerprint: spec.SpecFingerprint, ImageID: spec.Image}
	started, err := runtime.EnsureInitialWorkspaceStart(t.Context(), created.Sandbox, identity)
	if err != nil || started.Outcome != appRuntime.OutcomeConfirmed || engine.limits.NanoCPUs != 6_400_000_000 {
		t.Errorf("Start after 6→8 CPUs in the same revision: %+v %v, quota=%d", started, err, engine.limits.NanoCPUs)
	}
	engine.listed = []containertypes.Summary{{ID: engine.id, Labels: engine.containerLabels}}
	capacity.CPUs = 6
	reapplied, err := runtime.ReapplyWorkspaceLimits(t.Context(), 1)
	if err != nil || reapplied.Settings.Revision != 1 || reapplied.Apply == nil || reapplied.Apply.Applied != 1 ||
		engine.limits.NanoCPUs != 4_800_000_000 || engine.limits.Memory != 2<<30 || engine.limits.MemorySwap != 2<<30 {
		t.Fatalf("Reapply after 8→6 CPUs: %+v %v, limits=%+v", reapplied, err, engine.limits)
	}
}

func TestWorkspaceLimitsDoNotDispatchWithUnknownCapacity(t *testing.T) {
	runtime, engine, repo := newWorkspaceLimitTestRuntime()
	capacity := &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 8 << 30}
	runtime.ConfigureWorkspaceLimits(repo, func() *appRuntime.EngineCapacity { return capacity })
	if _, err := runtime.SaveWorkspaceLimits(t.Context(), 0, 80, 2); err != nil {
		t.Fatal(err)
	}
	capacity = nil
	created, err := runtime.EnsureWorkspace(t.Context(), workspaceSpec("unknown-capacity"))
	if !errors.Is(err, appRuntime.ErrWorkspaceCapacityUnknown) || created.Reason != "engine_capacity_unknown" || engine.createCalls != 0 {
		t.Errorf("Create with unknown capacity = %+v %v, creates=%d", created, err, engine.createCalls)
	}
	if _, err := runtime.ReapplyWorkspaceLimits(t.Context(), 1); !errors.Is(err, appRuntime.ErrWorkspaceCapacityUnknown) || engine.listCalls != 1 {
		t.Errorf("Reapply with unknown capacity = %v, lists=%d", err, engine.listCalls)
	}
}

func TestWorkspaceLimitsSetOrdinaryCreateAndProtectLegacyConfirmationOnApply(t *testing.T) {
	for _, test := range []struct {
		name         string
		confirmation bool
	}{
		{name: "confirmation", confirmation: true},
		{name: "ordinary"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, engine, _ := newWorkspaceLimitTestRuntime()
			engine.info.NCPU = 4
			spec := workspaceSpec(test.name)
			create := func(name string) {
				t.Helper()
				engine.containerInspectErr = errdefs.ErrNotFound
				result, err := runtime.EnsureWorkspace(t.Context(), spec)
				if err != nil || result.Outcome != appRuntime.OutcomeConfirmed {
					t.Fatalf("%s Create = %+v %v", name, result, err)
				}
			}
			assertLimits := func(stage string, limits containertypes.Resources, cpu, memory int64) {
				t.Helper()
				if test.confirmation && !strings.HasPrefix(stage, "Create ") {
					cpu = min(cpu, preparationlimits.MaxNanoCPUs)
					memory = min(memory, preparationlimits.Memory)
					if limits.CPUShares != preparationlimits.CPUShares || limits.PidsLimit == nil || *limits.PidsLimit != preparationlimits.PIDs {
						t.Errorf("%s changed confirmation shares or PIDs: %+v", stage, limits)
					}
				}
				if limits.NanoCPUs != cpu || limits.Memory != memory || limits.MemorySwap != memory {
					t.Errorf("%s CPU=%d memory=%d swap=%d, want %d/%d/%d", stage, limits.NanoCPUs, limits.Memory, limits.MemorySwap, cpu, memory, memory)
				}
			}
			save := func(expected int64, cpuPercent int, memoryGB int64, wantApplied int) {
				t.Helper()
				state, err := runtime.SaveWorkspaceLimits(t.Context(), expected, cpuPercent, memoryGB)
				if err != nil || state.Settings.Revision != expected+1 || state.Apply == nil || state.Apply.Applied != wantApplied {
					t.Fatalf("Save = %+v %v", state, err)
				}
			}
			reapply := func(revision int64) {
				t.Helper()
				state, err := runtime.ReapplyWorkspaceLimits(t.Context(), revision)
				if err != nil || state.Settings.Revision != revision || state.Apply == nil || state.Apply.Applied != 1 {
					t.Fatalf("Reapply = %+v %v", state, err)
				}
			}

			save(0, 100, 3, 0)
			create("above cap")
			assertLimits("Create above cap", engine.containerOptions.HostConfig.Resources, 4_000_000_000, 3<<30)
			if test.confirmation {
				// Simulate the labels and resource settings of a retained legacy probe.
				engine.containerLabels[environmentConfirmationLabel] = "true"
				engine.limits.CPUShares = preparationlimits.CPUShares
				pids := int64(preparationlimits.PIDs)
				engine.limits.PidsLimit = &pids
			}
			engine.listed = []containertypes.Summary{{ID: engine.id, Labels: engine.containerLabels, ImageID: engine.containerImage}}
			reapply(1)
			assertLimits("Reapply above cap", engine.limits, 4_000_000_000, 3<<30)

			save(1, 10, 1, 1)
			assertLimits("Save below cap", engine.limits, 400_000_000, 1<<30)
			assertLimits("confirmed below cap", engine.limits, 400_000_000, 1<<30)

			save(2, 100, 3, 1)
			assertLimits("Save above cap", engine.limits, 4_000_000_000, 3<<30)
		})
	}
}

// Simulate the Manager restart that installs automatic CPU on a Mac with
// an old 10% setting. The two containers have different memory readbacks.
func TestResourcePoolSharesCPUAfterUpgrade(t *testing.T) {
	r, engine, record := newPoolTestRuntime()
	engine.info.OperatingSystem = "Docker Desktop"
	engine.info.MemTotal = 27_269_222_400
	r.resourcePool.macPhysicalCPUs = "8"
	status := r.PrepareResourcePool(t.Context())
	if status.Applied == nil || status.Applied.NanoCPUs != 6_000_000_000 {
		t.Fatalf("bad pool: %+v", status)
	}
	parent := engine.find(record.record.ContainerID)
	path := "/docker/" + parent.id
	live := engine.add("one", workspaceLabels("one"), path, true)
	stopped := engine.add("two", workspaceLabels("two"), path, false)
	for _, room := range []*poolContainer{live, stopped} {
		room.host.NanoCPUs = 1_000_000_000
		room.host.Memory, room.host.MemorySwap = 3<<30, 4<<30
	}
	live.host.Memory, live.host.MemorySwap = status.Applied.MemoryBytes, status.Applied.MemoryBytes
	old := appRuntime.WorkspaceLimitSettings{Revision: 7, CPUPercent: 10, MemoryGB: 22}
	store := &memoryWorkspaceLimits{settings: old}
	r.ConfigureResourcePool(record, "sha256:runtime", "8")
	r.PrepareResourcePool(t.Context())
	// No resource sampler has run yet.
	r.ConfigureWorkspaceLimits(store, func() *appRuntime.EngineCapacity { return nil })
	// A new room gets the pool CPU and half the pool memory, not the old
	// 10% and 22 GiB, which stay saved for a release without the pool.
	half := appRuntime.DefaultWorkspaceResources(*status.Budget)
	var created containertypes.Resources
	if err := r.newWorkspaceResources(t.Context(), &created, status.Budget); err != nil ||
		created.NanoCPUs != status.Applied.NanoCPUs || created.Memory != half.MemoryBytes || created.MemorySwap != created.Memory {
		t.Fatalf("new room inherited stale limits: %+v %v", created, err)
	}
	starts, updates := len(engine.starts), engine.updates
	if !r.ResourcePoolStatus().CPUUpdatePending {
		t.Fatal("no migration on activation")
	}
	r.reconcilePoolCPU(t.Context(), 0)
	next, err := r.WorkspaceLimits(t.Context())
	if err != nil || next.Settings != old || next.Pool == nil || next.Pool.CPUUpdatePending ||
		next.Pool.Sandbox == nil || *next.Pool.Sandbox != half {
		t.Fatalf("shared limits: %+v %v", next, err)
	}
	// An open tab from before the upgrade cannot bring the old limits back.
	if _, err := r.ReapplyWorkspaceLimits(t.Context(), old.Revision); !errors.Is(err, appRuntime.ErrWorkspaceLimitsAutomatic) || store.settings != old {
		t.Fatalf("old reapply under the pool = %v, settings %+v", err, store.settings)
	}
	if !live.running || stopped.running || live.host.Memory != status.Applied.MemoryBytes || live.host.MemorySwap != live.host.Memory ||
		stopped.host.Memory != 3<<30 || stopped.host.MemorySwap != 4<<30 {
		t.Fatal("changed runtime state or memory")
	}
	for _, room := range []*poolContainer{live, stopped} {
		if room.host.CgroupParent != path || room.host.NanoCPUs != status.Applied.NanoCPUs {
			t.Fatalf("unexpected workspace limits: %+v", room.host.Resources)
		}
	}
	r.PrepareResourcePool(t.Context())
	r.reconcilePoolCPU(t.Context(), 0)
	if len(engine.starts) != starts || engine.updates != updates+2 || parent.host.NanoCPUs != 6_000_000_000 || parent.host.CpusetCpus != "0-5" {
		t.Fatal("restarted a container, repeated an update or changed the shared parent")
	}
}

func TestResourcePoolCPUOnlyRaisesConfirmedMembersAndRetries(t *testing.T) {
	r, engine, record := newPoolTestRuntime()
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return nil })
	status := r.PrepareResourcePool(t.Context())
	path := "/docker/" + record.record.ContainerID
	busy := engine.add("busy", workspaceLabels("busy"), path, true)
	busy.host.NanoCPUs = 1e9
	other := engine.add("legacy", workspaceLabels("legacy"), "", true)
	other.host.NanoCPUs = 1e9
	quota := engine.add("quota", workspaceLabels("quota"), path, true)
	quota.host.CPUQuota = 12345
	serviceLabels := workspaceLabels("busy")
	serviceLabels[roleLabel] = serviceRole
	service := engine.add("redis", serviceLabels, path, true)
	service.host.NanoCPUs = 1e9
	r.resourcePool.set(appRuntime.ResourcePoolBlocked, "parent_unconfirmed", nil)
	r.reconcilePoolCPU(t.Context(), 0)
	if busy.host.NanoCPUs != 1e9 {
		t.Fatal("widened while blocked")
	}
	r.PrepareResourcePool(t.Context())
	engine.find(record.record.ContainerID).running = false
	r.reconcilePoolCPU(t.Context(), 0)
	if busy.host.NanoCPUs != 1e9 {
		t.Fatal("widened after parent stopped")
	}
	engine.find(record.record.ContainerID).running = true
	r.reconcilePoolCPU(t.Context(), 0)
	if !r.ResourcePoolStatus().CPUUpdatePending || busy.host.NanoCPUs != status.Applied.NanoCPUs ||
		other.host.NanoCPUs != 1e9 || service.host.NanoCPUs != 1e9 || quota.host.CPUQuota != 12345 {
		t.Fatal("failed to distinguish workspaces, foreign parents, services or operator quotas")
	}
	delete(engine.containers, other.id)
	delete(engine.containers, quota.id)
	r.reconcilePoolCPU(t.Context(), 0)
	if r.ResourcePoolStatus().CPUUpdatePending {
		t.Fatal("did not clear pending on retry")
	}
}

func TestResourcePoolCPUWaitsForOlderLimitWrite(t *testing.T) {
	r, engine, record := newPoolTestRuntime()
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30} })
	status := r.PrepareResourcePool(t.Context())
	room := engine.add("room", workspaceLabels("room"), "/docker/"+record.record.ContainerID, true)
	room.host.NanoCPUs = 1e9
	mutation, err := r.workspaceLimits.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer cancel()
	r.reconcilePoolCPU(ctx, 0)
	mutation.unlock()
	if room.host.NanoCPUs != 1e9 || !r.ResourcePoolStatus().CPUUpdatePending {
		t.Fatal("raced an in-flight update")
	}
	r.reconcilePoolCPU(t.Context(), 0)
	memory := room.host.Memory
	if _, err := r.SaveWorkspaceLimits(t.Context(), 0, 10, 2); !errors.Is(err, appRuntime.ErrWorkspaceLimitsAutomatic) ||
		room.host.NanoCPUs != status.Applied.NanoCPUs || room.host.Memory != memory {
		t.Fatalf("old client changed a pooled room: %+v %v", room.host.Resources, err)
	}
}

type ignoredCPUUpdate struct{ *poolTestEngine }

func (ignoredCPUUpdate) ContainerUpdate(context.Context, string, client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	return client.ContainerUpdateResult{}, nil
}

func TestResourcePoolCPUChecksReadbackAndRetries(t *testing.T) {
	r, engine, record := newPoolTestRuntime()
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return nil })
	status := r.PrepareResourcePool(t.Context())
	room := engine.add("room", workspaceLabels("room"), "/docker/"+record.record.ContainerID, true)
	room.host.NanoCPUs = 1e9
	r.engine = ignoredCPUUpdate{engine}
	r.reconcilePoolCPU(t.Context(), 0)
	view, err := r.WorkspaceLimits(t.Context())
	if err != nil || !view.Pool.CPUUpdatePending || room.host.NanoCPUs != 1e9 {
		t.Fatalf("an ignored request was shown as effective: %+v, %v", view, err)
	}
	r.engine = engine
	r.reconcilePoolCPU(t.Context(), 0)
	if r.ResourcePoolStatus().CPUUpdatePending || room.host.NanoCPUs != status.Applied.NanoCPUs {
		t.Fatal("did not confirm retried update")
	}
}

func TestResourcePoolCPURetryBacksOffToFiveMinutes(t *testing.T) {
	want := map[int]time.Duration{0: 30 * time.Second, 1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute,
		4: 4 * time.Minute, 5: 5 * time.Minute, 6: 5 * time.Minute, 1000: 5 * time.Minute}
	for failures, delay := range want {
		if got := poolCPURetryDelay(failures); got != delay {
			t.Errorf("poolCPURetryDelay(%d) = %v, want %v", failures, got, delay)
		}
	}
}

func poolLogRecords(t *testing.T, buffer *bytes.Buffer, event string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buffer.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if record["event"] == event {
			records = append(records, record)
		}
	}
	return records
}

// Graylog keeps only fields named in the GELF schema, with their declared type.
func assertGELFFields(t *testing.T, record map[string]any) {
	t.Helper()
	// The registry compiled into the binary: e2e images run tests without sources.
	schema, err := observability.GELFFieldTypes()
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range record {
		if key == "time" || key == "level" || key == "msg" {
			continue
		}
		if !observability.GELFValueMatches(schema["_"+key], value) {
			t.Errorf("field %s (%T) is %q in the GELF schema", key, value, schema["_"+key])
		}
	}
}

// A failed pass reports itself so the loop can back off, keeps the pending
// flag and logs no raise. Only a raise the Engine read back is logged.
func TestResourcePoolCPUReportsFailureAndLogsOnlyConfirmedRaise(t *testing.T) {
	r, engine, record := newPoolTestRuntime()
	var logs bytes.Buffer
	r.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return nil })
	if r.reconcilePoolCPU(t.Context(), 0) {
		t.Fatal("an unchecked pool reported a failed pass")
	}
	status := r.PrepareResourcePool(t.Context())
	room := engine.add("room", workspaceLabels("room"), "/docker/"+record.record.ContainerID, true)
	room.host.NanoCPUs = 1e9
	r.engine = ignoredCPUUpdate{engine}
	if !r.reconcilePoolCPU(t.Context(), 2) || !r.ResourcePoolStatus().CPUUpdatePending {
		t.Fatal("an ignored update was not reported as a failed pass")
	}
	if raised := poolLogRecords(t, &logs, "sandbox_cpu_raised"); len(raised) != 0 {
		t.Fatalf("logged an unconfirmed raise: %v", raised)
	}
	pending := poolLogRecords(t, &logs, "sandbox_cpu_update_pending")
	if len(pending) != 1 || pending[0]["sandbox_id"] != "room" || pending[0]["failures"] != float64(3) ||
		pending[0]["retry_after_ms"] != float64((2*time.Minute).Milliseconds()) {
		t.Fatalf("pending log: %v", pending)
	}
	assertGELFFields(t, pending[0])
	r.engine = engine
	if r.reconcilePoolCPU(t.Context(), 3) || r.ResourcePoolStatus().CPUUpdatePending {
		t.Fatal("a confirmed pass was reported as failed")
	}
	raised := poolLogRecords(t, &logs, "sandbox_cpu_raised")
	if len(raised) != 1 || raised[0]["sandbox_id"] != "room" || raised[0]["container_id"] != room.id ||
		raised[0]["pool_nano_cpus"] != float64(status.Applied.NanoCPUs) {
		t.Fatalf("raise log: %v", raised)
	}
	assertGELFFields(t, raised[0])
	if r.reconcilePoolCPU(t.Context(), 0); len(poolLogRecords(t, &logs, "sandbox_cpu_raised")) != 1 {
		t.Fatal("a confirmed pool rescanned or logged again")
	}
}

// The loop runs its first pass at once and stops with the Manager context.
func TestResourcePoolCPULoopStopsWithContext(t *testing.T) {
	r, _, _ := newPoolTestRuntime()
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return nil })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.RunPoolCPUReconciliation(ctx) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciliation loop did not stop")
	}
}
