//go:build e2e

package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

func verifyWorkspaceLimitsEngineContract(t *testing.T, parent context.Context, engine *client.Client, info system.Info, infoErr error) {
	t.Helper()
	if infoErr != nil || info.NCPU < 1 || info.MemTotal < 1 || info.CgroupVersion != "2" {
		t.Fatalf("Engine capacity/cgroup unavailable: CPU=%d memory=%d cgroup=%s error=%v", info.NCPU, info.MemTotal, info.CgroupVersion, infoErr)
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	initial := containertypes.Resources{NanoCPUs: 500_000_000, Memory: 256 << 20, MemorySwap: 256 << 20}
	created, err := engine.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: fmt.Sprintf("pandbox-resource-limit-contract-%d", time.Now().UnixNano()),
		Config: &containertypes.Config{Image: os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE"), Labels: ciResourceLabels(t),
			Entrypoint: []string{"/bin/sh"}, Cmd: []string{"-c", "exec sleep 60"}},
		HostConfig: &containertypes.HostConfig{NetworkMode: "none", CgroupnsMode: containertypes.CgroupnsModePrivate, Resources: initial},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := engine.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			t.Error(err)
		}
	})
	if _, err := engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	assertWorkspaceLimits(t, ctx, engine, created.ID, initial)
	if _, err := engine.ContainerUpdate(ctx, created.ID, client.ContainerUpdateOptions{Resources: &containertypes.Resources{}}); err != nil {
		t.Fatalf("zero-valued update: %v", err)
	}
	assertWorkspaceLimits(t, ctx, engine, created.ID, initial)
	if _, err := engine.ContainerUpdate(ctx, created.ID, client.ContainerUpdateOptions{Resources: &containertypes.Resources{Memory: -1}}); err == nil {
		t.Fatal("Engine accepted negative Memory")
	}
	assertWorkspaceLimits(t, ctx, engine, created.ID, initial)
	updated := containertypes.Resources{NanoCPUs: int64(info.NCPU) * 1_000_000_000, Memory: 512 << 20, MemorySwap: 512 << 20}
	if _, err := engine.ContainerUpdate(ctx, created.ID, client.ContainerUpdateOptions{Resources: &updated}); err != nil {
		t.Fatal(err)
	}
	assertWorkspaceLimits(t, ctx, engine, created.ID, updated)
	t.Logf("PANDBOX_RESOURCE_LIMIT_ENGINE_RECEIPT engine=%s cgroup=%s cpus=%d zero_ignored=true negative_memory_rejected=true full_cpu_quota=%d swap_max=0", info.ServerVersion, info.CgroupVersion, info.NCPU, updated.NanoCPUs)
}

func assertWorkspaceLimits(t *testing.T, ctx context.Context, engine *client.Client, id string, want containertypes.Resources) {
	t.Helper()
	result, err := engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	host := result.Container.HostConfig
	if host == nil || host.NanoCPUs != want.NanoCPUs || host.Memory != want.Memory || host.MemorySwap != want.MemorySwap {
		t.Fatalf("HostConfig limits = %+v, want CPU=%d memory=%d swap=%d", host, want.NanoCPUs, want.Memory, want.MemorySwap)
	}
	if result.Container.State == nil || !result.Container.State.Running {
		return
	}
	values := readWorkspaceCgroup(t, ctx, engine, id, "cpu.max", "memory.max", "memory.swap.max")
	expected := fmt.Sprintf("%d 100000 %d 0", want.NanoCPUs/10_000, want.Memory)
	if values != expected {
		t.Fatalf("effective cgroup limits = %q, want %q", values, expected)
	}
}

func readWorkspaceCgroup(t *testing.T, ctx context.Context, engine *client.Client, id string, files ...string) string {
	t.Helper()
	argv := []string{"cat"}
	for _, file := range files {
		argv = append(argv, "/sys/fs/cgroup/"+file)
	}
	exec, err := engine.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: argv, AttachStdout: true, AttachStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	attached, err := engine.ExecAttach(ctx, exec.ID, client.ExecAttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer attached.Close()
	var stdout, stderr bytes.Buffer
	_, copyErr := stdcopy.StdCopy(&stdout, &stderr, io.LimitReader(attached.Reader, 16<<10))
	status, inspectErr := engine.ExecInspect(ctx, exec.ID, client.ExecInspectOptions{})
	if copyErr != nil || inspectErr != nil || status.Running || status.ExitCode != 0 {
		t.Fatalf("read cgroup limits: exit=%d stderr=%s copy=%v inspect=%v", status.ExitCode, stderr.String(), copyErr, inspectErr)
	}
	return strings.Join(strings.Fields(stdout.String()), " ")
}

func startWorkspaceLimitInventoryE2E(t *testing.T, parent context.Context, collector *resources.Service) {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() { defer close(done); collector.RunCollector(ctx, time.Minute, 1) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.After(15 * time.Second)
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for collector.EngineCapacity() == nil {
		select {
		case <-deadline:
			t.Fatal("no fresh Engine capacity from the inventory sampler")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
}

func saveLowWorkspaceLimitsE2E(t *testing.T, baseURL, ownerCookie string) appRuntime.WorkspaceLimitsState {
	t.Helper()
	const path = "/v1/settings/sandbox-limits"
	const input = `{"expected_revision":0,"cpu_percent":10,"memory_gb":1}`
	var initial appRuntime.WorkspaceLimitsState
	decodeResponse(t, ownerAPIRequest(t, baseURL, ownerCookie, http.MethodGet, path, http.StatusOK), &initial)
	if initial.Settings.Revision != 0 || initial.Apply != nil || initial.Capacity == nil {
		t.Fatalf("unset limits or current Engine capacity missing: %+v", initial)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, baseURL+path, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", baseURL)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: ownerCookie})
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		t.Fatalf("save sandbox limits %d: %s", response.StatusCode, body)
	}
	var saved appRuntime.WorkspaceLimitsState
	decodeResponse(t, response, &saved)
	if saved.Capacity == nil || saved.Settings.Revision != 1 || saved.Settings.CPUPercent != 10 || saved.Settings.MemoryGB != 1 ||
		saved.Apply == nil || saved.Apply.Total == nil || saved.Apply.Applied != *saved.Apply.Total {
		t.Fatalf("save did not confirm all workspaces: %+v / %+v", saved, saved.Apply)
	}
	var reloaded appRuntime.WorkspaceLimitsState
	decodeResponse(t, ownerAPIRequest(t, baseURL, ownerCookie, http.MethodGet, path, http.StatusOK), &reloaded)
	if reloaded.Settings != saved.Settings || reloaded.Apply != nil {
		t.Fatalf("reloaded limits did not preserve the desired revision: %+v", reloaded)
	}
	return saved
}

func runLowCodexE2E(t *testing.T, ctx context.Context, baseURL, token string, sessions *session.Service, runtime appRuntime.AgentRuntime, profile environment.Profile, saved appRuntime.WorkspaceLimitsState) {
	t.Helper()
	engine, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	response := apiRequestOneOf(t, baseURL, token, http.MethodPost, "/v1/sessions", "low-cap-codex", map[string]any{
		"profile_id": profile.ID, "profile_revision": profile.Revision, "capabilities": []string{}, "launch_mode": "headless",
	}, http.StatusAccepted, http.StatusCreated)
	var created struct {
		Session session.Record `json:"session"`
	}
	decodeResponse(t, response, &created)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := sessions.Delete(cleanup, auth.OwnerID, created.Session.ID, true); err != nil {
			t.Error(err)
		}
	})
	workspace := waitForLowCapWorkspace(t, ctx, sessions, created.Session.ID)
	const codex = `
import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';
const child = spawn('codex', ['app-server', '--listen', 'stdio://', '-c', 'check_for_update_on_startup=false'], {stdio:['pipe','pipe','inherit']});
const lines = createInterface({input: child.stdout});
const timer = setTimeout(() => { child.kill(); process.exitCode = 1; lines.close(); }, 15000);
let initialized = false;
child.on('exit', () => { clearTimeout(timer); if (!initialized) process.exitCode = 1; });
child.stdin.on('error', () => { process.exitCode = 1; });
child.stdin.write(JSON.stringify({id:1,method:'initialize',params:{clientInfo:{name:'pandbox-workspace-limits',version:'1'}}}) + '\n');
for await (const line of lines) {
  let reply;
  try { reply = JSON.parse(line); } catch { continue; }
  if (reply.id !== 1) continue;
  initialized = Boolean(reply.result);
  child.kill();
  break;
}
if (initialized) console.log('codex-initialized');`
	runLowWorkspaceToolE2E(t, ctx, engine, runtime, workspace, saved, "codex",
		[]string{"node", "--input-type=module", "-e", codex}, "codex-initialized")
}

func waitForLowCapWorkspace(t *testing.T, ctx context.Context, sessions *session.Service, id string) session.Record {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		record, err := sessions.Get(ctx, auth.OwnerID, id)
		if err != nil {
			t.Fatal(err)
		}
		if record.IsReadyForWork() {
			return record
		}
		if time.Now().After(deadline) || record.Status != session.StateProvisioning && record.Status != session.StateReady {
			t.Fatalf("low-cap Codex workspace did not become ready: %s", record.Status)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func runLowPlaywrightE2E(t *testing.T, ctx context.Context, engine *client.Client, runtime appRuntime.AgentRuntime, workspace session.Record, saved appRuntime.WorkspaceLimitsState) {
	t.Helper()
	const playwright = `
tmpdir=$(mktemp -d /workspace/repo/.limit-browser.XXXXXX)
trap 'rm -rf "$tmpdir"' EXIT
printf '<h1>Workspace limits</h1>\n' > "$tmpdir/page.html"
playwright screenshot --browser=chromium --timeout=20000 "file://$tmpdir/page.html" "$tmpdir/check.png"
test -s "$tmpdir/check.png"
printf 'playwright-screenshot\n'`
	runLowWorkspaceToolE2E(t, ctx, engine, runtime, workspace, saved, "playwright",
		[]string{"/bin/bash", "-ceu", playwright}, "playwright-screenshot")
}

func runLowWorkspaceToolE2E(t *testing.T, ctx context.Context, engine *client.Client, runtime appRuntime.AgentRuntime, workspace session.Record, saved appRuntime.WorkspaceLimitsState, tool string, argv []string, output string) {
	t.Helper()
	quota := int64(saved.Capacity.CPUs) * 100_000_000
	assertWorkspaceLimits(t, ctx, engine, workspace.ContainerID, containertypes.Resources{NanoCPUs: quota, Memory: 1 << 30, MemorySwap: 1 << 30})
	result, runErr := appRuntime.RunManaged(ctx, runtime, workspace.RuntimeIdentity(), appRuntime.RunRequest{
		Argv: argv, WorkingDir: "/workspace/repo", Timeout: 25 * time.Second,
	})
	stats := strings.Fields(readWorkspaceCgroup(t, ctx, engine, workspace.ContainerID, "memory.peak", "memory.events"))
	if len(stats) < 3 || len(stats)%2 == 0 {
		t.Fatalf("missing memory peak/events: %v", stats)
	}
	peak, err := strconv.ParseInt(stats[0], 10, 64)
	if err != nil || peak <= 0 || peak > 1<<30 {
		t.Fatalf("invalid effective memory peak: %v", stats)
	}
	for idx := 1; idx < len(stats); idx += 2 {
		if (stats[idx] == "oom" || stats[idx] == "oom_kill" || stats[idx] == "oom_group_kill") && stats[idx+1] != "0" {
			t.Fatalf("1 GB workspace limit triggered an out-of-memory event during %s: %v", tool, stats)
		}
	}
	if runErr != nil || result.ExitCode != 0 || !bytes.Contains(result.Stdout, []byte(output)) {
		t.Fatalf("low-cap %s did not complete: exit=%d error=%v, memory=%v", tool, result.ExitCode, runErr, stats)
	}
	t.Logf("PANDBOX_WORKSPACE_LIMITS_TOOLS_RECEIPT tool=%s outcome=%s cpu_percent=10 memory_gb=1 memory_peak=%d memory_events=%q", tool, output, peak, strings.Join(stats[1:], " "))
}
