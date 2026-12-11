package docker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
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
