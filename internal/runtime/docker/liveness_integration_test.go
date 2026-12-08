//go:build dockerintegration

package docker

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

func livenessFile(ctx context.Context, r *Runtime, s appRuntime.Sandbox, path string) (map[string]any, error) {
	data, err := r.engine.CopyFromContainer(ctx, s.ContainerID, client.CopyFromContainerOptions{SourcePath: path})
	if err != nil {
		return nil, err
	}
	defer data.Content.Close()
	reader := tar.NewReader(data.Content)
	if _, err = reader.Next(); err != nil {
		return nil, err
	}
	var value map[string]any
	err = json.NewDecoder(io.LimitReader(reader, 1<<20)).Decode(&value)
	return value, err
}
func awaitLivenessFile(t *testing.T, ctx context.Context, r *Runtime, s appRuntime.Sandbox, path string, match func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last map[string]any
	var lastErr error
	for time.Now().Before(deadline) {
		value, err := livenessFile(ctx, r, s, path)
		last, lastErr = value, err
		if value["phase"] == "error" {
			t.Fatalf("liveness fixture failed: %v", value)
		}
		if err == nil && match(value) {
			return value
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	t.Fatalf("trusted liveness receipt unavailable at finite boundary: path=%s last=%v error=%v logs=%s", path, last, lastErr, integrationContainerLogs(r, s.ContainerID))
	return nil
}

func requireLivenessPeers(t *testing.T, inventory map[string]any) {
	t.Helper()
	executions := map[string]bool{"current-active": true}
	terminals := make(map[string]bool)
	for index := 0; index < 6; index++ {
		executions[fmt.Sprintf("reserve-idle-%d", index)] = true
	}
	for index := 0; index < 8; index++ {
		terminals[fmt.Sprintf("reserve-terminal-%d", index)] = true
	}
	for kind, expected := range map[string]map[string]bool{"executions": executions, "terminals": terminals} {
		owners, ok := inventory[kind].([]any)
		if !ok {
			t.Fatalf("liveness peer inventory unavailable: %v", inventory)
		}
		seen := make(map[string]bool)
		for _, value := range owners {
			owner := value.(map[string]any)
			id, _ := owner["id"].(string)
			if kind == "executions" && id == "pid-pressure" {
				continue
			}
			if !expected[id] || seen[id] || owner["status"] != "running" {
				t.Fatalf("liveness peer changed during pressure cleanup: kind=%s owner=%v inventory=%v", kind, owner, inventory)
			}
			seen[id] = true
		}
		if len(seen) != len(expected) {
			t.Fatalf("liveness peer disappeared during pressure cleanup: kind=%s expected=%v inventory=%v", kind, expected, inventory)
		}
	}
}

func verifyLivenessBoundaries(t *testing.T, ctx context.Context, r *Runtime, s appRuntime.Sandbox, b appRuntime.AgentBridge) {
	t.Helper()
	if b.Identity().CgroupCapability == nil || b.Identity().CgroupCapability.PIDPolicy != "shared" || !b.Identity().SupportsCurrentContract() {
		t.Fatal("new runtime lacks enforced capabilities")
	}
	// Exercise the supported management topology: sixteen resource owners,
	// eight observer workers, eight bridge slots, and four in-flight file helpers.
	for index := 0; index < 8; index++ {
		id := fmt.Sprintf("reserve-terminal-%d", index)
		requestAgent(t, ctx, b, map[string]any{"type": "terminal.open", "request_id": id, "terminal_id": id, "operation_id": id, "spec_fingerprint": strings.Repeat("e", 64), "generation": 1, "launch_kind": "codex", "agent_adapter": "codex-app-server-v1", "metadata_provider": "proxy-v1", "argv": []string{"/bin/sleep", "60"}, "cols": 80, "rows": 24})
	}
	for index := 0; index < 6; index++ {
		id := fmt.Sprintf("reserve-idle-%d", index)
		requestAgent(t, ctx, b, map[string]any{"type": "execution.start", "request_id": id, "execution_id": id, "spec_fingerprint": strings.Repeat("f", 64), "argv": []string{"/bin/sleep", "60"}, "working_dir": "/workspace/repo"})
	}
	var held []appRuntime.AgentBridge
	defer func() {
		for _, bridge := range held {
			_ = bridge.Close()
		}
	}()
	for index := 0; index < 6; index++ {
		bridgeCtx := ctx
		if index == 5 {
			bridgeCtx = appRuntime.ControlContext(ctx)
		}
		extra, err := r.OpenAgent(bridgeCtx, s)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, extra)
		if index < 4 {
			requestAgent(t, ctx, extra, map[string]any{"type": "file.write.begin", "request_id": fmt.Sprintf("reserve-helper-%d", index), "root": "/workspace", "name": fmt.Sprintf("reserve-helper-%d", index), "mode": 0600, "size": 1})
		}
	}
	baseline := requestAgent(t, ctx, b, map[string]any{"type": "runtime.diagnostics", "request_id": "management-topology-before-pressure", "after_sequence": 0})
	t.Logf("PANDBOX_MANAGEMENT_BASELINE metrics=%v", baseline["metrics"])
	baselineMetrics := baseline["metrics"].(map[string]any)
	if baselineMetrics["owned_execution_supervisors"] != float64(7) || baselineMetrics["supervisor_processes"] != float64(15) || baselineMetrics["retained_resource_owners"] != float64(0) {
		t.Fatal("supported management owner topology was not established", baselineMetrics)
	}
	// This finite fan-out crosses both former caps before a test-only local cap
	// is injected into this execution's group. No host/production pressure test.
	inspected, err := r.engine.ContainerInspect(ctx, s.ContainerID, client.ContainerInspectOptions{})
	if err != nil || inspected.Container.HostConfig == nil {
		t.Fatalf("Docker PID policy readback unavailable: %v", err)
	}
	info, err := r.engine.(imagePlatformEngine).Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatal(err)
	}
	host := inspected.Container.HostConfig
	if host.Memory != 0 || host.NanoCPUs != 0 || host.CPUShares != 1024 || (host.PidsLimit != nil && *host.PidsLimit > 0) {
		t.Fatalf("Docker shared resource policy readback: %+v support=%v", host.Resources, info.Info.PidsLimit)
	}
	hostLimit := "null"
	if host.PidsLimit != nil {
		hostLimit = strconv.FormatInt(*host.PidsLimit, 10)
	}
	t.Logf("PANDBOX_DOCKER_PID_READBACK requested=-1 inspected=%s engine_pid_limit_support=%v cgroup_driver=%s", hostLimit, info.Info.PidsLimit, info.Info.CgroupDriver)

	const pressureFanout = 520
	const formerRootPIDCap = 512
	const denialGroupLimit = 64
	const pressureDeadline = 25 * time.Second
	const pressurePoll = 25 * time.Millisecond
	bounds, err := json.Marshal(map[string]int64{"fanout": pressureFanout, "denialLimit": denialGroupLimit, "deadlineMS": pressureDeadline.Milliseconds(), "pollMS": pressurePoll.Milliseconds()})
	if err != nil {
		t.Fatal(err)
	}
	pressure := `
const { spawn } = require('node:child_process');
const fs = require('node:fs');
const bounds = JSON.parse(process.argv[1]);
const children = [];
const deadline = Date.now() + bounds.deadlineMS;
const report = value => fs.writeFileSync('/workspace/repo/.pandbox-pid-denial.json', JSON.stringify(value));
const read = path => fs.readFileSync(path, 'utf8').trim();
function launch() {
  return new Promise(resolve => {
    const child = spawn('/bin/sleep', ['45'], { stdio: 'ignore' });
    child.once('spawn', () => { children.push(child); resolve(null); });
    child.once('error', resolve);
  });
}
async function establishCapacity() {
  for (let count = 0; count < bounds.fanout; count++) {
    if (Date.now() > deadline) throw new Error('bounded fanout deadline');
    const error = await launch();
    if (error) throw error;
  }
  report({ phase: 'capacity', count: children.length,
    control_limit: read('/sys/fs/cgroup/control/pids.max'),
    root_limit: read('/sys/fs/cgroup/pids.max'),
    workload_limit: read('/sys/fs/cgroup/workloads/pids.max') });
}
async function observeInjectedDenial() {
  while (Date.now() < deadline) {
    await new Promise(resolve => setTimeout(resolve, bounds.pollMS));
    const ownGroup = read('/proc/self/cgroup').split('\n').find(line => line.startsWith('0::')).slice(3);
    if (read('/sys/fs/cgroup' + ownGroup + '/pids.max') !== String(bounds.denialLimit)) continue;
    const error = await launch();
    report({ phase: 'denied', code: error?.code, errno: error?.errno, count: children.length,
      workload_tasks: Number(read('/sys/fs/cgroup/workloads/pids.current')),
      control_tasks: Number(read('/sys/fs/cgroup/control/pids.current')) });
    setInterval(() => {}, 1000);
    return;
  }
  throw new Error('test denial injection deadline');
}
establishCapacity().then(observeInjectedDenial).catch(error => {
  report({ phase: 'error', code: error.code, message: error.message });
  process.exitCode = 1;
});`

	started := requestAgent(t, ctx, b, map[string]any{"type": "execution.start", "request_id": "pid-pressure-start", "execution_id": "pid-pressure", "spec_fingerprint": strings.Repeat("c", 64), "argv": []string{"/usr/local/bin/node", "-e", pressure, string(bounds)}, "working_dir": "/workspace/repo"})
	if started["execution"].(map[string]any)["status"] != "running" {
		t.Fatal("pressure fixture did not start")
	}
	defer func() {
		if !t.Failed() {
			return
		}
		diagnosticCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var diagnostic map[string]any
		err := b.Send(diagnosticCtx, map[string]any{"type": "execution.subscribe", "request_id": "pressure-failure-evidence", "runtime_incarnation": s.RuntimeIncarnation, "execution_id": "pid-pressure", "after_cursor": 0})
		for err == nil {
			err = b.Receive(diagnosticCtx, &diagnostic)
			if diagnostic["request_id"] == "pressure-failure-evidence" {
				break
			}
		}
		t.Logf("PID fixture failure evidence over existing bridge: execution=%v output=%v error=%v", diagnostic["execution"], diagnostic["output"], err)
	}()
	capacity := awaitLivenessFile(t, ctx, r, s, "/workspace/repo/.pandbox-pid-denial.json", func(v map[string]any) bool { return v["phase"] == "capacity" })
	if capacity["count"] != float64(pressureFanout) || capacity["workload_limit"] != "max" || capacity["control_limit"] != "max" {
		t.Fatal("hidden PID cap", capacity)
	}
	// Docker normalizes an unlimited create request to null. The OS/runtime
	// can still impose a finite namespace-root limit; it must remain explicit.
	if capacity["root_limit"] != "max" {
		limit, err := strconv.ParseInt(fmt.Sprint(capacity["root_limit"]), 10, 64)
		if err != nil || limit <= formerRootPIDCap {
			t.Fatal("namespace root cannot qualify crossing the former cap", capacity)
		}
	}
	t.Logf("PANDBOX_SHARED_PID_CAPACITY requested=-1 inspected=%s engine_pid_limit_support=%v root=%v control=%v workloads=%v fanout=%v ancestor_visibility=namespace_root_only", hostLimit, info.Info.PidsLimit, capacity["root_limit"], capacity["control_limit"], capacity["workload_limit"], capacity["count"])
	// The trusted test driver alone changes one owned execution cgroup. The
	// production policy and neighboring execution group settings are unchanged.
	inject := exec.CommandContext(ctx, "docker", "exec", "--user", "root", s.ContainerID, "/usr/local/bin/node", "-e", `const fs=require('node:fs');const s=JSON.parse(fs.readFileSync('/var/lib/pandbox-runtime/supervisors/pid-pressure.json'));if(!/^\/workloads\/pandbox-execution-[a-f0-9]+$/.test(s.cgroup))throw Error('unexpected fixture identity');fs.writeFileSync('/sys/fs/cgroup'+s.cgroup+'/pids.max',process.argv[1]);`, strconv.Itoa(denialGroupLimit))
	if output, err := inject.CombinedOutput(); err != nil {
		t.Fatalf("inject isolated test PID denial: %v %s", err, output)
	}
	proof := awaitLivenessFile(t, ctx, r, s, "/workspace/repo/.pandbox-pid-denial.json", func(v map[string]any) bool { return v["code"] == "EAGAIN" })

	var status map[string]any
	if err := appRuntime.CallAgent(ctx, r, s, map[string]any{"type": "runtime.diagnostics", "request_id": "diagnostics-under-pid-pressure", "runtime_incarnation": s.RuntimeIncarnation, "after_sequence": 0}, &status); err != nil {
		t.Fatal(err)
	}
	if status["metrics"] == nil {
		t.Fatal("diagnostics failed at workload PID ceiling")
	}
	// Observe an OS incident while the workload is still at its ceiling. A
	// responsive metrics endpoint alone does not prove snapshot capture works.
	var cursor float64
	captured := false
	untilSnapshot := time.Now().Add(8 * time.Second)
	for {
		audit := status["audit"].(map[string]any)
		for _, value := range audit["events"].([]any) {
			event := value.(map[string]any)
			if event["action"] == "diagnostic_snapshot_part" && event["reason"] == "workload_pid_denial" {
				captured = true
			}
		}
		if captured || time.Now().After(untilSnapshot) {
			break
		}
		cursor, _ = audit["next_sequence"].(float64)
		time.Sleep(25 * time.Millisecond)
		if err := appRuntime.CallAgent(ctx, r, s, map[string]any{"type": "runtime.diagnostics", "request_id": "snapshot-under-pid-pressure", "runtime_incarnation": s.RuntimeIncarnation, "after_sequence": cursor}, &status); err != nil {
			t.Fatal(err)
		}
	}
	if !captured {
		t.Fatal("actual workload denial did not produce an OS incident snapshot while pressure was held")
	}
	metrics := status["metrics"].(map[string]any)

	// The durable ended receipt precedes child close and the agent's serialized
	// owner release. Observe all three cleanup boundaries within the existing
	// 30-second budget before consuming the sixteenth owner slot again.
	cleanupStarted := time.Now()
	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 30*time.Second)
	defer cleanupCancel()
	var afterCleanup, cleanupProjection, cleanupInventory map[string]any
	defer func() {
		if t.Failed() {
			t.Logf("PANDBOX_PRESSURE_CLEANUP_EVIDENCE started_at=%s elapsed=%s metrics=%v pressure=%v peers=%v", cleanupStarted.UTC().Format(time.RFC3339Nano), time.Since(cleanupStarted), afterCleanup, cleanupProjection, cleanupInventory)
		}
	}()
	requestAgent(t, cleanupCtx, b, map[string]any{"type": "execution.cancel", "request_id": "cancel-pid-pressure", "execution_id": "pid-pressure"})
	awaitLivenessFile(t, cleanupCtx, r, s, "/var/lib/pandbox-runtime/supervisors/pid-pressure.json", func(v map[string]any) bool { return v["status"] == "ended" && v["root_exited"] == true })
	for {
		cleanupProjection = requestAgent(t, cleanupCtx, b, map[string]any{"type": "execution.inspect", "request_id": "pressure-cleanup-projection", "execution_id": "pid-pressure"})["execution"].(map[string]any)
		afterCleanup = requestAgent(t, cleanupCtx, b, map[string]any{"type": "runtime.diagnostics", "request_id": "pressure-cleanup", "after_sequence": 0})["metrics"].(map[string]any)
		cleanupInventory = requestAgent(t, cleanupCtx, b, map[string]any{"type": "runtime.inspect", "request_id": "pressure-cleanup-peers"})
		// Exact live peers make the aggregate count identity-specific: another
		// owner's exit cannot hide an unreleased pid-pressure reservation.
		requireLivenessPeers(t, cleanupInventory)
		current, hasCurrent := afterCleanup["workloads_pids_current"].(float64)
		if hasCurrent && current <= proof["workload_tasks"].(float64)-500 &&
			cleanupProjection["status"] == "canceled" && cleanupProjection["resource_state"] == "drained" && cleanupProjection["output_complete"] == true &&
			afterCleanup["owned_execution_supervisors"] == baselineMetrics["owned_execution_supervisors"] && afterCleanup["supervisor_processes"] == baselineMetrics["supervisor_processes"] && afterCleanup["retained_resource_owners"] == float64(0) {
			break
		}
		select {
		case <-cleanupCtx.Done():
			t.Fatal("bounded fanout kernel resources and logical owner were not released", cleanupCtx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	cleanupCancel()
	t.Logf("PANDBOX_PRESSURE_OWNER_RELEASE observed_at=%s elapsed=%s owned_execution_supervisors=%v supervisor_processes=%v retained_resource_owners=%v pressure=%v peers=%v", time.Now().UTC().Format(time.RFC3339Nano), time.Since(cleanupStarted), afterCleanup["owned_execution_supervisors"], afterCleanup["supervisor_processes"], afterCleanup["retained_resource_owners"], cleanupProjection, cleanupInventory)
	t.Logf("PANDBOX_SHARED_PID_CLEANUP workload_before=%v workload_after=%v durable_root=exited resource=ended", proof["workload_tasks"], afterCleanup["workloads_pids_current"])
	neighbor := requestAgent(t, ctx, b, map[string]any{"type": "execution.inspect", "request_id": "neighbor-after-pid-pressure", "execution_id": "current-active"})["execution"].(map[string]any)
	if neighbor["status"] != "running" {
		t.Fatal("scoped PID cleanup killed neighboring execution", neighbor)
	}
	for _, bridge := range held {
		if err := bridge.Close(); err != nil {
			t.Fatal(err)
		}
	}
	held = nil
	t.Logf("PANDBOX_SHARED_PID_RECEIPT workload_tasks=%v control_tasks=%v injected_denial=%v errno=%v status=responsive diagnostics=received cancellation=confirmed neighbor=alive", proof["workload_tasks"], proof["control_tasks"], proof["code"], proof["errno"])
	t.Logf("PANDBOX_MANAGEMENT_MEASUREMENT owners=16 observers=8 bridges=8 helpers=4 control_peak=%v pid_reserve=none os_incident_snapshot=received", metrics["control_pids_peak"])

	accepted := time.Now().UTC().Truncate(time.Millisecond)
	deadline := accepted.Add(1500 * time.Millisecond)
	requestAgent(t, ctx, b, map[string]any{"type": "execution.start", "request_id": "paused-runtime-deadline-start", "execution_id": "paused-runtime-deadline", "spec_fingerprint": strings.Repeat("d", 64), "accepted_at": accepted, "deadline_at": deadline, "argv": []string{"/bin/sh", "-c", "trap '' TERM; sleep 30"}, "working_dir": "/workspace/repo"})
	pid := b.Identity().RuntimePID
	if pid <= 1 {
		t.Fatal("trusted runtime PID unavailable")
	}
	signalRuntime := func(signal string) error {
		command := exec.CommandContext(ctx, "docker", "exec", "--user", "root", s.ContainerID, "/bin/kill", signal, strconv.Itoa(pid))
		return command.Run()
	}
	if err := signalRuntime("-STOP"); err != nil {
		t.Fatal(err)
	}
	// Always release the stopped runtime, including negative controls and cleanup.
	defer signalRuntime("-CONT")
	receipt := awaitLivenessFile(t, ctx, r, s, "/var/lib/pandbox-runtime/supervisors/paused-runtime-deadline.json", func(v map[string]any) bool { return v["status"] == "ended" && v["reason"] == "deadline_exceeded" })
	if receipt["deadline_at"] != deadline.Format(time.RFC3339Nano) || receipt["exit_code"] == float64(0) {
		t.Fatal("runtime stall reset deadline or fabricated success", receipt)
	}
	if err := signalRuntime("-CONT"); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		projection := requestAgent(t, ctx, b, map[string]any{"type": "execution.inspect", "request_id": "deadline-final", "execution_id": "paused-runtime-deadline"})["execution"].(map[string]any)
		if projection["status"] == "failed" && projection["reason"] == "deadline_exceeded" && projection["resource_state"] == "drained" {
			t.Logf("PANDBOX_SUPERVISOR_DEADLINE_RECEIPT execution_id=paused-runtime-deadline deadline_at=%s runtime_event_loop=stopped root=failed drain=confirmed identity=preserved", deadline.Format(time.RFC3339Nano))
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("trusted deadline receipt did not reconcile after runtime resumed")
}
