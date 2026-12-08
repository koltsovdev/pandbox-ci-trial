//go:build dockerintegration

package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/koltsovdev/pandbox/internal/artifact"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
)

func TestClearCodexAuthProjectionSupportsLegacyAndGenerationLayouts(t *testing.T) {
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE is not set")
	}
	installationID := fmt.Sprintf("projection-cleanup-%d", time.Now().UnixNano())
	runtime, err := Open(installationID, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	retained := &deletedFilesStore{}
	runtime.SetDeletedFilesRepository(retained)
	retainedfiles.Register(t, retained, runtime.installationID)
	defer runtime.Close()
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-auth-projection-cleanup-test"))
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	volume := "pandbox-" + installationID + "-codex-auth"
	if _, err := docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volume}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_, _ = docker.VolumeRemove(cleanup, volume, client.VolumeRemoveOptions{Force: true})
	})

	runProjectionFixture(t, ctx, docker, image, volume, `
printf '%s\n' '{"generation":"legacy-generation"}' > /projection/status.json
printf '%s\n' '{"tokens":{"access_token":"legacy-secret"}}' > /projection/auth.json
`)
	if err := runtime.ClearCodexAuthProjection(ctx, image, "legacy-generation"); err != nil {
		t.Fatalf("clear legacy projection: %v", err)
	}
	runProjectionFixture(t, ctx, docker, image, volume, `test ! -e /projection/auth.json; test ! -e /projection/status.json`)

	runProjectionFixture(t, ctx, docker, image, volume, `
mkdir -p /projection/generations/old-generation /projection/generations/new-generation
printf old > /projection/generations/old-generation/auth.json
printf '%s\n' '{"generation":"new-generation"}' > /projection/generations/new-generation/status.json
printf new > /projection/generations/new-generation/auth.json
ln -s generations/new-generation/status.json /projection/status.json
ln -s generations/new-generation/auth.json /projection/auth.json
`)
	if err := runtime.ClearCodexAuthProjection(ctx, image, "old-generation"); err != nil {
		t.Fatalf("clear replaced generation: %v", err)
	}
	runProjectionFixture(t, ctx, docker, image, volume, `
test "$(cat /projection/auth.json)" = new
test "$(cat /projection/status.json)" = '{"generation":"new-generation"}'
test ! -e /projection/generations/old-generation
`)
}

func runProjectionFixture(t *testing.T, ctx context.Context, docker *client.Client, image, volume, script string) {
	t.Helper()
	name := fmt.Sprintf("pandbox-projection-fixture-%d", time.Now().UnixNano())
	created, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:       name,
		Config:     &containertypes.Config{Image: image, User: "root", Cmd: []string{"/bin/sh", "-ceu", script}},
		HostConfig: &containertypes.HostConfig{NetworkMode: "none", Mounts: []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: volume, Target: "/projection"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = docker.ContainerRemove(context.Background(), created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}()
	if _, err := docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	wait := docker.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	select {
	case err := <-wait.Error:
		t.Fatal(err)
	case result := <-wait.Result:
		if result.StatusCode != 0 {
			t.Fatalf("projection fixture %q exited with %d", script, result.StatusCode)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestPersistentRuntimeBridgeDetachesWithoutTerminatingPayloads(t *testing.T) {
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE is not set")
	}
	runtime, err := Open("docker-integration", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	retained := &deletedFilesStore{}
	runtime.SetDeletedFilesRepository(retained)
	retainedfiles.Register(t, retained, runtime.installationID)
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sandbox, err := createProvisionedWorkspace(t, ctx, runtime, appRuntime.SandboxSpec{OutputOwnerID: "owner", SessionID: fmt.Sprintf("agent-%d", time.Now().UnixNano()), Image: image, AgentRuntime: true})
	if err != nil {
		t.Fatal(err)
	}
	inspectedContainer, err := runtime.engine.ContainerInspect(ctx, sandbox.ContainerID, client.ContainerInspectOptions{})
	if err != nil || inspectedContainer.Container.HostConfig == nil || inspectedContainer.Container.HostConfig.Init == nil || !*inspectedContainer.Container.HostConfig.Init {
		t.Fatalf("production sandbox does not have Docker init enabled: inspect=%+v error=%v", inspectedContainer.Container.HostConfig, err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_ = runtime.Delete(cleanup, sandbox)
	})

	bridge := openAgentEventually(t, ctx, runtime, sandbox)
	if err := runtime.PutFile(ctx, appRuntime.Sandbox{ContainerID: sandbox.ContainerID, SessionID: sandbox.SessionID, Role: appRuntime.RoleWorkspace}, "/workspace/attachments/agent-readable.txt", []byte("agent-readable"), 0o600); err != nil {
		t.Fatalf("put file into root-agent sandbox: %v", err)
	}
	readable, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"cat", "/workspace/attachments/agent-readable.txt"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || readable.ExitCode != 0 || string(readable.Stdout) != "agent-readable" {
		t.Fatalf("UID 1000 cannot read injected file: result=%+v error=%v", readable, err)
	}
	prepareRace, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"/bin/sh", "-c", "printf outside > /workspace/repo/outside; chmod 0644 /workspace/repo/outside; ln -s /workspace/repo/outside /workspace/attachments/replaced"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || prepareRace.ExitCode != 0 {
		t.Fatalf("prepare symlink replacement: result=%+v error=%v", prepareRace, err)
	}
	if err := runtime.PutFile(ctx, sandbox, "/workspace/attachments/replaced", []byte("inside"), 0o600); err != nil {
		t.Fatalf("atomically replace upload symlink: %v", err)
	}
	metadata, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"/bin/sh", "-c", "cat /workspace/repo/outside; stat -c %a /workspace/repo/outside; cat /workspace/attachments/replaced; stat -c %a /workspace/attachments/replaced"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || metadata.ExitCode != 0 || string(metadata.Stdout) != "outside644\ninside600\n" {
		t.Fatalf("scoped upload changed symlink target: result=%+v error=%v", metadata, err)
	}
	escape, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"/bin/sh", "-c", "rm -rf /workspace/attachments; ln -s /var/lib/pandbox-runtime /workspace/attachments"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || escape.ExitCode != 0 {
		t.Fatalf("prepare parent symlink: result=%+v error=%v", escape, err)
	}
	if contents, readErr := runtime.ReadFile(ctx, sandbox, "/workspace/attachments/runtime.json", 64<<10); readErr == nil {
		t.Fatalf("scoped read escaped through parent symlink: %q", contents)
	}
	restore, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"/bin/sh", "-c", "rm /workspace/attachments; mkdir /workspace/attachments"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || restore.ExitCode != 0 {
		t.Fatalf("restore attachments directory: result=%+v error=%v", restore, err)
	}
	for _, capability := range []string{"cgroup_v2", "cgroup_kill", "atomic_cgroup_launch", appRuntime.CapabilityContainerInitReapingV1} {
		if !bridge.Identity().HasCapability(capability) {
			t.Fatalf("production agent lacks %s capability: %+v", capability, bridge.Identity())
		}
	}
	if !bridge.Identity().HasCapability(appRuntime.CapabilityProcessSpecV1) || bridge.Identity().ProcessProfile == nil || bridge.Identity().ProcessProfile.Home != "/home/sandbox" {
		t.Fatalf("production agent lacks the process specification profile: %+v", bridge.Identity())
	}
	capability := bridge.Identity().CgroupCapability
	if capability == nil || capability.Version != "v2" || capability.Type != "domain" || !capability.KernelKill || !capability.AtomicLaunch || !capability.InitReaping || capability.PayloadUID != 1000 || capability.PayloadGID != 1000 || len(capability.Groups) != 3 || capability.Kernel == "" {
		t.Fatalf("invalid cgroup capability proof: %+v", capability)
	}
	t.Logf("cgroup delegation proof: %+v", *capability)
	incarnation := bridge.Identity().Incarnation
	requestAgent(t, ctx, bridge, map[string]any{"type": "output.storage.allocate", "request_id": "allocate-output", "owner_id": "owner", "operation_id": "allocation-1", "sequence": 1, "allocated_bytes": 4 << 20})

	verifyClaudeContextChannel(t, ctx, bridge)

	processContext, err := appRuntime.RunManaged(ctx, runtime, appRuntime.Sandbox{ContainerID: sandbox.ContainerID, SessionID: sandbox.SessionID, Role: appRuntime.RoleWorkspace, RuntimeIncarnation: incarnation}, appRuntime.RunRequest{
		Argv: []string{"/bin/sh", "-ceu", `test "$HOME" = /home/sandbox; test "$USER" = sandbox; test "$CODEX_HOME" = /home/sandbox/.codex; test "$PATH" != /root; test -z "${PANDBOX_INSTALLATION_ID:-}"; test ! -e /proc/self/fd/3; test ! -e /proc/self/fd/4; printf process-context-ok`}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second,
	})
	if err != nil || processContext.ExitCode != 0 || string(processContext.Stdout) != "process-context-ok" {
		t.Fatalf("explicit payload process context = %+v, %v; stderr=%s", processContext, err, processContext.Stderr)
	}
	overriddenContext, err := appRuntime.RunManaged(ctx, runtime, appRuntime.Sandbox{ContainerID: sandbox.ContainerID, SessionID: sandbox.SessionID, Role: appRuntime.RoleWorkspace, RuntimeIncarnation: incarnation}, appRuntime.RunRequest{
		Argv: []string{"/bin/sh", "-ceu", `test "$HOME" = /workspace/repo/custom-home; test "$PATH" = /custom/bin; printf override-ok`}, WorkingDir: "/workspace/repo", Environment: []string{"HOME=/workspace/repo/custom-home", "PATH=/custom/bin"}, Timeout: 10 * time.Second,
	})
	if err != nil || overriddenContext.ExitCode != 0 || string(overriddenContext.Stdout) != "override-ok" {
		t.Fatalf("public payload overrides = %+v, %v; stderr=%s", overriddenContext, err, overriddenContext.Stderr)
	}
	requestAgent(t, ctx, bridge, map[string]any{
		"type": "terminal.open", "request_id": "open-terminal", "terminal_id": "terminal-1", "generation": 1, "operation_id": "open-1", "argv": []string{"/bin/bash", "--noprofile", "--norc", "-i"},
	})
	marker := "/workspace/repo/bridge-detached"
	requestAgent(t, ctx, bridge, map[string]any{
		"type": "execution.start", "request_id": "start-execution", "execution_id": "execution-1", "spec_fingerprint": strings.Repeat("a", 64),
		"argv": []string{"/bin/sh", "-c", "sleep .3; echo survived > " + marker}, "working_dir": "/workspace/repo",
	})
	diagnostics := requestAgent(t, ctx, bridge, map[string]any{"type": "runtime.diagnostics", "request_id": "diagnostics", "after_sequence": 0})
	encodedDiagnostics, err := json.Marshal(diagnostics)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"sleep .3", marker, "spec_fingerprint", "environment", "credential"} {
		if bytes.Contains(encodedDiagnostics, []byte(forbidden)) {
			t.Fatalf("runtime diagnostics exposed payload data %q: %s", forbidden, encodedDiagnostics)
		}
	}
	audit, ok := diagnostics["audit"].(map[string]any)
	latestSequence, latestOK := audit["latest_sequence"].(float64)
	if !ok || !latestOK || latestSequence < 2 {
		t.Fatalf("runtime lifecycle audit is incomplete: %#v", diagnostics)
	}
	metrics, metricsOK := diagnostics["metrics"].(map[string]any)
	pidsCurrent, currentOK := metrics["pids_current"].(float64)
	pidsMax, hasFiniteMax := metrics["pids_max"].(float64)
	observedMax := capability.SandboxPIDsLimit
	maxMatches := observedMax == "max" && !hasFiniteMax || hasFiniteMax && observedMax == pidsMax
	if !metricsOK || !currentOK || pidsCurrent < 1 || !maxMatches {
		t.Fatalf("runtime PID diagnostics are incomplete: %#v", diagnostics)
	}
	pidsEventsBefore, _ := metrics["pids_events_max"].(float64)
	controlOperation := "docker-init-wave-control"
	requestAgent(t, ctx, bridge, map[string]any{
		"type": "terminal.control.prepare", "request_id": "prepare-wave-control", "runtime_incarnation": incarnation,
		"terminal_id": "terminal-1", "generation": 1, "operation_id": controlOperation, "client_id": "docker-integration-client",
		"desired_access": "acquire_or_resume", "expected_controller_epoch": 0,
	})
	requestAgent(t, ctx, bridge, map[string]any{
		"type": "terminal.attach", "request_id": "attach-wave-control", "runtime_incarnation": incarnation,
		"terminal_id": "terminal-1", "generation": 1, "attachment_id": "docker-integration-attachment", "client_id": "docker-integration-client", "intent": "resume",
		"control_operation_id": controlOperation, "desired_access": "acquire_or_resume", "expected_controller_epoch": 0,
	})
	terminalState := requestAgent(t, ctx, bridge, map[string]any{"type": "terminal.inspect", "request_id": "inspect-wave-root", "runtime_incarnation": incarnation, "terminal_id": "terminal-1", "generation": 1})
	terminalRecord, ok := terminalState["terminal"].(map[string]any)
	if !ok || terminalRecord["controller_id"] != "docker-integration-attachment" {
		t.Fatalf("terminal control was not established: %#v", terminalState)
	}
	payloadPID := terminalRecord["payload_pid"]
	waveMarker := "/workspace/repo/init-reaping-wave"
	wave := fmt.Sprintf(`i=0; while [ "$i" -lt 600 ]; do /bin/sh -c '(/bin/true) &' ; i=$((i+1)); done; deadline=$((SECONDS+5)); while [ "$(cat /sys/fs/cgroup/pids.current)" -gt %d ] && [ "$SECONDS" -lt "$deadline" ]; do sleep .02; done; echo wave-ok > %s`+"\n", int(pidsCurrent)+12, waveMarker)
	requestAgent(t, ctx, bridge, map[string]any{
		"type": "terminal.input", "request_id": "run-orphan-wave", "runtime_incarnation": incarnation, "terminal_id": "terminal-1", "generation": 1,
		"attachment_id": "docker-integration-attachment", "controller_epoch": terminalRecord["controller_epoch"], "data": base64.StdEncoding.EncodeToString([]byte(wave)),
	})
	waitForFile := func(path, want string) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			result, runErr := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"/bin/sh", "-c", "cat " + path}, WorkingDir: "/workspace/repo", Timeout: 2 * time.Second})
			if runErr == nil && result.ExitCode == 0 && strings.TrimSpace(string(result.Stdout)) == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("terminal did not produce %s", path)
	}
	waitForFile(waveMarker, "wave-ok")
	terminalState = requestAgent(t, ctx, bridge, map[string]any{"type": "terminal.inspect", "request_id": "inspect-wave-root-after", "runtime_incarnation": incarnation, "terminal_id": "terminal-1", "generation": 1})
	terminalRecord, _ = terminalState["terminal"].(map[string]any)
	if terminalRecord["status"] != "running" || terminalRecord["payload_pid"] != payloadPID {
		t.Fatalf("orphan wave replaced or stopped the shell: before=%v after=%#v", payloadPID, terminalRecord)
	}
	nextMarker := "/workspace/repo/init-reaping-next-command"
	requestAgent(t, ctx, bridge, map[string]any{
		"type": "terminal.input", "request_id": "run-after-orphan-wave", "runtime_incarnation": incarnation, "terminal_id": "terminal-1", "generation": 1,
		"attachment_id": "docker-integration-attachment", "controller_epoch": terminalRecord["controller_epoch"], "data": base64.StdEncoding.EncodeToString([]byte("echo next-ok > " + nextMarker + "\n")),
	})
	waitForFile(nextMarker, "next-ok")
	afterWave := requestAgent(t, ctx, bridge, map[string]any{"type": "runtime.diagnostics", "request_id": "diagnostics-after-wave", "after_sequence": 0})
	afterMetrics, _ := afterWave["metrics"].(map[string]any)
	pidsEventsAfter, _ := afterMetrics["pids_events_max"].(float64)
	pidsAfter, _ := afterMetrics["pids_current"].(float64)
	if pidsEventsAfter != pidsEventsBefore || pidsAfter > pidsCurrent+12 {
		t.Fatalf("orphan wave leaked PID capacity: before=%#v after=%#v", metrics, afterMetrics)
	}
	if err := bridge.Close(); err != nil {
		t.Fatalf("detach first bridge: %v", err)
	}

	time.Sleep(500 * time.Millisecond)
	if err := runtime.Close(); err != nil {
		t.Fatalf("close first backend Docker client: %v", err)
	}
	runtime, err = Open("docker-integration", slog.Default())
	if err != nil {
		t.Fatalf("open replacement backend Docker client: %v", err)
	}
	runtime.SetDeletedFilesRepository(retained)
	defer runtime.Close()
	for index := 0; index < 3; index++ {
		bridge = openAgentEventually(t, ctx, runtime, sandbox)
		if bridge.Identity().Incarnation != incarnation {
			t.Fatalf("runtime incarnation changed across detach: %q != %q", bridge.Identity().Incarnation, incarnation)
		}
		response := requestAgent(t, ctx, bridge, map[string]any{"type": "runtime.inspect", "request_id": fmt.Sprintf("inspect-%d", index)})
		terminals, ok := response["terminals"].([]any)
		var terminal map[string]any
		if ok {
			for _, value := range terminals {
				candidate, candidateOK := value.(map[string]any)
				if candidateOK && candidate["id"] == "terminal-1" {
					terminal = candidate
					break
				}
			}
		}
		if terminal == nil || terminal["status"] == "ended" {
			t.Fatalf("terminal after reconnect = %#v", response["terminals"])
		}
		if err := bridge.Close(); err != nil {
			t.Fatalf("detach bridge %d: %v", index, err)
		}
	}
	result, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"cat", marker}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || result.ExitCode != 0 || strings.TrimSpace(string(result.Stdout)) != "survived" {
		t.Fatalf("detached execution result = %+v, %v", result, err)
	}
}

func openAgentEventually(t *testing.T, ctx context.Context, runtime *Runtime, sandbox appRuntime.Sandbox) appRuntime.AgentBridge {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		bridge, err := runtime.OpenAgent(ctx, appRuntime.Sandbox{ContainerID: sandbox.ContainerID, SessionID: sandbox.SessionID, Role: appRuntime.RoleWorkspace})
		if err == nil {
			return bridge
		}
		if time.Now().After(deadline) {
			t.Fatalf("open runtime agent: %v\ncontainer logs:\n%s", err, integrationContainerLogs(runtime, sandbox.ContainerID))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func integrationContainerLogs(runtime *Runtime, containerID string) string {
	apiClient, ok := runtime.engine.(*client.Client)
	if !ok {
		return "unavailable for non-Docker engine"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	logs, err := apiClient.ContainerLogs(ctx, containerID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "100"})
	if err != nil {
		return "read logs: " + err.Error()
	}
	defer logs.Close()
	var output bytes.Buffer
	if _, err := stdcopy.StdCopy(&output, &output, logs); err != nil {
		return "decode logs: " + err.Error()
	}
	return output.String()
}

func requestAgent(t *testing.T, ctx context.Context, bridge appRuntime.AgentBridge, request map[string]any) map[string]any {
	t.Helper()
	if _, exists := request["runtime_incarnation"]; !exists {
		request["runtime_incarnation"] = bridge.Identity().Incarnation
	}
	if err := bridge.Send(ctx, request); err != nil {
		t.Fatal(err)
	}
	requestID, _ := request["request_id"].(string)
	for {
		var response map[string]any
		if err := bridge.Receive(ctx, &response); err != nil {
			t.Fatal(err)
		}
		if response["request_id"] != requestID {
			continue
		}
		if response["type"] == "error" {
			t.Fatalf("agent request failed: %#v", response)
		}
		return response
	}
}

func TestDockerSandboxLifecycle(t *testing.T) {
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE is not set")
	}
	runtime, err := Open("docker-integration", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	retained := &deletedFilesStore{}
	runtime.SetDeletedFilesRepository(retained)
	retainedfiles.Register(t, retained, runtime.installationID)
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := runtime.VerifyProcessRuntimeImage(ctx, image); err != nil {
		t.Fatalf("sandbox image must expose the production runtime contract label: %v", err)
	}
	sessionID := fmt.Sprintf("integration-%d", time.Now().UnixNano())
	sandbox, err := createProvisionedWorkspace(t, ctx, runtime, appRuntime.SandboxSpec{OutputOwnerID: "owner", SessionID: sessionID, Image: image})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_ = runtime.Delete(cleanup, sandbox)
	})
	if _, err := runtime.Inspect(ctx, sandbox.ContainerID); err != nil {
		t.Fatal(err)
	}
	runtimeHelper, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"sh", "-c", "test -x /opt/pandbox/runtime/bin/pandbox-workspace-init"}, WorkingDir: "/workspace", Timeout: 10 * time.Second})
	if err != nil || runtimeHelper.ExitCode != 0 {
		t.Fatalf("sandbox payload user must be able to execute runtime helpers: %+v, %v", runtimeHelper, err)
	}
	writable, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"sh", "-c", "test -w /workspace/repo && touch /workspace/repo/.pandbox-write-test"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || writable.ExitCode != 0 {
		t.Fatalf("workspace must be writable by sandbox user: %+v, %v", writable, err)
	}
	writeFixture, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"sh", "-c", "printf pandbox-lifecycle > /home/sandbox/lifecycle.txt"}, WorkingDir: "/workspace", Timeout: 10 * time.Second})
	if err != nil || writeFixture.ExitCode != 0 {
		t.Fatalf("prepare generic lifecycle file: %+v, %v", writeFixture, err)
	}
	result, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"cat", "/home/sandbox/lifecycle.txt"}, WorkingDir: "/workspace", Timeout: 10 * time.Second})
	if err != nil || string(result.Stdout) != "pandbox-lifecycle" {
		t.Fatalf("Run = %+v, %v", result, err)
	}

	cancelCtx, cancelExecution := context.WithCancel(ctx)
	canceled := make(chan error, 1)
	go func() {
		_, runErr := runtime.RunStream(cancelCtx, appRuntime.RunRequest{
			ContainerID: sandbox.ContainerID,
			Argv:        []string{"sh", "-c", "touch /workspace/repo/cancel-started; sleep 2; touch /workspace/repo/delayed-sentinel"},
			WorkingDir:  "/workspace/repo",
		}, io.Discard, io.Discard)
		canceled <- runErr
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		started, runErr := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"test", "-e", "/workspace/repo/cancel-started"}, WorkingDir: "/workspace/repo", Timeout: 2 * time.Second})
		if runErr == nil && started.ExitCode == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("delayed cancellation command did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancelExecution()
	select {
	case runErr := <-canceled:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("canceled execution error = %v", runErr)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("canceled execution did not terminate and wait")
	}
	time.Sleep(2200 * time.Millisecond)
	afterCancel, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, Argv: []string{"sh", "-c", "test ! -e /workspace/repo/delayed-sentinel && printf next-execution"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second})
	if err != nil || afterCancel.ExitCode != 0 || string(afterCancel.Stdout) != "next-execution" {
		t.Fatalf("execution after cancel = %+v, %v", afterCancel, err)
	}

	secondID := fmt.Sprintf("integration-second-%d", time.Now().UnixNano())
	second, err := createProvisionedWorkspace(t, ctx, runtime, appRuntime.SandboxSpec{OutputOwnerID: "owner", SessionID: secondID, Image: image})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_ = runtime.Delete(cleanup, second)
	})
	isolated, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: second.ContainerID, Argv: []string{"sh", "-c", "test ! -e /home/sandbox/lifecycle.txt && ! command -v codex"}, WorkingDir: "/workspace", Timeout: 10 * time.Second})
	if err != nil || isolated.ExitCode != 0 {
		t.Fatalf("independent base sandbox check = %+v, %v", isolated, err)
	}
	if err := runtime.Delete(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Delete(ctx, sandbox); err != nil {
		t.Fatalf("idempotent Delete = %v", err)
	}
	if _, err := runtime.Inspect(ctx, sandbox.ContainerID); err == nil {
		t.Fatal("deleted sandbox is still inspectable")
	}
	foundManifest := false
	for _, record := range retained.records {
		if record.ID != sandbox.ContainerID {
			continue
		}
		foundManifest = true
		if len(record.Volumes) != 2 || len(record.ImmediateVolumes) == 0 {
			t.Fatalf("unexpected recovery/cleanup volume scope: %+v", record)
		}
		engine := runtime.engine.(ownerVolumeEngine)
		for _, ref := range record.ImmediateVolumes {
			if _, err := engine.VolumeInspect(ctx, ref.Name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
				t.Fatalf("non-retained volume survived deletion: %s: %v", ref.Name, err)
			}
		}
		for _, ref := range record.Volumes {
			if _, err := engine.VolumeInspect(ctx, ref.Name, client.VolumeInspectOptions{}); err != nil {
				t.Fatalf("recovery files disappeared before expiry: %s: %v", ref.Name, err)
			}
		}
	}
	if !foundManifest {
		t.Fatal("deleted sandbox has no durable recovery manifest")
	}
}

func currentReconnectOptions(t *testing.T, runtime *Runtime, sessionID, imageID string) client.ContainerCreateOptions {
	t.Helper()
	options, err := buildCreateOptions(appRuntime.SandboxSpec{
		OutputOwnerID: "owner", SessionID: sessionID, Image: imageID, AgentRuntime: true,
	}, runtime.installationID)
	if err != nil {
		t.Fatal(err)
	}
	runtime.decorateResourceLabels(options.Config.Labels)
	labels := make(map[string]string, len(runtime.resourceLabels)+1)
	maps.Copy(labels, runtime.resourceLabels)
	if fixture := os.Getenv("PANDBOX_TEST_RECONNECT_CASE"); fixture != "" {
		const marker = "io.pandbox.test.reconnect-case"
		options.Config.Labels[marker], labels[marker] = fixture, fixture
	}
	// Explicit anonymous mounts let Docker stamp ownership as each volume is
	// created. They remain discoverable even when Create's reply is lost.
	for target := range options.Config.Volumes {
		options.HostConfig.Mounts = append(options.HostConfig.Mounts, mounttypes.Mount{
			Type: mounttypes.TypeVolume, Target: target,
			VolumeOptions: &mounttypes.VolumeOptions{Labels: labels},
		})
	}
	options.Config.Volumes = nil
	return options
}

func currentReconnectVolumes(t *testing.T, ctx context.Context, runtime *Runtime, id string) []string {
	t.Helper()
	inspected, err := runtime.engine.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{
		"/run/pandbox": true, "/var/lib/pandbox-runtime": true, "/workspace": true,
		"/home/sandbox": true, "/opt/pandbox/tools": true,
	}
	for key, value := range runtime.resourceLabels {
		if inspected.Container.Config.Labels[key] != value {
			t.Fatalf("container ownership label %s missing", key)
		}
	}
	volumes := make([]string, 0, len(expected))
	for _, mount := range inspected.Container.Mounts {
		if mount.Type != mounttypes.TypeVolume || !expected[mount.Destination] {
			t.Fatalf("unexpected fixture mount: %+v", mount)
		}
		volume, err := runtime.engine.(ownerVolumeEngine).VolumeInspect(ctx, mount.Name, client.VolumeInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, anonymous := volume.Volume.Labels["com.docker.volume.anonymous"]; !anonymous {
			t.Fatalf("fixture volume %s is not anonymous", mount.Name)
		}
		for key, value := range runtime.resourceLabels {
			if volume.Volume.Labels[key] != value {
				t.Fatalf("volume %s ownership label %s missing", mount.Name, key)
			}
		}
		delete(expected, mount.Destination)
		volumes = append(volumes, mount.Name)
	}
	if len(expected) != 0 {
		t.Fatalf("missing fixture mounts: %v", expected)
	}
	return volumes
}

func TestCurrentRuntimeReconnectPreservesActiveExecution(t *testing.T) {
	image := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if image == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE is not set")
	}
	runtime, err := Open("current-reconnect-integration", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	retained := &deletedFilesStore{}
	runtime.SetDeletedFilesRepository(retained)
	retainedfiles.Register(t, retained, runtime.installationID)
	t.Cleanup(func() { _ = runtime.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	imageID, err := runtime.ResolveImage(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	sessionID := fmt.Sprintf("current-reconnect-%d", time.Now().UnixNano())
	options := currentReconnectOptions(t, runtime, sessionID, imageID)
	fixtureEngine := runtime.engine
	fault := os.Getenv("PANDBOX_TEST_RECONNECT_FAULT")
	if fault != "" && os.Getenv("PANDBOX_TEST_RECONNECT_CASE") == "" {
		t.Fatal("reconnect fault requires an isolated fixture case")
	}
	if fault == "lost-create-reply" {
		faultClient, err := client.New(client.FromEnv, client.WithResponseHook(func(reply *http.Response) {
			if reply.StatusCode == http.StatusCreated && reply.Request != nil &&
				strings.HasSuffix(reply.Request.URL.Path, "/containers/create") {
				// Docker committed Create, but the SDK loses the response body before decoding an ID.
				reply.Body = struct {
					io.Reader
					io.Closer
				}{strings.NewReader(`{"Id":`), reply.Body}
			}
		}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = faultClient.Close() })
		fixtureEngine = faultClient
	}
	created, err := fixtureEngine.ContainerCreate(ctx, options)
	if fault == "lost-create-reply" && errors.Is(err, io.ErrUnexpectedEOF) {
		t.Log("PANDBOX_CI_PASS:reconnect-create-reply-lost")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	sandbox := appRuntime.Sandbox{
		ContainerID: created.ID, SessionID: sessionID, Role: appRuntime.RoleWorkspace,
		RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(),
	}
	var volumes []string
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if _, err := runtime.engine.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			t.Errorf("remove current reconnect fixture: %v", err)
		}
		for _, name := range volumes {
			if _, err := runtime.engine.(ownerVolumeEngine).VolumeInspect(cleanup, name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
				t.Errorf("fixture volume %s absence unconfirmed: %v", name, err)
			}
		}
	})
	volumes = currentReconnectVolumes(t, ctx, runtime, created.ID)
	if _, err := runtime.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if fault == "hard-cancel" {
		fmt.Println("PANDBOX_CI_STAGE:reconnect-fixture-running")
		// Kill the actual Go integration process before it can run t.Cleanup.
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		t.Fatal("hard cancellation returned")
	}
	var bridge appRuntime.AgentBridge
	for ctx.Err() == nil {
		bridge, err = runtime.OpenAgent(ctx, sandbox)
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("open current runtime: %v; logs=%s", err, integrationContainerLogs(runtime, created.ID))
	}
	sandbox.RuntimeIncarnation = bridge.Identity().Incarnation
	if bridge.Identity().Contract != appRuntime.CurrentContractDigest() {
		t.Fatalf("current runtime announced contract %q", bridge.Identity().Contract)
	}
	requestAgent(t, ctx, bridge, map[string]any{"type": "output.storage.allocate", "request_id": "allocate-output", "owner_id": "owner", "operation_id": "allocation-1", "sequence": 1, "allocated_bytes": 4 << 20})
	started := requestAgent(t, ctx, bridge, map[string]any{
		"type": "execution.start", "request_id": "current-start", "execution_id": "current-active",
		"spec_fingerprint": strings.Repeat("a", 64), "argv": []string{"/bin/sh", "-c", "sleep 90"},
		"working_dir": "/workspace/repo", "environment": map[string]string{},
	})
	execution, _ := started["execution"].(map[string]any)
	pid, _ := execution["supervisor_pid"].(float64)
	if execution["status"] != "running" || pid <= 0 {
		t.Fatalf("current execution was not active: %#v", execution)
	}
	_ = bridge.Close()

	if _, err := appRuntime.ProcessIdentity(ctx, runtime, sandbox); err != nil {
		t.Fatalf("current backend rejected current runtime: %v", err)
	}
	inspectionBridge, err := runtime.OpenAgent(ctx, sandbox)
	if err != nil {
		t.Fatalf("new backend lost access to current runtime: %v", err)
	}
	defer inspectionBridge.Close()
	inspected := requestAgent(t, ctx, inspectionBridge, map[string]any{"type": "runtime.inspect", "request_id": "current-inspect"})
	executions, _ := inspected["executions"].([]any)
	if len(executions) != 1 {
		t.Fatalf("current active execution inventory = %#v", executions)
	}
	inventoryEntry, _ := executions[0].(map[string]any)
	if inventoryEntry["id"] != "current-active" || inventoryEntry["status"] != "running" {
		t.Fatalf("current active execution inventory entry = %#v", inventoryEntry)
	}
	detailed := requestAgent(t, ctx, inspectionBridge, map[string]any{
		"type": "execution.inspect", "request_id": "current-execution-inspect", "execution_id": "current-active",
	})
	after, _ := detailed["execution"].(map[string]any)
	if after["id"] != "current-active" || after["status"] != "running" || after["supervisor_pid"] != pid {
		t.Fatalf("current execution changed across backend reconnect: before=%#v after=%#v", execution, after)
	}
	verifyLivenessBoundaries(t, ctx, runtime, sandbox, inspectionBridge)
}

func TestComposableToolBundlesRunInsideProductionContainerProfile(t *testing.T) {
	baseImage := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	codexImage := os.Getenv("PANDBOX_TEST_CODEX_IMAGE")
	gitLabCLIImage := os.Getenv("PANDBOX_TEST_GITLAB_CLI_IMAGE")
	if baseImage == "" || codexImage == "" || gitLabCLIImage == "" {
		t.Skip("PANDBOX_TEST_SANDBOX_IMAGE, PANDBOX_TEST_CODEX_IMAGE, and PANDBOX_TEST_GITLAB_CLI_IMAGE are required")
	}
	runtime, err := Open("docker-integration", slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	retained := &deletedFilesStore{}
	runtime.SetDeletedFilesRepository(retained)
	retainedfiles.Register(t, retained, runtime.installationID)
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sandbox, err := createProvisionedWorkspace(t, ctx, runtime, appRuntime.SandboxSpec{
		SessionID:    fmt.Sprintf("codex-sandbox-%d", time.Now().UnixNano()),
		Image:        baseImage,
		AgentRuntime: true,
		ToolBundles: []appRuntime.ToolBundle{
			{Name: "codex", Image: codexImage},
			{Name: "gitlab-cli", Image: gitLabCLIImage},
		},
		NestedSandbox: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		_ = runtime.Delete(cleanup, sandbox)
	})
	bridge := openAgentEventually(t, ctx, runtime, sandbox)
	sandbox.Role = appRuntime.RoleWorkspace
	sandbox.RuntimeIncarnation = bridge.Identity().Incarnation
	_ = bridge.Close()
	versions, err := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{
		Argv:       []string{"sh", "-ceu", "codex --version; glab --version"},
		WorkingDir: "/workspace/repo",
		Timeout:    30 * time.Second,
	})
	versionOutput := string(versions.Stdout) + string(versions.Stderr)
	if err != nil || versions.ExitCode != 0 || !strings.Contains(versionOutput, "codex-cli ") || !strings.Contains(versionOutput, "glab ") {
		t.Fatalf("composed tool versions = %+v, %v; stderr=%s", versions, err, versions.Stderr)
	}
	result, err := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{
		Argv:       []string{"codex", "sandbox", "/bin/true"},
		WorkingDir: "/workspace/repo",
		Timeout:    30 * time.Second,
	})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("Codex nested workspace sandbox = %+v, %v; stderr=%s", result, err, result.Stderr)
	}
}

func createProvisionedWorkspace(t *testing.T, ctx context.Context, runtime *Runtime, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	t.Helper()
	base, err := runtime.ResolveImage(ctx, spec.Image)
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	info, err := runtime.engine.(imagePlatformEngine).Info(ctx, client.InfoOptions{})
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	baseInspect, err := runtime.engine.ImageInspect(ctx, base)
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	spec.LocalImage = artifact.LocalImage{EngineID: info.Info.ID, ImageID: base, Platform: baseInspect.Os + "/" + baseInspect.Architecture}
	tools := append([]appRuntime.ToolBundle(nil), spec.ToolBundles...)
	for index := range tools {
		tools[index].Image, err = runtime.ResolveImage(ctx, tools[index].Image)
		if err != nil {
			return appRuntime.Sandbox{}, err
		}
		inspected, inspectErr := runtime.engine.ImageInspect(ctx, tools[index].Image)
		if inspectErr != nil {
			return appRuntime.Sandbox{}, inspectErr
		}
		tools[index].LocalImage = artifact.LocalImage{EngineID: info.Info.ID, ImageID: tools[index].Image, Platform: inspected.Os + "/" + inspected.Architecture}
	}
	spec.Image, spec.ToolBundles = base, nil
	operationID := "provision-" + spec.SessionID
	fingerprint := strings.Repeat("f", 64)
	created, err := runtime.EnsureWorkspace(ctx, appRuntime.WorkspaceSpec{SandboxSpec: spec, OperationID: operationID, SpecFingerprint: fingerprint})
	if err != nil || created.Outcome != appRuntime.OutcomeConfirmed {
		return created.Sandbox, errors.Join(err, fmt.Errorf("ensure workspace outcome %s: %s", created.Outcome, created.Reason))
	}
	workspace := created.Sandbox
	for index, tool := range tools {
		stepID := fmt.Sprintf("tool-%02d-%s", index+1, tool.Name)
		identity := appRuntime.OperationIdentity{SessionID: spec.SessionID, Role: "tool-installer", OperationID: operationID, StepID: stepID, SpecFingerprint: fingerprint, ImageID: tool.Image}
		installer, ensureErr := runtime.EnsureToolInstaller(ctx, appRuntime.ToolInstallerSpec{Workspace: workspace, Index: index, Bundle: tool, OperationID: operationID, StepID: stepID, SpecFingerprint: fingerprint})
		if ensureErr != nil || installer.Outcome != appRuntime.OutcomeConfirmed {
			return workspace, errors.Join(ensureErr, fmt.Errorf("ensure installer outcome %s: %s", installer.Outcome, installer.Reason))
		}
		for {
			observed, observeErr := runtime.ObserveToolInstaller(ctx, installer.Sandbox, identity)
			if observeErr != nil {
				return workspace, observeErr
			}
			if observed.Outcome != appRuntime.OutcomePending {
				if observed.Outcome != appRuntime.OutcomeConfirmed {
					return workspace, fmt.Errorf("observe installer outcome %s: %s", observed.Outcome, observed.Reason)
				}
				break
			}
			select {
			case <-ctx.Done():
				return workspace, ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		removed, removeErr := runtime.RemoveCompletedToolInstaller(ctx, installer.Sandbox, identity)
		if removeErr != nil || removed.Outcome != appRuntime.OutcomeConfirmed {
			return workspace, errors.Join(removeErr, fmt.Errorf("remove installer outcome %s: %s", removed.Outcome, removed.Reason))
		}
	}
	started, err := runtime.EnsureInitialWorkspaceStart(ctx, workspace, appRuntime.OperationIdentity{SessionID: spec.SessionID, Role: appRuntime.RoleWorkspace, OperationID: operationID, SpecFingerprint: fingerprint, ImageID: base})
	if err != nil || started.Outcome != appRuntime.OutcomeConfirmed {
		return workspace, errors.Join(err, fmt.Errorf("start workspace outcome %s: %s", started.Outcome, started.Reason))
	}
	return started.Sandbox, nil
}
