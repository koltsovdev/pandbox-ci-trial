package docker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/containerd/errdefs"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type memoryResourcePool struct {
	mu     sync.Mutex
	record appRuntime.ResourcePoolRecord
	saves  int
}

func (s *memoryResourcePool) LoadResourcePool(context.Context) (appRuntime.ResourcePoolRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.record, nil
}

func (s *memoryResourcePool) SaveResourcePoolCAS(_ context.Context, expected int64, record appRuntime.ResourcePoolRecord) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.record.Revision != expected || record.Revision != expected+1 {
		return false, nil
	}
	s.record = record
	s.saves++
	return true, nil
}

type poolContainer struct {
	id        string
	name      string
	config    containertypes.Config
	host      containertypes.HostConfig
	running   bool
	started   int
	startMask string
}

// poolTestEngine is a small in-memory Engine. Exec in the parent reads back
// the parent's own limits or a member's populated state, like the shell
// commands in the parent's cgroup namespace would.
type poolTestEngine struct {
	*failureEngine
	info          system.Info
	containers    map[string]*poolContainer
	next          int
	starts        []string
	creates       int
	updates       int
	execs         []string
	startErr      map[string]error
	inspectErr    error
	subtree       string
	lastExecFor   string
	probeCode     int    // exit code of the cgroup delegation probe
	effectiveCPUs string // simulate the kernel ignoring a requested mask
	probeCPUs     string // override affinity inside the child
	createdHost   map[string]containertypes.HostConfig
}

func newPoolTestEngine() *poolTestEngine {
	return &poolTestEngine{failureEngine: &failureEngine{}, info: system.Info{NCPU: 10, MemTotal: 20 << 30, CgroupDriver: "cgroupfs", CgroupVersion: "2"},
		containers: map[string]*poolContainer{}, startErr: map[string]error{}, subtree: "cpu memory pids"}
}

func (e *poolTestEngine) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	return client.SystemInfoResult{Info: e.info}, nil
}

func (e *poolTestEngine) find(ref string) *poolContainer {
	if c, ok := e.containers[ref]; ok {
		return c
	}
	for _, c := range e.containers {
		if c.name == ref {
			return c
		}
	}
	return nil
}

func (e *poolTestEngine) add(name string, labels map[string]string, cgroupParent string, running bool) *poolContainer {
	e.next++
	c := &poolContainer{id: fmt.Sprintf("%064x", e.next), name: name, config: containertypes.Config{Labels: labels}, running: running}
	c.host.CgroupParent = cgroupParent
	e.containers[c.id] = c
	return c
}

func (e *poolTestEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.creates++
	if e.find(options.Name) != nil {
		return client.ContainerCreateResult{}, errdefs.ErrConflict
	}
	c := e.add(options.Name, options.Config.Labels, "", false)
	c.config, c.host = *options.Config, *options.HostConfig
	if e.createdHost == nil {
		e.createdHost = map[string]containertypes.HostConfig{}
	}
	e.createdHost[options.Name] = c.host
	return client.ContainerCreateResult{ID: c.id}, nil
}

func (e *poolTestEngine) ContainerStart(_ context.Context, id string, _ client.ContainerStartOptions) (client.ContainerStartResult, error) {
	e.starts = append(e.starts, id)
	if err := e.startErr[id]; err != nil {
		return client.ContainerStartResult{}, err
	}
	c := e.find(id)
	if c == nil {
		return client.ContainerStartResult{}, errdefs.ErrNotFound
	}
	c.startMask = c.host.CpusetCpus
	c.running = true
	c.started++
	return client.ContainerStartResult{}, nil
}

func (e *poolTestEngine) startsOf(id string, from int) int {
	n := 0
	for _, started := range e.starts[from:] {
		if started == id {
			n++
		}
	}
	return n
}

func (e *poolTestEngine) ContainerInspect(_ context.Context, ref string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if e.inspectErr != nil {
		return client.ContainerInspectResult{}, e.inspectErr
	}
	c := e.find(ref)
	if c == nil {
		return client.ContainerInspectResult{}, errdefs.ErrNotFound
	}
	config, host := c.config, c.host
	return client.ContainerInspectResult{Container: containertypes.InspectResponse{ID: c.id, Name: "/" + c.name, Image: config.Image, Config: &config, HostConfig: &host,
		State: &containertypes.State{Running: c.running, StartedAt: fmt.Sprintf("run-%d", c.started)}}}, nil
}

func (e *poolTestEngine) ContainerList(_ context.Context, options client.ContainerListOptions) (client.ContainerListResult, error) {
	var items []containertypes.Summary
	for _, c := range e.containers {
		state := containertypes.StateExited
		if c.running {
			state = containertypes.StateRunning
		}
		if options.All || c.running {
			items = append(items, containertypes.Summary{ID: c.id, Labels: c.config.Labels, State: state})
		}
	}
	return client.ContainerListResult{Items: items}, nil
}

func (e *poolTestEngine) ContainerRemove(_ context.Context, id string, _ client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	if e.find(id) == nil {
		return client.ContainerRemoveResult{}, errdefs.ErrNotFound
	}
	delete(e.containers, e.find(id).id)
	return client.ContainerRemoveResult{}, nil
}

func (e *poolTestEngine) ContainerUpdate(_ context.Context, id string, options client.ContainerUpdateOptions) (client.ContainerUpdateResult, error) {
	e.updates++
	c := e.find(id)
	if c == nil {
		return client.ContainerUpdateResult{}, errdefs.ErrNotFound
	}
	c.host.NanoCPUs, c.host.Memory, c.host.MemorySwap = options.Resources.NanoCPUs, options.Resources.Memory, options.Resources.MemorySwap
	c.host.CpusetCpus = options.Resources.CpusetCpus
	return client.ContainerUpdateResult{}, nil
}

func (e *poolTestEngine) ExecCreate(_ context.Context, id string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
	e.lastExecFor = id
	e.execs = append(e.execs, options.Cmd[len(options.Cmd)-1])
	return client.ExecCreateResult{ID: "exec"}, nil
}

func (e *poolTestEngine) execOutput() (string, int) {
	parent := e.find(e.lastExecFor)
	script := e.execs[len(e.execs)-1]
	if parent == nil || !parent.running {
		return "", 1
	}
	if script == poolCgroupProbe {
		return "", e.probeCode
	}
	if script == poolAffinityProbe {
		mask := e.probeCPUs
		if mask == "" {
			mask = e.find(strings.TrimPrefix(parent.host.CgroupParent, "/docker/")).host.CpusetCpus
		}
		return "Cpus_allowed_list:\t" + mask + "\n", 0
	}
	if script == appRuntime.ResourcePoolReadScript || script == appRuntime.ResourcePoolReadScript+" cpuset.cpus.effective" {
		out := fmt.Sprintf("%s\n%d %d\n%d\n0\n", e.subtree, parent.host.NanoCPUs/10_000, 100_000, parent.host.Memory)
		if strings.HasSuffix(script, "cpuset.cpus.effective") {
			mask := parent.host.CpusetCpus
			if e.effectiveCPUs != "" {
				mask = e.effectiveCPUs
			}
			out += mask + "\n"
		}
		return out, 0
	}
	for _, c := range e.containers {
		if c.running && c.host.CgroupParent == "/docker/"+parent.id && strings.Contains(script, "/"+c.id+"/") {
			return "populated 1\n", 0
		}
	}
	return "", 1
}

func (e *poolTestEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	output, _ := e.execOutput()
	local, peer := net.Pipe()
	peer.Close()
	return client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: local, Reader: bufio.NewReader(framed(output))}}, nil
}

func (e *poolTestEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	_, code := e.execOutput()
	return client.ExecInspectResult{ID: "exec", ExitCode: code}, nil
}

const poolTestInstallation = "test-installation"

func newPoolTestRuntime() (*Runtime, *poolTestEngine, *memoryResourcePool) {
	engine := newPoolTestEngine()
	runtime := &Runtime{engine: engine, installationID: poolTestInstallation}
	repository := &memoryResourcePool{}
	runtime.ConfigureResourcePool(repository, "sha256:runtime", "")
	return runtime, engine, repository
}

// The path probe keeps the HostConfig it had before it began to share the
// capability probe's sandbox profile.
func TestResourcePoolPathProbeHostConfigIsTheSandboxProfile(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolActive {
		t.Fatalf("status = %+v", status)
	}
	pids, init := int64(-1), true
	want := containertypes.HostConfig{Init: &init, NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, CapAdd: []string{"SETUID", "SETGID"},
		CgroupnsMode: containertypes.CgroupnsModePrivate, SecurityOpt: []string{"no-new-privileges:true", "writable-cgroups:true"},
		Resources: containertypes.Resources{PidsLimit: &pids, CgroupParent: "/docker/" + repository.record.ContainerID}, Tmpfs: map[string]string{"/tmp": "rw,noexec,nosuid,size=16m"}}
	if got, ok := engine.createdHost[runtime.poolParentName()+"-probe"]; !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("path probe host config = %+v, want %+v", got, want)
	}
}

func workspaceLabels(session string) map[string]string {
	return map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, roleLabel: workspaceRole, sessionLabel: session}
}

func TestResourcePoolCreatesVerifiedParentOnce(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	status := runtime.PrepareResourcePool(t.Context())
	// The parent, and the path probe that ran below it and was removed.
	if status.State != appRuntime.ResourcePoolActive || status.Reason != "" || repository.saves != 1 || engine.creates != 2 || len(engine.containers) != 1 {
		t.Fatalf("status = %+v, saves = %d, creates = %d", status, repository.saves, engine.creates)
	}
	parent := engine.find(repository.record.ContainerID)
	if parent == nil || !parent.running || parent.name != "pandbox-"+poolTestInstallation+"-pool" {
		t.Fatalf("parent = %+v", parent)
	}
	host := parent.host
	if host.CgroupParent != "/docker" || host.CgroupnsMode != containertypes.CgroupnsModePrivate || host.Init == nil || *host.Init ||
		!hasString(host.SecurityOpt, "writable-cgroups:true") || host.RestartPolicy.Name != containertypes.RestartPolicyDisabled ||
		host.NanoCPUs != 7_500_000_000 || host.Memory != 16<<30 || host.MemorySwap != host.Memory || !host.ReadonlyRootfs || host.NetworkMode != "none" {
		t.Fatalf("parent host config = %+v", host)
	}
	if status.Applied == nil || *status.Applied != status.Budget.Budget || status.ContainerID != parent.id {
		t.Fatalf("applied = %+v, budget = %+v", status.Applied, status.Budget)
	}
	// A second check reads the parent again but neither creates nor re-reads
	// the cgroup of the same run.
	execs := len(engine.execs)
	if again := runtime.PrepareResourcePool(t.Context()); again.State != appRuntime.ResourcePoolActive || engine.creates != 2 || len(engine.execs) != execs {
		t.Fatalf("again = %+v, creates = %d, execs = %d", again, engine.creates, len(engine.execs)-execs)
	}
	admission, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room-a"))
	if err != nil || admission.parent != "/docker/"+parent.id || admission.budget == nil || admission.budget.Budget != status.Budget.Budget {
		t.Fatalf("admission = %+v, %v", admission, err)
	}
}

func TestResourcePoolUnavailableKeepsPreviousBehaviour(t *testing.T) {
	for _, test := range []struct {
		name   string
		info   system.Info
		reason string
	}{
		{"systemd", system.Info{NCPU: 8, MemTotal: 16 << 30, CgroupDriver: "systemd", CgroupVersion: "2"}, "cgroup_driver_systemd"},
		{"cgroup-v1", system.Info{NCPU: 8, MemTotal: 16 << 30, CgroupDriver: "cgroupfs", CgroupVersion: "1"}, "cgroup_v1"},
		{"too-small", system.Info{NCPU: 8, MemTotal: 1 << 30, CgroupDriver: "cgroupfs", CgroupVersion: "2"}, "capacity_insufficient"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, engine, repository := newPoolTestRuntime()
			engine.info = test.info
			status := runtime.PrepareResourcePool(t.Context())
			if status.State != appRuntime.ResourcePoolUnavailable || status.Reason != test.reason || engine.creates != 0 || repository.saves != 0 {
				t.Fatalf("status = %+v", status)
			}
			if admission, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err != nil || admission.parent != "" {
				t.Fatalf("admit = %+v, %v", admission, err)
			}
			// A parent the Engine or CI gives the sandbox stays allowed.
			room := engine.add("room", workspaceLabels("room"), "ciad-job.slice", false)
			if err := runtime.admitPoolStart(t.Context(), room.id); err != nil {
				t.Fatalf("start with an infrastructure parent: %v", err)
			}
		})
	}
	// Under a pool, any other parent stays refused.
	runtime, engine, _ := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	room := engine.add("room", workspaceLabels("room"), "ciad-job.slice", false)
	if err := runtime.admitPoolStart(t.Context(), room.id); !errors.Is(err, appRuntime.ErrSandboxOutsidePool) {
		t.Fatalf("start outside the pool: %v", err)
	}
}

func TestResourcePoolParticipantsAndExceptions(t *testing.T) {
	runtime, _, _ := newPoolTestRuntime()
	base := func(role string) map[string]string {
		return map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, roleLabel: role, sessionLabel: "room"}
	}
	for role, want := range map[string]bool{workspaceRole: true, serviceRole: true, toolInstallerRole: true, loginRole: false, capabilityRole: false, appRuntime.ResourcePoolParentRole: false, "": false} {
		if got := runtime.poolParticipant(base(role)); got != want {
			t.Fatalf("%q participant = %v", role, got)
		}
	}
	confirmation := base(workspaceRole)
	confirmation[environmentConfirmationLabel] = "true"
	cleaner := base(toolInstallerRole)
	cleaner[sessionLabel] = "auth-cleanup-abc"
	other := base(workspaceRole)
	other[installationLabel] = "another"
	for _, labels := range []map[string]string{confirmation, cleaner, other} {
		if runtime.poolParticipant(labels) {
			t.Fatalf("participant: %v", labels)
		}
	}
}

func TestResourcePoolStoppedParentWithLiveRoomsBlocksWithoutStart(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	parent := engine.find(repository.record.ContainerID)
	room := engine.add("pandbox-room-a", workspaceLabels("room-a"), "/docker/"+parent.id, true)
	engine.add("pandbox-room-b", workspaceLabels("room-b"), "/docker/"+parent.id, false)
	parent.running = false
	starts := len(engine.starts)
	_, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room-c"))
	var fault *appRuntime.ProvisioningFault
	if !errors.Is(err, appRuntime.ErrResourcePoolBlocked) || !errors.As(err, &fault) || fault.Reason != "resource_pool_parent_stopped" || fault.Outcome != appRuntime.OutcomeNotDispatched {
		t.Fatalf("admit err = %v", err)
	}
	// The lost pool no longer reports the limits of its last confirmed run.
	status := runtime.ResourcePoolStatus()
	if status.State != appRuntime.ResourcePoolBlocked || len(status.Affected) != 1 || status.Affected[0] != "room-a" || len(engine.starts) != starts || status.Applied != nil {
		t.Fatalf("status = %+v, starts = %v", status, engine.starts[starts:])
	}
	if err := runtime.admitPoolStart(t.Context(), room.id); !errors.Is(err, appRuntime.ErrResourcePoolBlocked) {
		t.Fatalf("start admitted: %v", err)
	}
	// After the owner closes the last running sandbox, the same parent
	// returns once, with its limits read back before any admission.
	room.running = false
	admission, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room-c"))
	if err != nil || admission.parent != "/docker/"+parent.id || !parent.running || engine.startsOf(parent.id, starts) != 1 || repository.saves != 1 {
		t.Fatalf("return = %+v, %v, starts = %v", admission, err, engine.starts[starts:])
	}
	if err := runtime.admitPoolStart(t.Context(), room.id); err != nil {
		t.Fatalf("room under the returned parent: %v", err)
	}
	if status := runtime.ResourcePoolStatus(); status.Applied == nil || *status.Applied != status.Budget.Budget {
		t.Fatalf("returned pool = %+v", status)
	}
}

func TestResourcePoolRemovedParentWithReferencesBlocksWithoutBypass(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	old := repository.record
	engine.add("pandbox-room-a", workspaceLabels("room-a"), "/docker/"+old.ContainerID, false)
	delete(engine.containers, old.ContainerID)
	creates := engine.creates
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room-b")); !errors.Is(err, appRuntime.ErrResourcePoolBlocked) {
		t.Fatalf("admitted: %v", err)
	}
	if status := runtime.ResourcePoolStatus(); status.Reason != "parent_removed" || status.Affected[0] != "room-a" || engine.creates != creates || repository.record != old {
		t.Fatalf("status = %+v, creates = %d, record = %+v", status, engine.creates-creates, repository.record)
	}
}

func TestResourcePoolRemovedParentWithoutReferencesIsReplaced(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	old := repository.record
	delete(engine.containers, old.ContainerID)
	admission, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room"))
	if err != nil || repository.record.Revision != old.Revision+1 || repository.record.ContainerID == old.ContainerID || admission.parent != "/docker/"+repository.record.ContainerID {
		t.Fatalf("admission = %+v, err = %v, record = %+v", admission, err, repository.record)
	}
}

func TestResourcePoolAdoptsOwnParentAfterLostRecordAndRefusesForeign(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	parent := repository.record.ContainerID
	// A database restored without the record: the existing parent is
	// adopted after the ownership and parameter check, never duplicated.
	repository.record = appRuntime.ResourcePoolRecord{}
	runtime.resourcePool.legacy = false
	creates := engine.creates
	if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolActive || repository.record.ContainerID != parent || engine.creates != creates {
		t.Fatalf("status = %+v, record = %+v, creates = %d", status, repository.record, engine.creates-creates)
	}
	// Found only by name, anything but the exact command, image and
	// isolation is refused and never started.
	for name, change := range map[string]func(*poolContainer){
		"command":    func(c *poolContainer) { c.config.Cmd = []string{"-ec", "sleep infinity"} },
		"entrypoint": func(c *poolContainer) { c.config.Entrypoint = []string{"/bin/bash"} },
		"image":      func(c *poolContainer) { c.config.Image = "sha256:other" },
		"mounts":     func(c *poolContainer) { c.host.Binds = []string{"/:/host"} },
		"cgroups":    func(c *poolContainer) { c.host.SecurityOpt = []string{"no-new-privileges:true"} },
	} {
		original := *engine.find(parent)
		change(engine.find(parent))
		repository.record = appRuntime.ResourcePoolRecord{}
		starts := len(engine.starts)
		if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolBlocked || status.Reason != "parent_name_conflict" || repository.record.Revision != 0 || len(engine.starts) != starts {
			t.Fatalf("%s: status = %+v, record = %+v", name, status, repository.record)
		}
		*engine.find(parent) = original
	}
}

// A confirmation workspace labelled by a release of 26 November to
// 5 December 2026 is a leftover outside the pool, not a room to close.
func TestResourcePoolIgnoresLeftoverLabelledConfirmationWorkspaces(t *testing.T) {
	runtime, engine, _ := newPoolTestRuntime()
	leftover := workspaceLabels("confirmation")
	leftover[environmentConfirmationLabel] = "true"
	engine.add("pandbox-confirmation", leftover, "", false)
	if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolActive {
		t.Fatalf("status = %+v", status)
	}
}

func TestResourcePoolBlocksUntilRoomsOutsideThePoolAreClosed(t *testing.T) {
	runtime, engine, _ := newPoolTestRuntime()
	old := engine.add("pandbox-old", workspaceLabels("old-room"), "", false)
	if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolBlocked || status.Reason != "sandboxes_outside_pool" || status.Affected[0] != "old-room" {
		t.Fatalf("status = %+v", status)
	}
	creates, execs := engine.creates, len(engine.execs)
	if err := runtime.admitPoolStart(t.Context(), old.id); !errors.Is(err, appRuntime.ErrResourcePoolBlocked) {
		t.Fatalf("old sandbox start admitted: %v", err)
	}
	// Waiting for the owner neither reads the parent back nor probes again.
	if engine.creates != creates || len(engine.execs) != execs {
		t.Fatalf("while waiting: creates %d -> %d, execs %d -> %d", creates, engine.creates, execs, len(engine.execs))
	}
	delete(engine.containers, old.id)
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("new-room")); err != nil {
		t.Fatalf("after close: %v", err)
	}
	// A stopped preparation unit from before the pool does not hold it.
	engine.add("pandbox-unit", map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, "io.pandbox.tool-unit-attempt": "old"}, "", false)
	runtime.resourcePool.legacy = true
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("new-room")); err != nil {
		t.Fatalf("stopped old unit blocks: %v", err)
	}
	// A sandbox outside the pool is refused for good, not as a blocked pool.
	stray := engine.add("pandbox-stray", workspaceLabels("stray"), "", false)
	var fault *appRuntime.ProvisioningFault
	if err := runtime.admitPoolStart(t.Context(), stray.id); !errors.Is(err, appRuntime.ErrSandboxOutsidePool) || errors.Is(err, appRuntime.ErrResourcePoolBlocked) || !errors.As(err, &fault) || fault.Outcome != appRuntime.OutcomeRejected {
		t.Fatalf("sandbox outside the pool: %v", err)
	}
}

func TestResourcePoolDesktopUpdatesLiveParentWithoutRestartingRooms(t *testing.T) {
	r, engine, repo := newPoolTestRuntime()
	r.PrepareResourcePool(t.Context())
	parent := engine.find(repo.record.ContainerID)
	room := engine.add("live", workspaceLabels("live"), "/docker/"+parent.id, true)
	room.host.NanoCPUs = 1_000_000_000
	// Same installation upgrading from the quota-only release.
	r.resourcePool.macPhysicalCPUs = "8"
	engine.info.OperatingSystem = "Docker Desktop"
	status := r.PrepareResourcePool(t.Context())
	if status.State != appRuntime.ResourcePoolActive || status.Applied == nil || status.Applied.NanoCPUs != 6_000_000_000 ||
		parent.host.CpusetCpus != "0-5" || parent.started != 1 || engine.updates != 1 || repo.saves != 1 ||
		!room.running || room.started != 0 || room.host.NanoCPUs != 1_000_000_000 || room.host.CgroupParent != "/docker/"+parent.id {
		t.Fatalf("status %+v, parent %+v, room %+v", status, parent.host.Resources, room.host.Resources)
	}
	// A change to placement alone also invalidates the previous proof.
	parent.host.CpusetCpus = "0-9"
	snapshot, confirmed := r.resourcePool.snapshot()
	if got := r.confirmPoolView(t.Context(), snapshot, confirmed); got.State == appRuntime.ResourcePoolActive || got.Applied != nil {
		t.Fatal("still reporting a protected pool after mask drift")
	}
	if err := r.admitPoolStart(t.Context(), room.id); err != nil || engine.updates != 2 || parent.host.CpusetCpus != "0-5" {
		t.Fatalf("mask drift not repaired: %v, %+v", err, parent.host.Resources)
	}
}

func TestResourcePoolDesktopRejectsIgnoredCPUSet(t *testing.T) {
	// The verification reads the limits ten times, 300 ms apart.
	synctest.Test(t, func(t *testing.T) {
		r, engine, _ := newPoolTestRuntime()
		r.resourcePool.macPhysicalCPUs = "8"
		engine.info.OperatingSystem = "Docker Desktop"
		engine.effectiveCPUs = "0-9"
		status := r.PrepareResourcePool(t.Context())
		if status.State != appRuntime.ResourcePoolBlocked || status.Reason != "parent_unverified" || status.Applied != nil || engine.creates != 1 {
			t.Fatalf("accepted quota without placement: %+v", status)
		}
	})
}

func TestResourcePoolDesktopChecksPlacementInsideChild(t *testing.T) {
	r, engine, _ := newPoolTestRuntime()
	r.resourcePool.macPhysicalCPUs = "8"
	engine.info.OperatingSystem = "Docker Desktop"
	engine.probeCPUs = "0-9"
	status := r.PrepareResourcePool(t.Context())
	if status.State != appRuntime.ResourcePoolBlocked || status.Reason != "participant_path_unconfirmed" ||
		status.Applied != nil || len(engine.containers) != 1 {
		t.Fatalf("accepted a child running outside the mask: %+v", status)
	}
}

func TestResourcePoolDesktopResizesStoppedParentBeforeStart(t *testing.T) {
	r, engine, repo := newPoolTestRuntime()
	r.resourcePool.macPhysicalCPUs = "8"
	engine.info.OperatingSystem = "Docker Desktop"
	r.PrepareResourcePool(t.Context())
	parent := engine.find(repo.record.ContainerID)
	parent.running = false
	engine.info.NCPU = 4
	status := r.PrepareResourcePool(t.Context())
	if status.State != appRuntime.ResourcePoolActive || status.Applied == nil || status.Applied.NanoCPUs != 3_000_000_000 ||
		parent.startMask != "0-2" || parent.started != 2 || engine.updates != 1 || repo.saves != 1 {
		t.Fatalf("resize: status %+v, parent %+v", status, parent.host.Resources)
	}
}

func TestResourcePoolCapacityChangeUpdatesOnlyTheParent(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	parent := engine.find(repository.record.ContainerID)
	room := engine.add("pandbox-room", workspaceLabels("room"), "/docker/"+parent.id, true)
	room.host.Memory = 4 << 30
	engine.info.NCPU, engine.info.MemTotal = 12, 24<<30
	status := runtime.PrepareResourcePool(t.Context())
	if status.State != appRuntime.ResourcePoolActive || parent.host.NanoCPUs != 9_000_000_000 || parent.host.Memory != 19660<<20 || room.host.Memory != 4<<30 || engine.updates != 1 {
		t.Fatalf("status = %+v, parent = %+v, updates = %d", status, parent.host.Resources, engine.updates)
	}
	if *status.Applied != status.Budget.Budget {
		t.Fatalf("applied = %+v", status.Applied)
	}
}

func TestResourcePoolToolUnitKeepsStoppedParentClosed(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	parent := engine.find(repository.record.ContainerID)
	unit := engine.add("pandbox-unit", map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, "io.pandbox.tool-unit-attempt": "attempt"}, "/docker/"+parent.id, true)
	parent.running = false
	starts := len(engine.starts)
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); !errors.Is(err, appRuntime.ErrResourcePoolBlocked) || len(engine.starts) != starts {
		t.Fatalf("admitted with a live tool unit: %v", err)
	}
	if status := runtime.ResourcePoolStatus(); status.Reason != "parent_stopped" || status.Affected[0] != toolPreparation {
		t.Fatalf("status = %+v", status)
	}
	unit.running = false
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err != nil || !parent.running {
		t.Fatalf("after the unit stopped: %v", err)
	}
}

func TestResourcePoolUnverifiedControllersBlock(t *testing.T) {
	// The verification reads the limits ten times, 300 ms apart.
	synctest.Test(t, func(t *testing.T) {
		runtime, engine, _ := newPoolTestRuntime()
		engine.subtree = "cpu pids"
		if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolBlocked || status.Reason != "parent_unverified" {
			t.Fatalf("status = %+v", status)
		}
	})
}

func TestResourcePoolMemberConfirmationReadsTheParent(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	inside := engine.add("in", workspaceLabels("in"), "/docker/"+repository.record.ContainerID, true)
	outside := engine.add("out", workspaceLabels("out"), "", true)
	if err := runtime.confirmPoolMember(t.Context(), inside.id); err != nil {
		t.Fatal(err)
	}
	if err := runtime.confirmPoolMember(t.Context(), outside.id); err == nil {
		t.Fatal("container outside the pool confirmed")
	}
	if err := runtime.confirmPoolMember(t.Context(), "../x"); err == nil {
		t.Fatal("invalid ID accepted")
	}
}

func TestResourcePoolReturnIsTriedOncePerPause(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	parent := engine.find(repository.record.ContainerID)
	parent.running = false
	engine.startErr[parent.id] = errors.New("start refused")
	before := len(engine.starts)
	for range 3 {
		// Temporary: recovery retries it as usual.
		if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err == nil || errors.Is(err, appRuntime.ErrResourcePoolBlocked) {
			t.Fatalf("admitted: %v", err)
		}
	}
	if tried := engine.startsOf(parent.id, before); tried != 1 || runtime.ResourcePoolStatus().Reason != "parent_return_failed" {
		t.Fatalf("parent starts = %d, status = %+v", tried, runtime.ResourcePoolStatus())
	}
	// The next request after the pause tries once more; no loop retries.
	delete(engine.startErr, parent.id)
	runtime.resourcePool.returnedAt = time.Now().Add(-poolRetryAfter)
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err != nil || engine.startsOf(parent.id, before) != 2 {
		t.Fatalf("after the pause: %v, starts = %d", err, engine.startsOf(parent.id, before))
	}
}

func TestResourcePoolLowersMemoryOnlyInAnEmptyPool(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	parent := engine.find(repository.record.ContainerID)
	room := engine.add("room", workspaceLabels("room"), "/docker/"+parent.id, true)
	engine.info.MemTotal = 16 << 30
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("next")); !errors.Is(err, appRuntime.ErrResourcePoolBlocked) {
		t.Fatalf("admitted: %v", err)
	}
	if status := runtime.ResourcePoolStatus(); status.Reason != "budget_waits_for_empty_pool" || status.Affected[0] != "room" || engine.updates != 0 || parent.host.Memory != 16<<30 {
		t.Fatalf("status = %+v, updates = %d", status, engine.updates)
	}
	room.running = false
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("next")); err != nil || parent.host.Memory != 13107<<20 {
		t.Fatalf("in the empty pool: %v, memory = %d", err, parent.host.Memory)
	}
	// Raising the budget applies to the live pool at once.
	room.running = true
	engine.info.MemTotal = 20 << 30
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("next")); err != nil || parent.host.Memory != 16<<30 {
		t.Fatalf("raise: %v, memory = %d", err, parent.host.Memory)
	}
}

func TestResourcePoolEmptyStartTimeIsNotProof(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	execs := len(engine.execs)
	runtime.resourcePool.verified = ""
	engine.find(repository.record.ContainerID).started = 0
	runtime.PrepareResourcePool(t.Context())
	if len(engine.execs) == execs {
		t.Fatal("a parent without a start time was not read back")
	}
}

func TestResourcePoolPathIsProvedByAProbeBelowTheParent(t *testing.T) {
	runtime, engine, repository := newPoolTestRuntime()
	engine.probeCode = 1
	// A failed probe blocks the pool, temporarily: it is not a reason to
	// run sandboxes without it, and it is repeated after a pause.
	// Limits read back before the probe are not shown while it fails.
	if status := runtime.PrepareResourcePool(t.Context()); status.State != appRuntime.ResourcePoolBlocked || status.Reason != "participant_path_unconfirmed" || status.Applied != nil {
		t.Fatalf("status = %+v", status)
	}
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err == nil || errors.Is(err, appRuntime.ErrResourcePoolBlocked) {
		t.Fatalf("admission without a proven path: %v", err)
	}
	creates := engine.creates
	engine.probeCode = 0
	if _, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err == nil || engine.creates != creates {
		t.Fatalf("probe repeated within the pause: %v, creates %d -> %d", err, creates, engine.creates)
	}
	runtime.resourcePool.probedAt = time.Now().Add(-poolRetryAfter)
	if admission, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room")); err != nil || admission.parent != "/docker/"+repository.record.ContainerID {
		t.Fatalf("admission = %+v, err = %v", admission, err)
	}
	probe := engine.find(runtime.poolParentName() + "-probe")
	if probe != nil || engine.creates != creates+1 {
		t.Fatalf("probe left behind: %+v, creates %d", probe, engine.creates)
	}
	// A name taken by another container is never removed for the probe.
	runtime, engine, _ = newPoolTestRuntime()
	engine.add(runtime.poolParentName()+"-probe", map[string]string{managedLabel: "true", installationLabel: poolTestInstallation, roleLabel: loginRole}, "", false)
	if status := runtime.PrepareResourcePool(t.Context()); status.Reason != "participant_path_unconfirmed" || engine.find(runtime.poolParentName()+"-probe") == nil {
		t.Fatalf("status = %+v", status)
	}
}

func TestResourcePoolOnlyOwnerActionIsFinalForRecovery(t *testing.T) {
	temporary := poolFault(appRuntime.ResourcePoolStatus{Reason: "store_unavailable"})
	final := poolFault(appRuntime.ResourcePoolStatus{Reason: "parent_stopped", Affected: []string{"room"}})
	var fault *appRuntime.ProvisioningFault
	if errors.Is(temporary, appRuntime.ErrResourcePoolBlocked) || !errors.As(temporary, &fault) || fault.Reason != "resource_pool_store_unavailable" || fault.RetryAfter == 0 {
		t.Fatalf("temporary = %v", temporary)
	}
	if !errors.Is(final, appRuntime.ErrResourcePoolBlocked) {
		t.Fatalf("final = %v", final)
	}
}

// Under the pool every new workspace gets the pool CPU and half its memory,
// whatever was saved before the pool: nothing, less than half, more than
// half or more than the whole pool. The saved record stays as it was.
func TestResourcePoolSetsTheLimitsOfEveryNewWorkspace(t *testing.T) {
	runtime, _, _ := newPoolTestRuntime()
	admission, err := runtime.admitPoolCreate(t.Context(), workspaceLabels("room"))
	if err != nil || admission.budget == nil {
		t.Fatalf("admission = %+v, err = %v", admission, err)
	}
	// 10 vCPU and 20 GiB in Docker: a 7.5 vCPU and 16 GiB pool.
	budget := admission.budget.Budget
	half := appRuntime.ResourceAmount{NanoCPUs: budget.NanoCPUs, MemoryBytes: 8 << 30}
	if budget.MemoryBytes != 16<<30 || appRuntime.DefaultWorkspaceResources(*admission.budget) != half {
		t.Fatalf("budget = %+v", budget)
	}
	for _, saved := range []appRuntime.WorkspaceLimitSettings{
		{},
		{Revision: 3, CPUPercent: 10, MemoryGB: 2},
		{Revision: 3, CPUPercent: 50, MemoryGB: 12},
		{Revision: 3, CPUPercent: 100, MemoryGB: 18},
	} {
		store := &memoryWorkspaceLimits{settings: saved}
		runtime.ConfigureWorkspaceLimits(store, func() *appRuntime.EngineCapacity { return &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30} })
		var created containertypes.Resources
		if err := runtime.newWorkspaceResources(t.Context(), &created, admission.budget); err != nil ||
			created.NanoCPUs != half.NanoCPUs || created.Memory != half.MemoryBytes || created.MemorySwap != created.Memory {
			t.Fatalf("saved %+v: created = %+v, err = %v", saved, created, err)
		}
		if view := runtime.resourcePoolView(t.Context()); view == nil || view.Sandbox == nil || *view.Sandbox != half {
			t.Fatalf("saved %+v: view = %+v", saved, view)
		}
		if store.settings != saved {
			t.Fatalf("saved limits changed: %+v", store.settings)
		}
	}
	// While blocked, the last budget still names what a new sandbox gets.
	runtime.resourcePool.set(appRuntime.ResourcePoolBlocked, "parent_stopped", nil)
	if sandbox := poolViewSandbox(runtime.ResourcePoolStatus().Budget); sandbox == nil || *sandbox != half {
		t.Fatalf("blocked pool lost the new sandbox limits: %+v", sandbox)
	}
}

// An open tab can still save or reapply limits from before the pool. While
// the installation has a pool, active or blocked, also before its first
// check or with an unreadable store, both are refused: the record, the
// containers and their memory stay as they are.
func TestResourcePoolRefusesOlderLimitOperations(t *testing.T) {
	saved := appRuntime.WorkspaceLimitSettings{Revision: 4, CPUPercent: 10, MemoryGB: 2}
	for _, test := range []struct {
		name    string
		prepare func(*Runtime)
	}{
		{"before the first check", func(*Runtime) {}},
		{"store unavailable", func(r *Runtime) { r.resourcePool.set(appRuntime.ResourcePoolBlocked, "store_unavailable", nil) }},
		{"active", func(r *Runtime) { r.PrepareResourcePool(t.Context()) }},
		{"blocked with a budget", func(r *Runtime) {
			r.PrepareResourcePool(t.Context())
			r.resourcePool.set(appRuntime.ResourcePoolBlocked, "parent_stopped", nil)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, engine, _ := newPoolTestRuntime()
			store := &memoryWorkspaceLimits{settings: saved}
			runtime.ConfigureWorkspaceLimits(store, func() *appRuntime.EngineCapacity { return &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30} })
			test.prepare(runtime)
			room := engine.add("room", workspaceLabels("room"), "", true)
			room.host.NanoCPUs, room.host.Memory, room.host.MemorySwap = 1e9, 3<<30, 3<<30
			updates := engine.updates
			for _, operation := range []func() error{
				func() error { _, err := runtime.SaveWorkspaceLimits(t.Context(), 4, 50, 1); return err },
				func() error { _, err := runtime.SaveWorkspaceLimits(t.Context(), 0, 50, 1); return err },
				func() error { _, err := runtime.ReapplyWorkspaceLimits(t.Context(), 4); return err },
			} {
				if err := operation(); !errors.Is(err, appRuntime.ErrWorkspaceLimitsAutomatic) {
					t.Fatalf("old operation = %v", err)
				}
			}
			if store.settings != saved || engine.updates != updates ||
				room.host.NanoCPUs != 1e9 || room.host.Memory != 3<<30 || room.host.MemorySwap != 3<<30 {
				t.Fatalf("changed: settings %+v, updates %d, room %+v", store.settings, engine.updates-updates, room.host.Resources)
			}
		})
	}
}

// Without a pool the saved limits still apply to new and existing workspaces.
func TestWorkspaceLimitsStillApplyOnAnEngineWithoutAPool(t *testing.T) {
	runtime, engine, _ := newPoolTestRuntime()
	store := &memoryWorkspaceLimits{settings: appRuntime.WorkspaceLimitSettings{Revision: 4, CPUPercent: 10, MemoryGB: 2}}
	runtime.ConfigureWorkspaceLimits(store, func() *appRuntime.EngineCapacity { return &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30} })
	runtime.resourcePool.set(appRuntime.ResourcePoolUnavailable, "cgroup_v1", nil)
	room := engine.add("room", workspaceLabels("room"), "", true)
	room.host.NanoCPUs, room.host.Memory, room.host.MemorySwap = 1e9, 3<<30, 3<<30
	var created containertypes.Resources
	if err := runtime.newWorkspaceResources(t.Context(), &created, nil); err != nil || created.NanoCPUs != 1e9 || created.Memory != 2<<30 {
		t.Fatalf("created = %+v, err = %v", created, err)
	}
	state, err := runtime.SaveWorkspaceLimits(t.Context(), 4, 50, 1)
	if err != nil || state.Settings.Revision != 5 || room.host.NanoCPUs != 5e9 || room.host.Memory != 1<<30 || room.host.MemorySwap != 1<<30 {
		t.Fatalf("save = %+v, err = %v, room = %+v", state.Settings, err, room.host.Resources)
	}
	if _, err := runtime.ReapplyWorkspaceLimits(t.Context(), 5); err != nil {
		t.Fatalf("reapply = %v", err)
	}
}

// A workspace that never started keeps the pool's limits before its first
// start, with or without limits saved before the pool.
func TestResourcePoolKeepsNewWorkspaceLimitsBeforeTheFirstStart(t *testing.T) {
	for _, saved := range []appRuntime.WorkspaceLimitSettings{{}, {Revision: 4, CPUPercent: 10, MemoryGB: 2}} {
		runtime, engine, repository := newPoolTestRuntime()
		runtime.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{settings: saved}, func() *appRuntime.EngineCapacity { return &appRuntime.EngineCapacity{CPUs: 10, MemoryBytes: 20 << 30} })
		runtime.PrepareResourcePool(t.Context())
		room := engine.add("room", workspaceLabels("room"), "/docker/"+repository.record.ContainerID, false)
		room.host.NanoCPUs, room.host.Memory, room.host.MemorySwap = 7_500_000_000, 8<<30, 8<<30
		updates := engine.updates
		sandbox := appRuntime.Sandbox{ContainerID: room.id, SessionID: "room", Role: appRuntime.RoleWorkspace}
		if err := runtime.reconcileNewWorkspaceLimits(t.Context(), sandbox); err != nil || engine.updates != updates ||
			room.host.Memory != 8<<30 || room.host.MemorySwap != 8<<30 || room.host.NanoCPUs != 7_500_000_000 {
			t.Fatalf("saved %+v: err = %v, room = %+v", saved, err, room.host.Resources)
		}
	}
}

func TestResourcePoolBusyCheckIsTemporary(t *testing.T) {
	runtime, _, _ := newPoolTestRuntime()
	runtime.PrepareResourcePool(t.Context())
	runtime.resourcePool.gate <- struct{}{}
	defer func() { <-runtime.resourcePool.gate }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err := runtime.admitPoolCreate(ctx, workspaceLabels("room"))
	var fault *appRuntime.ProvisioningFault
	if !errors.As(err, &fault) || fault.Reason != "resource_pool_check_busy" || errors.Is(err, appRuntime.ErrResourcePoolBlocked) || fault.RetryAfter == 0 {
		t.Fatalf("busy check: %v", err)
	}
}

// observedSlice reports each file read from the mounted slice.
type observedSlice struct {
	fstest.MapFS
	read func(name string)
}

func (s observedSlice) ReadFile(name string) ([]byte, error) {
	s.read(name)
	return s.MapFS.ReadFile(name)
}

// A slice check that blocks the first time still shows the planned budget.
// Applied limits appear only once the slice and its scope are confirmed.
func TestBlockedSystemdSliceShowsThePlannedBudget(t *testing.T) {
	r, engine, _ := newPoolTestRuntime()
	r.installationID = strings.Repeat("f", 32)
	engine.info.CgroupDriver = appRuntime.CgroupDriverSystemd
	slice := fstest.MapFS{
		"cgroup.controllers": {Data: []byte("cpu memory pids\n")},
		"cpu.max":            {Data: []byte("750000 100000\n")},
		"memory.max":         {Data: []byte("17179869184\n")},
		"memory.swap.max":    {Data: []byte("max\n")},
	}
	r.resourcePool.slice = slice
	planned, unsupported, err := appRuntime.PlanResourcePool(
		appRuntime.ResourcePoolEngine{CgroupDriver: appRuntime.CgroupDriverSystemd, CgroupVersion: "2", SliceMounted: true},
		&appRuntime.EngineCapacity{CPUs: engine.info.NCPU, MemoryBytes: engine.info.MemTotal})
	if unsupported != "" || err != nil {
		t.Fatalf("plan: %q %v", unsupported, err)
	}
	for _, step := range []struct {
		reason string
		change func()
	}{
		{appRuntime.CgroupKillMissing, func() {}},
		{"slice_unverified", func() { slice["cgroup.kill"] = &fstest.MapFile{Mode: 0200} }},
		{"participant_path_unconfirmed", func() { slice["memory.swap.max"] = &fstest.MapFile{Data: []byte("0\n")} }},
	} {
		step.change()
		status := r.PrepareResourcePool(t.Context())
		if status.State != appRuntime.ResourcePoolBlocked || status.Reason != step.reason || status.Applied != nil ||
			status.Budget == nil || *status.Budget != planned {
			t.Fatalf("%s: status %+v, budget %+v, planned %+v", step.reason, status, status.Budget, planned)
		}
	}
}

func TestResourcePoolVerifiesSystemdSliceBeforeAdmission(t *testing.T) {
	r, engine, repository := newPoolTestRuntime()
	r.installationID = strings.Repeat("f", 32)
	engine.info.CgroupDriver = "systemd"
	slice := fstest.MapFS{
		"cgroup.controllers": {Data: []byte("cpu memory pids\n")},
		"cpu.max":            {Data: []byte("750000 100000\n")},
		"memory.max":         {Data: []byte("17179869184\n")},
		"memory.swap.max":    {Data: []byte("0\n")},
		"cpu.stat":           {Data: []byte("usage_usec 375000\n")},
		"memory.current":     {Data: []byte("12345\n")},
	}
	r.resourcePool.slice = slice
	ctx := t.Context()
	if status := r.PrepareResourcePool(ctx); status.State != appRuntime.ResourcePoolBlocked ||
		status.Reason != "cgroup_kill_missing" || repository.saves != 0 || len(engine.starts) != 0 {
		t.Fatalf("missing kernel feature must block before the delegation probe: %+v", status)
	}
	slice["cgroup.kill"] = &fstest.MapFile{Mode: 0200}
	// A matching configuration alone cannot establish that Docker
	// actually runs its containers beneath this installation's slice.
	if status := r.PrepareResourcePool(ctx); status.Reason != "participant_path_unconfirmed" || repository.saves != 0 {
		t.Fatalf("unproven hierarchy: %+v", status)
	}
	addProbe := func() {
		slice[fmt.Sprintf("docker-%064x.scope/cgroup.events", engine.next+1)] = &fstest.MapFile{Data: []byte("populated 1\nfrozen 0\n")}
		r.resourcePool.probedAt = time.Time{}
	}
	addProbe()
	name := "pandbox" + r.installationID + ".slice"
	status := r.PrepareResourcePool(ctx)
	if status.Outcome() != appRuntime.ResourcePoolProtected || status.ContainerID != "" ||
		repository.record.SystemdSlice != name || repository.saves != 1 || len(engine.containers) != 0 ||
		engine.createdHost[r.poolParentName()+"-probe"].CgroupParent != name {
		t.Fatalf("slice activation: %+v, record %+v", status, repository.record)
	}
	view := r.resourcePoolView(ctx)
	if view.Usage == nil || view.Usage.MemoryBytes != 12345 || view.Sandbox.MemoryBytes != 8<<30 {
		t.Fatalf("slice view: %+v", view)
	}
	labels := workspaceLabels("room")
	labels[installationLabel] = r.installationID
	admission, err := r.admitPoolCreate(ctx, labels)
	if err != nil || admission.parent != name || admission.budget.Budget != *status.Applied {
		t.Fatalf("admission = %+v, err = %v", admission, err)
	}
	room := engine.add("room", labels, name, true)
	room.host.NanoCPUs, room.host.Memory, room.host.MemorySwap = 1e9, 2<<30, 2<<30
	r.ConfigureWorkspaceLimits(&memoryWorkspaceLimits{}, func() *appRuntime.EngineCapacity { return nil })
	r.reconcilePoolCPU(ctx, 0)
	if !r.ResourcePoolStatus().CPUUpdatePending || room.host.NanoCPUs != 1e9 {
		t.Fatal("raised a live workspace quota without a populated scope")
	}
	slice["docker-"+room.id+".scope/cgroup.events"] = &fstest.MapFile{Data: []byte("populated 1\n")}
	r.reconcilePoolCPU(ctx, 0)
	if r.ResourcePoolStatus().CPUUpdatePending || room.host.NanoCPUs != status.Applied.NanoCPUs || room.host.Memory != 2<<30 {
		t.Fatal("did not recover a live workspace in the verified slice")
	}
	delete(slice, "cgroup.kill")
	if v := r.resourcePoolView(ctx); v.Applied != nil || v.Reason != "cgroup_kill_missing" {
		t.Fatalf("missing kernel feature in live view: %+v", v)
	}
	slice["cgroup.kill"] = &fstest.MapFile{Mode: 0200}
	slice["memory.swap.max"].Data = []byte("max")
	if v := r.resourcePoolView(ctx); v.Applied != nil || v.Outcome != appRuntime.ResourcePoolNotConfirmed {
		t.Fatalf("unverified limits reported: %+v", v)
	}
	if err := r.admitPoolStart(ctx, room.id); err == nil {
		t.Fatal("start admitted after slice lost a limit")
	}
	slice["memory.swap.max"].Data = []byte("0")
	addProbe()
	if err := r.admitPoolStart(ctx, room.id); err != nil || repository.saves != 1 {
		t.Fatalf("failed recovery: %v", err)
	}
	engine.info.NCPU, engine.info.MemTotal = 12, 24<<30
	// What a concurrent reader sees while this check reads the slice: the
	// confirmed slice limits, never the larger plan of the larger Engine.
	var during *appRuntime.ResourcePoolStatus
	r.resourcePool.slice = observedSlice{MapFS: slice, read: func(name string) {
		if name == "cgroup.controllers" && during == nil {
			current := r.ResourcePoolStatus()
			during = &current
		}
	}}
	expanded, err := r.admitPoolCreate(ctx, labels)
	r.resourcePool.slice = slice
	if during == nil || during.Budget == nil || during.Applied == nil || during.Budget.Budget != *during.Applied ||
		during.Budget.Budget.MemoryBytes != 16<<30 || poolViewSandbox(during.Budget).MemoryBytes != 8<<30 {
		t.Fatalf("a check of the active slice showed its plan: status %+v", during)
	}
	if err != nil || expanded.budget.Budget != *status.Applied || expanded.budget.Reserved.MemoryBytes != 8<<30 {
		t.Fatalf("larger Engine must retain its actual slice: %+v %v", expanded.budget, err)
	}
	// Docker shrinks for a while: the shortage blocks the pool, and its plan
	// does not replace the confirmed slice budget either.
	confirmed := r.ResourcePoolStatus().Budget
	kept := *confirmed
	engine.info.MemTotal = 1 << 30
	if short := r.PrepareResourcePool(ctx); short.State != appRuntime.ResourcePoolBlocked || short.Reason != "capacity_insufficient" ||
		short.Applied != nil || short.Budget == nil || short.Budget.Budget != *status.Applied {
		t.Fatalf("a shortage replaced the slice budget: %+v", short)
	}
	engine.info.MemTotal = 24 << 30
	// A later check reads a lost limit and blocks the pool. The plan of the
	// 24 GiB Engine does not replace the confirmed 16 GiB slice budget.
	slice["memory.swap.max"].Data = []byte("max")
	if blocked := r.PrepareResourcePool(ctx); blocked.State != appRuntime.ResourcePoolBlocked || blocked.Reason != "slice_unverified" ||
		blocked.Applied != nil || blocked.Budget == nil || blocked.Budget.Budget != *status.Applied {
		t.Fatalf("a blocked check replaced the slice budget: %+v", blocked)
	}
	// Limits of 18 GiB saved before the pool do not matter: a new sandbox
	// gets half of the confirmed 16 GiB, and an old tab's reapply is refused
	// with the record and the running room unchanged.
	store := &memoryWorkspaceLimits{settings: appRuntime.WorkspaceLimitSettings{Revision: 1, CPUPercent: 100, MemoryGB: 18}}
	r.ConfigureWorkspaceLimits(store, func() *appRuntime.EngineCapacity { return nil })
	if view := r.resourcePoolView(ctx); view.Sandbox == nil || view.Sandbox.MemoryBytes != 8<<30 || view.Sandbox.NanoCPUs != status.Applied.NanoCPUs {
		t.Fatalf("new sandbox limits under the blocked slice: %+v", view.Sandbox)
	}
	memory, swap := room.host.Memory, room.host.MemorySwap
	if _, err := r.ReapplyWorkspaceLimits(ctx, 1); !errors.Is(err, appRuntime.ErrWorkspaceLimitsAutomatic) ||
		store.settings.MemoryGB != 18 || room.host.Memory != memory || room.host.MemorySwap != swap {
		t.Fatalf("reapply under the pool = %v, settings %+v, room %+v", err, store.settings, room.host.Resources)
	}
	slice["memory.swap.max"].Data = []byte("0")
	addProbe()
	if recovered := r.PrepareResourcePool(ctx); recovered.State != appRuntime.ResourcePoolActive || recovered.Budget == nil ||
		recovered.Budget.Budget != *status.Applied || recovered.Budget == confirmed || *confirmed != kept {
		t.Fatalf("recovery must publish a fresh copy of the slice budget: %+v", recovered)
	}
	engine.info.NCPU = 8
	if _, err := r.admitPoolCreate(ctx, labels); err == nil || !room.running {
		t.Fatal("capacity change must block new admissions and preserve live work")
	}
	r.ConfigureResourcePool(repository, "sha256:runtime", "")
	engine.info.CgroupDriver = "cgroupfs"
	if status := r.PrepareResourcePool(ctx); status.State != appRuntime.ResourcePoolBlocked || repository.saves != 1 {
		t.Fatalf("driver switch lost slice binding: %+v", status)
	}
}
