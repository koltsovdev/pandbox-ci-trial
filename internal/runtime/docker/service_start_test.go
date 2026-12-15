package docker

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// containersEngine holds service containers by ID, with one of them under
// the service's name, and can change them between calls.
type containersEngine struct {
	*diagnosisEngine
	name       string
	current    string
	byID       map[string]containertypes.State
	foreign    map[string]bool
	execErr    error
	inspectErr map[string]error
	aliases    map[string]string
	stateless  map[string]bool
	running    bool
	onExec     func(id string)
	onInspect  func(ref string)
	inspected  []string
	removedIDs []string
}

func containersFixture() (*Runtime, appRuntime.ServiceResourceSpec, *containersEngine) {
	base := &diagnosisEngine{}
	runtime, spec := diagnosisFixture(base)
	engine := &containersEngine{diagnosisEngine: base, name: serviceContainerName(spec.SessionID, spec.Manifest.ID), byID: map[string]containertypes.State{}, foreign: map[string]bool{}}
	runtime.engine = engine
	return runtime, spec, engine
}

func (e *containersEngine) put(id string, state containertypes.State) {
	e.byID[id], e.current = state, id
}

func (e *containersEngine) ContainerInspect(ctx context.Context, ref string, options client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	e.inspected = append(e.inspected, ref)
	if err := e.inspectErr[ref]; err != nil {
		return client.ContainerInspectResult{}, err
	}
	id := ref
	if ref == e.name {
		id = e.current
	}
	if alias, ok := e.aliases[ref]; ok {
		id = alias
	}
	state, ok := e.byID[id]
	if !ok {
		return client.ContainerInspectResult{}, errdefs.ErrNotFound
	}
	inspected, err := e.failureEngine.ContainerInspect(ctx, ref, options)
	if err != nil {
		return inspected, err
	}
	inspected.Container.ID, inspected.Container.State = id, &state
	if e.stateless[id] {
		inspected.Container.State = nil
	}
	if e.foreign[id] {
		labels := maps.Clone(inspected.Container.Config.Labels)
		labels[sessionLabel] = "another-sandbox"
		inspected.Container.Config = &containertypes.Config{Labels: labels}
	}
	if e.onInspect != nil {
		e.onInspect(ref)
	}
	return inspected, nil
}

func (e *containersEngine) ExecCreate(ctx context.Context, id string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
	e.execs++
	if e.onExec != nil {
		e.onExec(id)
	}
	if e.execErr != nil {
		return client.ExecCreateResult{}, e.execErr
	}
	return e.failureEngine.ExecCreate(ctx, id, options)
}

func (e *containersEngine) ExecInspect(ctx context.Context, id string, options client.ExecInspectOptions) (client.ExecInspectResult, error) {
	result, err := e.diagnosisEngine.ExecInspect(ctx, id, options)
	result.Running = e.running
	return result, err
}

func (e *containersEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	e.removedIDs = append(e.removedIDs, id)
	if _, ok := e.byID[id]; !ok {
		return client.ContainerRemoveResult{}, errdefs.ErrNotFound
	}
	delete(e.byID, id)
	if e.current == id {
		e.current = ""
	}
	return client.ContainerRemoveResult{}, nil
}

func (e *containersEngine) starts() int {
	return len(slices.DeleteFunc(slices.Clone(e.containerEvents), func(event string) bool { return event != "start" }))
}

var (
	runningState = containertypes.State{Status: containertypes.StateRunning, Running: true}
	exitedState  = containertypes.State{Status: containertypes.StateExited, ExitCode: 1}
)

// The process exits between the inspection and the readiness check, and the
// Engine refuses the exec with a conflict. The same container, inspected
// again, is that exit with its real code. A conflict for our own container
// in another state is not ready yet, and a container that is no longer ours
// stays an identity mismatch.
func TestServiceStartReadsAnExitThatRacedTheReadinessCheck(t *testing.T) {
	runtime, spec, engine := containersFixture()
	engine.put("container-a", runningState)
	engine.execErr = errdefs.ErrConflict
	engine.onExec = func(id string) { engine.byID[id] = exitedState }
	observed, err := runtime.ObserveServiceStart(context.Background(), spec)
	if err != nil || !observed.Exited || observed.ExitCode != 1 || observed.Ready {
		t.Fatalf("exit during the check: %+v err=%v", observed, err)
	}
	if !slices.Equal(engine.inspected, []string{engine.name, "container-a"}) || engine.starts() != 0 || len(engine.removedIDs) != 0 {
		t.Fatalf("inspected %q, starts %d, removed %q", engine.inspected, engine.starts(), engine.removedIDs)
	}

	runtime, spec, engine = containersFixture()
	engine.put("container-a", runningState)
	engine.execErr = errdefs.ErrConflict
	engine.onExec = func(id string) {
		engine.byID[id] = containertypes.State{Status: containertypes.StatePaused, Running: true, Paused: true}
	}
	if observed, err := runtime.ObserveServiceStart(context.Background(), spec); err != nil || observed.Exited || observed.Ready {
		t.Fatalf("paused during the check: %+v err=%v", observed, err)
	}

	runtime, spec, engine = containersFixture()
	engine.put("container-a", runningState)
	engine.execErr = errdefs.ErrConflict
	engine.onExec = func(id string) { engine.byID[id], engine.foreign[id] = exitedState, true }
	if observed, err := runtime.ObserveServiceStart(context.Background(), spec); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || observed.Exited {
		t.Fatalf("no longer ours after the check: %+v err=%v", observed, err)
	}
}

// When the read that is to resolve an exec conflict fails, that read's error
// alone is returned: a container gone in between, or a timeout, is no
// identity conflict and takes the service's ordinary bounded path.
func TestServiceStartClassifiesTheReadAfterAConflictOnItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		execErr      error
		then         func(*containersEngine)
	}{
		{name: "gone", reason: "resource_not_found", then: func(engine *containersEngine) { delete(engine.byID, "container-a") }},
		// A refused check that is no conflict keeps its own classification.
		{name: "check refused", reason: "permission_denied", execErr: errdefs.ErrPermissionDenied,
			then: func(engine *containersEngine) { engine.inspectErr["container-a"] = context.DeadlineExceeded }},
		// A refused re-read is not hidden behind a transient check error.
		{name: "re-read refused", reason: "permission_denied", execErr: context.DeadlineExceeded,
			then: func(engine *containersEngine) { engine.inspectErr["container-a"] = errdefs.ErrPermissionDenied }},
		{name: "timeout", reason: "dependency_unavailable", then: func(engine *containersEngine) { engine.inspectErr["container-a"] = context.DeadlineExceeded }},
		{name: "refused", reason: "permission_denied", then: func(engine *containersEngine) { engine.inspectErr["container-a"] = errdefs.ErrPermissionDenied }},
	} {
		runtime, spec, engine := containersFixture()
		engine.put("container-a", runningState)
		engine.execErr, engine.inspectErr = errdefs.ErrConflict, map[string]error{}
		if tc.execErr != nil {
			engine.execErr = tc.execErr
		}
		engine.onExec = func(string) { tc.then(engine) }
		observed, err := runtime.ObserveServiceStart(context.Background(), spec)
		if err == nil || errdefs.IsConflict(err) || appRuntime.ProvisioningReason(err) != tc.reason || observed.Exited || observed.Ready {
			t.Fatalf("%s: %+v err=%v reason=%s", tc.name, observed, err, appRuntime.ProvisioningReason(err))
		}
	}
}

// With a recorded ID the start observation is tied to that instance: a
// healthy container of ours under the service's name is neither started nor
// checked, and cannot report the recorded one ready.
func TestServiceStartObservesOnlyTheRecordedInstance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded *containertypes.State
		exited   bool
		starts   int
	}{
		{name: "recorded gone"},
		{name: "recorded exited", recorded: &exitedState, exited: true},
		{name: "recorded created", recorded: &containertypes.State{Status: containertypes.StateCreated}, starts: 1},
	} {
		runtime, spec, engine := containersFixture()
		if tc.recorded != nil {
			engine.put("container-b", *tc.recorded)
		}
		engine.put("container-c", runningState)
		spec.ContainerID = "container-b"
		observed, err := runtime.ObserveServiceStart(context.Background(), spec)
		if observed.Ready || observed.Exited != tc.exited || (tc.recorded == nil) != errdefs.IsNotFound(err) || tc.recorded != nil && err != nil {
			t.Fatalf("%s: %+v err=%v", tc.name, observed, err)
		}
		if !slices.Equal(engine.inspected, []string{"container-b"}) || engine.execs != 0 || engine.starts() != tc.starts {
			t.Fatalf("%s: inspected %q, execs %d, starts %d", tc.name, engine.inspected, engine.execs, engine.starts())
		}
	}
}

// Only a terminal Docker state carries an exit code.
func TestServiceStartReportsAnExitOnlyForATerminalState(t *testing.T) {
	for _, state := range []containertypes.State{
		{Status: containertypes.StateRestarting, ExitCode: 1},
		{Status: containertypes.StateRemoving, ExitCode: 1},
		{Status: containertypes.StateDead, ExitCode: 137},
	} {
		runtime, spec, engine := containersFixture()
		engine.put("container-a", state)
		observed, err := runtime.ObserveServiceStart(context.Background(), spec)
		terminal := state.Status == containertypes.StateDead
		if err != nil || observed.Exited != terminal || terminal && observed.ExitCode != 137 || engine.starts() != 0 {
			t.Fatalf("%s: %+v err=%v starts=%d", state.Status, observed, err, engine.starts())
		}
	}
}

// With a recorded ID only that exact container is removed. When the name
// holds another container between the lookup and the removal, that
// replacement stays; a recorded container that is already gone is no error.
func TestServiceContainerDeleteRemovesOnlyTheRecordedInstance(t *testing.T) {
	runtime, spec, engine := containersFixture()
	engine.put("container-a", exitedState)
	engine.onInspect = func(ref string) {
		if ref == "container-a" {
			delete(engine.byID, "container-a")
			engine.put("container-b", runningState)
		}
	}
	recorded := spec
	recorded.ContainerID = "container-a"
	if err := runtime.DeleteServiceContainer(context.Background(), recorded); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(engine.inspected, []string{"container-a"}) || !slices.Equal(engine.removedIDs, []string{"container-a"}) || engine.current != "container-b" {
		t.Fatalf("inspected %q, removed %q, under the name %q", engine.inspected, engine.removedIDs, engine.current)
	}
	engine.onInspect = nil
	if err := runtime.DeleteServiceContainer(context.Background(), recorded); err != nil || len(engine.removedIDs) != 1 || engine.current != "container-b" {
		t.Fatalf("an absent recorded container: err=%v removed %q", err, engine.removedIDs)
	}
	// Without a recorded ID the container under the name is removed, as at
	// sandbox deletion.
	if err := runtime.DeleteServiceContainer(context.Background(), spec); err != nil || !slices.Equal(engine.removedIDs, []string{"container-a", "container-b"}) {
		t.Fatalf("by name: err=%v removed %q", err, engine.removedIDs)
	}
}

// The probe adopts only the recorded container when it runs and is ready,
// and never starts or removes anything.
func TestServiceInstanceReadyChecksOnlyTheRecordedContainer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		state      *containertypes.State
		checkExit  int
		foreign    bool
		running    bool
		nilState   bool
		ready      bool
		mismatch   bool
		unanswered bool
		timedOut   bool
	}{
		{name: "running and ready", state: &runningState, ready: true},
		{name: "running, not ready", state: &runningState, checkExit: 1},
		{name: "check unfinished", state: &runningState, running: true, unanswered: true},
		{name: "check timed out", state: &runningState, checkExit: 124, unanswered: true, timedOut: true},
		{name: "check killed after its limit", state: &runningState, checkExit: 137, unanswered: true, timedOut: true},
		{name: "state unknown", state: &containertypes.State{}, nilState: true, unanswered: true},
		{name: "exited", state: &exitedState},
		{name: "gone"},
		{name: "not ours", state: &runningState, foreign: true, mismatch: true},
	} {
		runtime, spec, engine := containersFixture()
		if tc.state != nil {
			engine.put("container-a", *tc.state)
		}
		engine.put("container-b", runningState)
		engine.foreign["container-a"], engine.checkExit, engine.running = tc.foreign, tc.checkExit, tc.running
		engine.stateless = map[string]bool{"container-a": tc.nilState}
		spec.ContainerID = "container-a"
		ready, err := runtime.ServiceInstanceReady(context.Background(), spec)
		if ready != tc.ready || errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) != tc.mismatch || (tc.mismatch || tc.unanswered) != (err != nil) ||
			errors.Is(err, appRuntime.ErrServiceCheckTimedOut) != tc.timedOut {
			t.Fatalf("%s: ready=%t err=%v", tc.name, ready, err)
		}
		if slices.ContainsFunc(engine.inspected, func(ref string) bool { return ref != "container-a" }) || engine.starts() != 0 || len(engine.removedIDs) != 0 {
			t.Fatalf("%s: inspected %q, starts %d, removed %q", tc.name, engine.inspected, engine.starts(), engine.removedIDs)
		}
	}
}

// The probe's readiness check is a mutation: a fenced runtime dispatches no
// exec, even for a live caller.
func TestServiceInstanceReadyIsFencedAsAMutation(t *testing.T) {
	runtime, spec, engine := containersFixture()
	engine.put("container-a", runningState)
	fence, cancel := context.WithCancel(context.Background())
	cancel()
	runtime.mutationCtx = fence
	spec.ContainerID = "container-a"
	if ready, err := runtime.ServiceInstanceReady(t.Context(), spec); ready || err == nil || engine.execs != 0 {
		t.Fatalf("fenced probe: ready=%t err=%v execs=%d", ready, err, engine.execs)
	}
}

// A recorded ID that the Engine resolves to another container is refused by
// the observation, the probe and the removal alike: nothing is checked,
// started or removed.
func TestRecordedServiceReferenceMustResolveToItself(t *testing.T) {
	calls := map[string]func(*Runtime, appRuntime.ServiceResourceSpec) error{
		"observe": func(r *Runtime, spec appRuntime.ServiceResourceSpec) error {
			_, err := r.ObserveServiceStart(context.Background(), spec)
			return err
		},
		"probe": func(r *Runtime, spec appRuntime.ServiceResourceSpec) error {
			_, err := r.ServiceInstanceReady(context.Background(), spec)
			return err
		},
		"delete": func(r *Runtime, spec appRuntime.ServiceResourceSpec) error {
			return r.DeleteServiceContainer(context.Background(), spec)
		},
	}
	for name, call := range calls {
		runtime, spec, engine := containersFixture()
		engine.put("container-c", containertypes.State{Status: containertypes.StateCreated})
		engine.aliases = map[string]string{"container-b": "container-c"}
		spec.ContainerID = "container-b"
		if err := call(runtime, spec); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) || engine.execs != 0 || engine.starts() != 0 || len(engine.removedIDs) != 0 {
			t.Fatalf("%s: err=%v execs=%d starts=%d removed=%q", name, err, engine.execs, engine.starts(), engine.removedIDs)
		}
	}
}
