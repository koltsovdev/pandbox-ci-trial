package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	containertypes "github.com/moby/moby/api/types/container"
	imagetypes "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestAgentBridgeSendHonorsCancellation(t *testing.T) {
	left, right := net.Pipe()
	t.Cleanup(func() { _ = left.Close(); _ = right.Close() })
	bridge := &agentBridge{response: client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: left}}}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- bridge.Send(ctx, map[string]string{"type": "runtime.inspect"}) }()
	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Send remained blocked after context cancellation")
	}
}

func TestBridgeAdmissionRetainsUnknownProcessesAndRecoversOnlyAfterExit(t *testing.T) {
	engine := &failureEngine{execRunning: true}
	r := &Runtime{engine: engine, bridgeCounts: map[string]int{"container:control": 1}}
	released := 0
	r.retainBridgeSlot("uncertain-attach", "container", func() { released++; r.bridgeMu.Lock(); r.bridgeCounts["container:control"]--; r.bridgeMu.Unlock() })
	r.reconcileBridgeSlots(t.Context())
	if released != 0 {
		t.Fatal("running bridge released admission")
	}
	engine.execInspectErr = errors.New("lost inspection response")
	engine.execRunning = false
	r.reconcileBridgeSlots(t.Context())
	if released != 0 {
		t.Fatal("unknown inspection released admission")
	}
	engine.execInspectErr = nil
	r.reconcileBridgeSlots(t.Context())
	r.reconcileBridgeSlots(t.Context())
	if released != 1 || r.bridgeCounts["container:control"] != 0 {
		t.Fatal("confirmed bridge exit did not reconcile once", released)
	}
}

func TestControlBridgeAdmissionWaitsWithoutConsumingAnotherProcessSlot(t *testing.T) {
	r := &Runtime{}
	first, err := r.acquireBridgeSlot(t.Context(), "container:control", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	type result struct {
		release func()
		err     error
	}
	done := make(chan result, 1)
	go func() {
		release, err := r.acquireBridgeSlot(t.Context(), "container:control", 1, true)
		done <- result{release, err}
	}()
	until := time.Now().Add(time.Second)
	for {
		r.bridgeMu.Lock()
		waiting, active := r.bridgeWaiters["container:control"], r.bridgeCounts["container:control"]
		r.bridgeMu.Unlock()
		if waiting == 1 {
			if active != 1 {
				t.Fatal("queued caller consumed process capacity", active)
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("control caller did not enter bounded queue")
		}
		time.Sleep(time.Millisecond)
	}
	first()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		got.release()
		got.release()
	case <-time.After(time.Second):
		t.Fatal("released control capacity did not wake caller")
	}
	r.bridgeMu.Lock()
	defer r.bridgeMu.Unlock()
	if len(r.bridgeCounts) != 0 || len(r.bridgeWaiters) != 0 {
		t.Fatal("bridge ownership leaked", r.bridgeCounts, r.bridgeWaiters)
	}
}

func TestControlBridgeAdmissionBoundsQueueAndHonorsCancellation(t *testing.T) {
	r := &Runtime{bridgeCounts: map[string]int{"control": 2, "observation": 6}, bridgeWaiters: map[string]int{"control": 32}}
	if _, err := r.acquireBridgeSlot(t.Context(), "control", 2, true); err == nil {
		t.Fatal("unbounded control queue")
	}
	if _, err := r.acquireBridgeSlot(t.Context(), "observation", 6, false); err == nil {
		t.Fatal("observation stream consumed reserved control capacity")
	}
	delete(r.bridgeWaiters, "control")
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if _, err := r.acquireBridgeSlot(ctx, "control", 2, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("admission ignored caller deadline", err)
	}
	if r.bridgeCounts["control"] != 2 || len(r.bridgeWaiters) != 0 {
		t.Fatal("timeout released an existing bridge or leaked a waiter")
	}
}

func TestAgentBridgeSendCancellationDoesNotWaitForAnotherWriter(t *testing.T) {
	left, right := net.Pipe()
	t.Cleanup(func() { _ = left.Close(); _ = right.Close() })
	bridge := &agentBridge{response: client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: left}}}
	firstContext, cancelFirst := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- bridge.Send(firstContext, map[string]string{"type": "runtime.inspect"}) }()
	time.Sleep(25 * time.Millisecond)
	secondContext, cancelSecond := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() { second <- bridge.Send(secondContext, map[string]string{"type": "runtime.inspect"}) }()
	cancelSecond()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("second Send returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled Send remained blocked behind another writer")
	}
	cancelFirst()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first Send returned %v", err)
	}
}

func TestAgentBridgeSendDoesNotWaitBehindWriterAfterLeaseFence(t *testing.T) {
	fence := &delayedFenceContext{done: make(chan struct{})}
	runtime := &Runtime{mutationCtx: fence}
	bridge := &agentBridge{runtime: runtime, writeSlot: make(chan struct{}, 1)}
	bridge.writeOnce.Do(func() {})
	finished := make(chan error, 1)
	go func() { finished <- bridge.Send(context.Background(), map[string]string{"type": "runtime.inspect"}) }()
	fence.expire()
	select {
	case err := <-finished:
		if err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("Send returned %v, want fenced error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Send remained blocked behind a writer after lease expiry")
	}
}

func TestResourceSnapshotReportsDockerCapacityAndManagedSessions(t *testing.T) {
	now := time.Now().UTC()
	engine := &failureEngine{
		info: system.Info{NCPU: 4, MemTotal: 16 << 30},
		listed: []containertypes.Summary{
			{ID: "managed", State: containertypes.StateRunning, Labels: map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session-1"}},
			{ID: "other", State: containertypes.StateRunning},
		},
		startedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
		stats: map[string]containertypes.StatsResponse{
			"managed": resourceStats(300, 100, 2000, 1000, 1<<30),
			"other":   resourceStats(150, 100, 2000, 1000, 2<<30),
		},
	}
	snapshot, err := (&Runtime{engine: engine, installationID: "test-installation"}).ResourceSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.TotalCPUs != 4 || snapshot.TotalMemoryBytes != 16<<30 || snapshot.RunningContainersMemoryBytes != 3<<30 {
		t.Fatalf("capacity snapshot = %+v", snapshot)
	}
	if snapshot.RunningContainersCPUPercent != 25 || snapshot.RunningSessions != 1 || len(snapshot.Sessions) != 1 || snapshot.Sessions[0].CPUPercent != 80 || snapshot.Sessions[0].UptimeSecond < 3500 {
		t.Fatalf("usage snapshot = %+v", snapshot)
	}
}

func TestResolveImageReturnsImmutableDockerContentID(t *testing.T) {
	got, err := (&Runtime{engine: &failureEngine{}, installationID: "test-installation"}).ResolveImage(context.Background(), "pandbox-tool-codex:latest")
	if err != nil || got != "sha256:pandbox-tool-codex:latest" {
		t.Fatalf("ResolveImage = %q, %v", got, err)
	}
}

func TestInspectReadsCurrentRuntimeLabels(t *testing.T) {
	engine := &failureEngine{containerLabels: map[string]string{
		managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session", roleLabel: workspaceRole,
		runtimeProtocolLabel: appRuntime.AgentProtocolV1, runtimeContractLabel: appRuntime.CurrentContractDigest(),
	}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	sandbox, err := runtime.Inspect(context.Background(), "container")
	if err != nil {
		t.Fatal(err)
	}
	if sandbox.RuntimeProtocol != appRuntime.AgentProtocolV1 || sandbox.RuntimeContract != appRuntime.CurrentContractDigest() {
		t.Fatalf("runtime labels = protocol %q build %q", sandbox.RuntimeProtocol, sandbox.RuntimeContract)
	}
	engine.listed = []containertypes.Summary{{ID: "container", State: containertypes.StateRunning, Labels: engine.containerLabels}}
	listed, err := runtime.ListManaged(context.Background())
	if err != nil || len(listed) != 1 || listed[0].RuntimeProtocol != appRuntime.AgentProtocolV1 || listed[0].RuntimeContract != appRuntime.CurrentContractDigest() {
		t.Fatalf("runtime inventory = %+v, %v", listed, err)
	}
}

type indexedImageEngine struct{ failureEngine }

func (engine *indexedImageEngine) ImageInspect(_ context.Context, reference string, options ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if len(options) == 0 {
		return client.ImageInspectResult{InspectResponse: imagetypes.InspectResponse{ID: "sha256:index", Descriptor: &ocispec.Descriptor{MediaType: ocispec.MediaTypeImageIndex}}}, nil
	}
	return client.ImageInspectResult{InspectResponse: imagetypes.InspectResponse{
		ID: "sha256:runnable", Architecture: "amd64", Os: "linux",
		Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Labels: map[string]string{runtimeContractLabel: appRuntime.CurrentContractDigest()}}},
	}}, nil
}

func TestResolveImageSelectsRunnableDaemonPlatformFromOCIIndex(t *testing.T) {
	engine := &indexedImageEngine{failureEngine: failureEngine{info: system.Info{OSType: "linux", Architecture: "amd64"}}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	id, err := runtime.ResolveImage(context.Background(), "fixture:index")
	if err != nil || id != "sha256:runnable" {
		t.Fatalf("ResolveImage() = %q, %v", id, err)
	}
	if err := runtime.VerifyProcessRuntimeImage(context.Background(), "fixture:index"); err != nil {
		t.Fatalf("VerifyProcessRuntimeImage() rejected runnable index: %v", err)
	}
}

func TestPutFileRefusesMismatchedSandboxIdentity(t *testing.T) {
	engine := &failureEngine{containerLabels: map[string]string{
		managedLabel: "true", installationLabel: "test-installation", sessionLabel: "different-session", roleLabel: workspaceRole,
	}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	err := runtime.PutFile(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "expected-session", Role: appRuntime.RoleWorkspace}, "/home/sandbox/.codex/auth.json", []byte(`{"token":"secret"}`), 0o600)
	if err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("PutFile error = %v, want identity mismatch", err)
	}
	if engine.copyCalls != 0 {
		t.Fatalf("CopyToContainer calls = %d, want zero", engine.copyCalls)
	}
}

func TestRunReadOnlyRefusesMismatchedSandboxIdentity(t *testing.T) {
	engine := &failureEngine{containerLabels: map[string]string{
		managedLabel: "true", installationLabel: "test-installation", sessionLabel: "different-session", roleLabel: workspaceRole,
	}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	_, err := runtime.RunReadOnly(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "expected-session", Role: appRuntime.RoleWorkspace}, appRuntime.RunRequest{Argv: []string{"/usr/bin/timeout", "--signal=KILL", "1s", "/usr/local/bin/node", "-e"}, Timeout: 2 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("RunReadOnly error = %v, want identity mismatch", err)
	}
	if len(engine.execCreate.Cmd) != 0 {
		t.Fatalf("RunReadOnly started command after identity mismatch: %q", engine.execCreate.Cmd)
	}
}

func TestRunReadOnlyRequiresTrustedTimeoutWrapper(t *testing.T) {
	runtime := &Runtime{engine: &failureEngine{}, installationID: "test-installation"}
	_, err := runtime.RunReadOnly(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}, appRuntime.RunRequest{Argv: []string{"node", "-e", ""}})
	if err == nil || !strings.Contains(err.Error(), "bounded read-only command") {
		t.Fatalf("RunReadOnly error = %v", err)
	}
}

func TestRunReadOnlyRequiresOuterTimeoutAfterInnerTimeout(t *testing.T) {
	runtime := &Runtime{engine: &failureEngine{}, installationID: "test-installation"}
	_, err := runtime.RunReadOnly(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}, appRuntime.RunRequest{Argv: []string{"/usr/bin/timeout", "--signal=KILL", "7s", "/usr/local/bin/node", "-e"}, Timeout: 7 * time.Second})
	if err == nil || !strings.Contains(err.Error(), "nested timeouts") {
		t.Fatalf("RunReadOnly error = %v", err)
	}
}

func TestRunReadOnlyFailuresDoNotRestartContainer(t *testing.T) {
	request := appRuntime.RunRequest{Argv: []string{"/usr/bin/timeout", "--signal=KILL", "1s", "/usr/local/bin/node", "-e", "setTimeout(() => {}, 5000)"}, Timeout: 2 * time.Second}
	expected := appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}
	labels := map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session", roleLabel: workspaceRole}

	t.Run("attach loss", func(t *testing.T) {
		engine := &failureEngine{containerLabels: labels, attachErr: errors.New("attach disconnected"), execRunning: true}
		runtime := &Runtime{engine: engine, installationID: "test-installation"}
		if _, err := runtime.RunReadOnly(context.Background(), expected, request); err == nil || engine.restarts != 0 {
			t.Fatalf("RunReadOnly error=%v restarts=%d, want error without restart", err, engine.restarts)
		}
	})

	t.Run("stream break", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
		go func() {
			_, _ = serverConn.Write([]byte{9, 0, 0, 0, 0, 0, 0, 1, 'x'})
			_ = serverConn.Close()
		}()
		engine := &failureEngine{containerLabels: labels, attach: client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: clientConn, Reader: bufio.NewReader(clientConn)}}, execRunning: true}
		runtime := &Runtime{engine: engine, installationID: "test-installation"}
		if _, err := runtime.RunReadOnly(context.Background(), expected, request); err == nil || engine.restarts != 0 {
			t.Fatalf("RunReadOnly error=%v restarts=%d, want stream error without restart", err, engine.restarts)
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
		engine := &failureEngine{containerLabels: labels, attach: client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: clientConn, Reader: bufio.NewReader(clientConn)}}, execRunning: true}
		runtime := &Runtime{engine: engine, installationID: "test-installation"}
		ctx, cancel := context.WithCancel(context.Background())
		finished := make(chan error, 1)
		go func() {
			_, err := runtime.RunReadOnly(ctx, expected, request)
			finished <- err
		}()
		time.Sleep(10 * time.Millisecond)
		cancel()
		select {
		case err := <-finished:
			if !errors.Is(err, context.Canceled) || engine.restarts != 0 {
				t.Fatalf("RunReadOnly error=%v restarts=%d, want cancellation without restart", err, engine.restarts)
			}
		case <-time.After(time.Second):
			t.Fatal("RunReadOnly remained blocked after context cancellation")
		}
	})
}

func resourceStats(total, previous, systemTotal, systemPrevious, memory uint64) containertypes.StatsResponse {
	return containertypes.StatsResponse{
		CPUStats:    containertypes.CPUStats{CPUUsage: containertypes.CPUUsage{TotalUsage: total}, SystemUsage: systemTotal, OnlineCPUs: 4},
		PreCPUStats: containertypes.CPUStats{CPUUsage: containertypes.CPUUsage{TotalUsage: previous}, SystemUsage: systemPrevious},
		MemoryStats: containertypes.MemoryStats{Usage: memory},
	}
}

func TestBuildCreateOptionsEnforcesIsolationAndNaturalResourceSharing(t *testing.T) {
	options, err := buildCreateOptions(appRuntime.SandboxSpec{
		SessionID: "abc123", Image: "pandbox-sandbox:1.0.0",
	}, "test-installation")
	if err != nil {
		t.Fatal(err)
	}
	if options.Name != "pandbox-abc123" || options.Config.Labels[managedLabel] != "true" || options.Config.Labels[installationLabel] != "test-installation" || options.Config.Labels[sessionLabel] != "abc123" || options.Config.Labels[roleLabel] != workspaceRole {
		t.Fatalf("identity contract mismatch: %+v", options)
	}
	host := options.HostConfig
	if host.Init == nil || !*host.Init {
		t.Fatal("workspace containers must use Docker's init process")
	}
	if host.Privileged || string(host.NetworkMode) == "host" || !host.ReadonlyRootfs {
		t.Fatalf("unsafe host config: %+v", host)
	}
	if host.Memory != 0 || host.NanoCPUs != 0 || host.CPUShares != 1024 || host.PidsLimit == nil || *host.PidsLimit != -1 {
		t.Fatalf("natural resource policy missing: %+v", host.Resources)
	}
	if len(host.CapDrop) != 1 || host.CapDrop[0] != "ALL" || len(host.SecurityOpt) != 1 {
		t.Fatalf("sandbox hardening missing: %+v", host)
	}
	if _, ok := options.Config.Volumes["/opt/pandbox/tools"]; !ok || len(options.Config.Env) == 0 || !strings.HasPrefix(options.Config.Env[0], "PATH=/usr/local/sbin:/usr/local/bin:") {
		t.Fatalf("composable tools volume/path missing: %+v", options.Config)
	}
}

func TestRuntimeAppliesConsumerResourceLabelsWithoutOverridingIdentity(t *testing.T) {
	engine := &failureEngine{}
	runtime := &Runtime{
		engine:         engine,
		installationID: "test-installation",
		mutationCtx:    context.Background(),
		resourceLabels: map[string]string{
			"io.pandbox.resource.owner": "consumer-job",
			managedLabel:                "false",
		},
	}
	_, err := runtime.Create(context.Background(), appRuntime.SandboxSpec{
		SessionID: "login-resource-labels", Image: "base", Role: appRuntime.RoleLogin,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := engine.containerLabels["io.pandbox.resource.owner"]; got != "consumer-job" {
		t.Fatalf("consumer owner label = %q", got)
	}
	if got := engine.containerLabels[managedLabel]; got != "true" {
		t.Fatalf("resource labels overrode runtime identity: %q", got)
	}
}

func TestResourceLabelsFromEnvironment(t *testing.T) {
	t.Setenv(resourceLabelsEnvironment, `{"io.pandbox.resource.scope":"project","io.pandbox.resource.owner":"job"}`)
	labels, err := resourceLabelsFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if labels["io.pandbox.resource.scope"] != "project" || labels["io.pandbox.resource.owner"] != "job" {
		t.Fatalf("resource labels = %#v", labels)
	}

	t.Setenv(resourceLabelsEnvironment, `{"":"job"}`)
	if _, err := resourceLabelsFromEnvironment(); err == nil {
		t.Fatal("empty resource label key was accepted")
	}
}

func TestBuildCreateOptionsPackagesPersistentAgentBehindPrivateVolume(t *testing.T) {
	options, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "agent-session", Image: "base", AgentRuntime: true, AgentEnvironment: []string{"PANDBOX_RUNTIME_MAX_EXECUTIONS=7"}}, "test-installation")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(options.Config.Cmd, []string{trustedNode, "/opt/pandbox/runtime/agent.mjs"}) {
		t.Fatalf("agent command = %q", options.Config.Cmd)
	}
	if options.Config.User != "root" {
		t.Fatalf("trusted agent user = %q, want root", options.Config.User)
	}
	if options.HostConfig.Privileged || options.HostConfig.CgroupnsMode != containertypes.CgroupnsModePrivate || !contains(options.HostConfig.SecurityOpt, "writable-cgroups=true") {
		t.Fatalf("bounded cgroup delegation is not configured: %+v", options.HostConfig)
	}
	if options.HostConfig.Init == nil || !*options.HostConfig.Init {
		t.Fatal("persistent runtime containers must use Docker's init process")
	}
	if len(options.HostConfig.CapDrop) != 1 || options.HostConfig.CapDrop[0] != "ALL" {
		t.Fatalf("agent must not gain ambient capabilities: %+v", options.HostConfig.CapDrop)
	}
	if !reflect.DeepEqual(options.HostConfig.CapAdd, []string{"SETUID", "SETGID"}) {
		t.Fatalf("trusted agent must receive only payload credential-drop capabilities: %+v", options.HostConfig.CapAdd)
	}
	if options.Config.Labels[runtimeProtocolLabel] != appRuntime.AgentProtocolV1 || options.Config.Labels[runtimeContractLabel] != appRuntime.CurrentContractDigest() {
		t.Fatalf("runtime labels = %#v", options.Config.Labels)
	}
	if _, exists := options.Config.Volumes["/var/lib/pandbox-runtime"]; !exists {
		t.Fatal("private runtime state volume is missing")
	}
	if !contains(options.Config.Env, "PANDBOX_RUNTIME_MAX_EXECUTIONS=7") {
		t.Fatalf("runtime limit was not injected: %q", options.Config.Env)
	}
	for _, port := range options.Config.ExposedPorts {
		t.Fatalf("runtime must not publish a port, found %s", port)
	}
}

func TestBuildCreateOptionsSharesOnlyReadOnlyCodexProjectionWithWorkloads(t *testing.T) {
	consumer, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "consumer", Image: "base", AgentRuntime: true, CodexAuthProjection: true}, "installation")
	if err != nil {
		t.Fatal(err)
	}
	if len(consumer.HostConfig.Mounts) != 1 || consumer.HostConfig.Mounts[0].Source != "pandbox-installation-codex-auth" || !consumer.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("consumer projection mount = %+v", consumer.HostConfig.Mounts)
	}
	if !contains(consumer.Config.Env, "PANDBOX_RUNTIME_CODEX_AUTH_PROJECTION=/var/lib/pandbox-auth-projection/auth.json") {
		t.Fatalf("consumer environment = %q", consumer.Config.Env)
	}
	if consumer.HostConfig.RestartPolicy.Name != containertypes.RestartPolicyDisabled {
		t.Fatalf("consumer restart policy = %q", consumer.HostConfig.RestartPolicy.Name)
	}

	owner, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "owner", Image: "base", Role: appRuntime.RoleLogin, AgentRuntime: true, CodexAuthProjection: true, CodexAuthOwner: true}, "installation")
	if err != nil {
		t.Fatal(err)
	}
	if len(owner.HostConfig.Mounts) != 1 || owner.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("owner projection mount = %+v", owner.HostConfig.Mounts)
	}
	if !contains(owner.Config.Env, "PANDBOX_RUNTIME_CODEX_AUTH_OWNER=1") || owner.HostConfig.RestartPolicy.Name != containertypes.RestartPolicyUnlessStopped {
		t.Fatalf("owner lifecycle options = env %q restart %q", owner.Config.Env, owner.HostConfig.RestartPolicy.Name)
	}
	if !reflect.DeepEqual(owner.HostConfig.CapAdd, []string{"KILL", "SETUID", "SETGID"}) {
		t.Fatalf("auth owner must be able to terminate its UID 1000 app-server: %+v", owner.HostConfig.CapAdd)
	}
}

func TestClearCodexAuthProjectionUsesOwnedIsolatedHelper(t *testing.T) {
	engine := &failureEngine{removeMakesMissing: true}
	runtime := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: context.Background()}
	if err := runtime.ClearCodexAuthProjection(context.Background(), "sha256:base", "generation-1"); err != nil {
		t.Fatal(err)
	}
	options := engine.containerOptions
	if options.Config == nil || options.HostConfig == nil || options.Config.Image != "sha256:base" || options.Config.User != "root" {
		t.Fatalf("cleanup container options = %+v", options)
	}
	if string(options.HostConfig.NetworkMode) != "none" || !options.HostConfig.ReadonlyRootfs || !reflect.DeepEqual(options.HostConfig.CapDrop, []string{"ALL"}) {
		t.Fatalf("cleanup isolation = %+v", options.HostConfig)
	}
	if len(options.HostConfig.Mounts) != 1 || options.HostConfig.Mounts[0].Source != "pandbox-test-installation-codex-auth" || options.HostConfig.Mounts[0].ReadOnly {
		t.Fatalf("cleanup projection mount = %+v", options.HostConfig.Mounts)
	}
	if !reflect.DeepEqual(engine.containerEvents, []string{"start", "wait", "remove"}) {
		t.Fatalf("cleanup lifecycle = %q", engine.containerEvents)
	}
	if !slices.Contains(options.Config.Cmd, "generation-1") {
		t.Fatalf("cleanup command is not fenced by generation: %q", options.Config.Cmd)
	}
	if len(options.Config.Cmd) < 7 || options.Config.Cmd[0] != "flock" || options.Config.Cmd[2] != "/projection/.pandbox-auth-projection.lock" || options.Config.Cmd[3] != trustedNode || options.Config.Cmd[4] != "-e" {
		t.Fatalf("cleanup does not share the projection publication lock: %q", options.Config.Cmd)
	}
	cleanupScript := options.Config.Cmd[5]
	if !strings.Contains(cleanupScript, "'/generations/' + generation") {
		t.Fatalf("cleanup is not scoped to its generation: %q", cleanupScript)
	}
	if !strings.Contains(cleanupScript, "status.generation !== generation") || !strings.Contains(cleanupScript, "statusInfo.isSymbolicLink()") {
		t.Fatalf("legacy cleanup is not fenced from replacement symlinks: %q", cleanupScript)
	}
}

func TestProcessRuntimeImageRequiresCurrentContractLabel(t *testing.T) {
	engine := &failureEngine{imageLabels: map[string]string{runtimeContractLabel: appRuntime.CurrentContractDigest()}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	if err := runtime.VerifyProcessRuntimeImage(context.Background(), "sha256:current"); err != nil {
		t.Fatal(err)
	}
	engine.imageLabels = map[string]string{"io.pandbox.runtime.build": "9"}
	if err := runtime.VerifyProcessRuntimeImage(context.Background(), "current"); !errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
		t.Fatalf("obsolete build-only image accepted: %v", err)
	}
	engine.imageLabels[runtimeContractLabel] = "4"
	if err := runtime.VerifyProcessRuntimeImage(context.Background(), "sha256:obsolete"); !errors.Is(err, appRuntime.ErrRuntimeUpgradeRequired) {
		t.Fatalf("obsolete image verification error = %v", err)
	}
}

func TestConfigureAgentRuntimeValidatesAndStoresLimits(t *testing.T) {
	runtime := &Runtime{}
	if err := runtime.ConfigureAgentRuntime(appRuntime.AgentRuntimeConfig{MaxExecutions: 4}); err == nil {
		t.Fatal("ConfigureAgentRuntime() accepted missing bounded limits")
	}
	overLimit := appRuntime.AgentRuntimeConfig{MaxExecutions: 1025, MaxTerminals: 8, ScrollbackLines: 100, ClientQueueBytes: 200, WorkQueueBytes: 500, WorkQueueItems: 6, LiveBacklogBytes: 700, ParserReplayBytes: 800}
	if err := runtime.ConfigureAgentRuntime(overLimit); err == nil {
		t.Fatal("ConfigureAgentRuntime() accepted an execution limit above the agent maximum")
	}
	config := appRuntime.AgentRuntimeConfig{MaxExecutions: 7, MaxTerminals: 8, ScrollbackLines: 100, ClientQueueBytes: 200, WorkQueueBytes: 500, WorkQueueItems: 6, LiveBacklogBytes: 700, ParserReplayBytes: 800}
	if err := runtime.ConfigureAgentRuntime(config); err != nil {
		t.Fatalf("ConfigureAgentRuntime() error = %v", err)
	}
	if !contains(runtime.agentEnvironment, "PANDBOX_RUNTIME_MAX_EXECUTIONS=7") || !contains(runtime.agentEnvironment, "PANDBOX_RUNTIME_SCROLLBACK_LINES=100") {
		t.Fatalf("runtime environment = %q", runtime.agentEnvironment)
	}
}

func contains(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func TestOpenAgentRejectsUnsupportedRuntimeBeforeStartingBridge(t *testing.T) {
	for _, test := range []struct {
		name     string
		protocol string
		build    string
	}{
		{name: "protocol", protocol: "pandbox.runtime.v0", build: appRuntime.CurrentContractDigest()},
		{name: "build", protocol: appRuntime.AgentProtocolV1, build: "unsupported"},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := &failureEngine{containerLabels: map[string]string{
				managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session", roleLabel: workspaceRole,
				runtimeProtocolLabel: test.protocol, runtimeContractLabel: test.build,
			}}
			runtime := &Runtime{engine: engine, installationID: "test-installation"}
			_, err := runtime.OpenAgent(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace})
			if err == nil || len(engine.execCreate.Cmd) != 0 {
				t.Fatalf("OpenAgent error=%v bridge command=%q", err, engine.execCreate.Cmd)
			}
		})
	}
}

type stoppedAgentEngine struct {
	failureEngine
	attempted bool
}

func (e *stoppedAgentEngine) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	e.attempted = true
	return client.ExecCreateResult{}, errors.New("container is not running")
}

func TestOpenAgentClassifiesStoppedContainerBeforeStartingBridge(t *testing.T) {
	running := false
	engine := &stoppedAgentEngine{failureEngine: failureEngine{
		containerRunning: &running,
		startedAt:        "2026-09-07T10:00:00Z",
		containerLabels:  agentWorkspaceLabels("session"),
	}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}

	_, err := runtime.OpenAgent(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace})
	if !errors.Is(err, appRuntime.ErrSandboxContainerStopped) {
		t.Fatalf("OpenAgent error=%v, want ErrSandboxContainerStopped", err)
	}
	if engine.attempted {
		t.Fatal("OpenAgent attempted to create a bridge in a stopped container")
	}
}

type stopDuringAgentBridgeEngine struct {
	failureEngine
	running *bool
}

func (e *stopDuringAgentBridgeEngine) ExecCreate(context.Context, string, client.ExecCreateOptions) (client.ExecCreateResult, error) {
	*e.running = false
	return client.ExecCreateResult{}, errors.New("container stopped during bridge creation")
}

func TestOpenAgentClassifiesContainerStoppedDuringBridgeCreation(t *testing.T) {
	running := true
	engine := &stopDuringAgentBridgeEngine{
		failureEngine: failureEngine{
			containerRunning: &running,
			startedAt:        "2026-09-07T10:00:00Z",
			containerLabels:  agentWorkspaceLabels("session"),
		},
		running: &running,
	}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}

	_, err := runtime.OpenAgent(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace})
	if !errors.Is(err, appRuntime.ErrSandboxContainerStopped) {
		t.Fatalf("OpenAgent error=%v, want ErrSandboxContainerStopped", err)
	}
}

func agentWorkspaceLabels(sessionID string) map[string]string {
	return map[string]string{
		managedLabel:         "true",
		installationLabel:    "test-installation",
		sessionLabel:         sessionID,
		roleLabel:            workspaceRole,
		runtimeProtocolLabel: appRuntime.AgentProtocolV1,
		runtimeContractLabel: appRuntime.CurrentContractDigest(),
	}
}

func TestBuildToolInstallerOptionsIsOfflineAndUsesWorkspaceToolsVolume(t *testing.T) {
	options := buildToolInstallerOptions("session", "workspace", 1, appRuntime.ToolBundle{Name: "gitlab-cli", Image: "glab:1"}, "test-installation")
	if options.Name != "pandbox-session-tool-02-gitlab-cli" || options.Config.Image != "glab:1" || options.Config.User != "sandbox" {
		t.Fatalf("tool installer identity = %+v", options)
	}
	host := options.HostConfig
	if string(host.NetworkMode) != "none" || host.AutoRemove || !host.ReadonlyRootfs || !reflect.DeepEqual(host.VolumesFrom, []string{"workspace:rw"}) || !reflect.DeepEqual(host.CapDrop, []string{"ALL"}) || options.Config.Labels[roleLabel] != toolInstallerRole {
		t.Fatalf("tool installer isolation = %+v", host)
	}
	wantCommand := []string{"/bin/sh", "-ceu", "cp -R /bundle/. /opt/pandbox/tools/"}
	if !reflect.DeepEqual(options.Config.Cmd, wantCommand) {
		t.Fatalf("tool installer command = %q", options.Config.Cmd)
	}
}

func TestListManagedExcludesToolInstallers(t *testing.T) {
	engine := &failureEngine{listed: []containertypes.Summary{
		{ID: "workspace", State: containertypes.StateRunning, Labels: map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session", roleLabel: workspaceRole}},
		{ID: "installer", State: containertypes.StateRunning, Labels: map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session", roleLabel: toolInstallerRole}},
		{ID: "login", State: containertypes.StateRunning, Labels: map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "login-flow", roleLabel: loginRole}},
		{ID: "foreign", State: containertypes.StateRunning, Labels: map[string]string{managedLabel: "true", installationLabel: "another-installation", sessionLabel: "foreign"}},
		{ID: "unscoped", State: containertypes.StateRunning, Labels: map[string]string{managedLabel: "true", sessionLabel: "unscoped"}},
	}}
	got, err := (&Runtime{engine: engine, installationID: "test-installation"}).ListManaged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].ContainerID != "workspace" || got[1].ContainerID != "installer" || got[1].Role != toolInstallerRole || got[2].ContainerID != "login" || got[2].Role != loginRole {
		t.Fatalf("managed = %+v", got)
	}
}

func TestBuildCreateOptionsMarksTemporaryLoginSandbox(t *testing.T) {
	options, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "login-flow", Image: "base", Role: appRuntime.RoleLogin}, "test-installation")
	if err != nil {
		t.Fatal(err)
	}
	if options.Config.Labels[roleLabel] != loginRole {
		t.Fatalf("role = %q", options.Config.Labels[roleLabel])
	}
}

func TestToolInstallerStartsBeforeWaitingForNotRunning(t *testing.T) {
	engine := &failureEngine{}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	if err := runtime.installToolBundle(context.Background(), "session", "workspace", 0, appRuntime.ToolBundle{Name: "codex", Image: "codex:1"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(engine.containerEvents, []string{"start", "wait", "remove"}) {
		t.Fatalf("container events = %v, want start before wait", engine.containerEvents)
	}
}

func TestBuildCreateOptionsScopesNestedSandboxPrivileges(t *testing.T) {
	options, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "codex", Image: "pandbox-sandbox-base:1", NestedSandbox: true}, "test-installation")
	if err != nil {
		t.Fatal(err)
	}
	host := options.HostConfig
	wantCaps := []string{"SYS_ADMIN", "SYS_CHROOT", "SETUID", "SETGID", "SYS_PTRACE", "NET_ADMIN", "NET_RAW"}
	wantSecurity := []string{"seccomp=unconfined", "apparmor=unconfined"}
	if !reflect.DeepEqual(host.CapAdd, wantCaps) || !reflect.DeepEqual(host.SecurityOpt, wantSecurity) || host.Privileged || !host.ReadonlyRootfs {
		t.Fatalf("nested sandbox profile = %+v", host)
	}
}

func TestCreatePreservesLoginContainerAfterStartFailure(t *testing.T) {
	engine := &failureEngine{startErr: errors.New("daemon response lost")}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	sandbox, err := runtime.Create(context.Background(), appRuntime.SandboxSpec{SessionID: "session", Image: "base", Role: appRuntime.RoleLogin})
	if err == nil || sandbox.ContainerID != "container" || sandbox.SessionID != "session" || sandbox.Role != appRuntime.RoleLogin {
		t.Fatalf("Create() sandbox=%+v error=%v", sandbox, err)
	}
	if slices.Contains(engine.containerEvents, "remove") {
		t.Fatalf("ambiguous workspace was removed: %v", engine.containerEvents)
	}
}

func TestCreateChecksFenceAgainBeforeStartingLoginContainer(t *testing.T) {
	fence := &delayedFenceContext{done: make(chan struct{})}
	engine := &failureEngine{afterCreate: fence.expire}
	runtime := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: fence}
	sandbox, err := runtime.Create(context.Background(), appRuntime.SandboxSpec{SessionID: "session", Image: "base", Role: appRuntime.RoleLogin})
	if err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("Create() sandbox=%+v error=%v, want fenced failure", sandbox, err)
	}
	if engine.createCalls != 1 || slices.Contains(engine.containerEvents, "start") {
		t.Fatalf("post-expiry Docker mutations: creates=%d events=%v", engine.createCalls, engine.containerEvents)
	}
}

func TestCreateRejectsWorkspaceLifecycleBypass(t *testing.T) {
	engine := &failureEngine{}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	if _, err := runtime.Create(context.Background(), appRuntime.SandboxSpec{SessionID: "session", Image: "base"}); err == nil || !strings.Contains(err.Error(), "workspace lifecycle") {
		t.Fatalf("Create workspace bypass error = %v", err)
	}
	if engine.createCalls != 0 {
		t.Fatalf("workspace bypass reached Docker create %d times", engine.createCalls)
	}
}

func TestCreateDoesNotSearchAndDeleteAfterAmbiguousCreateError(t *testing.T) {
	engine := &failureEngine{createErr: errors.New("response lost")}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	if sandbox, err := runtime.Create(context.Background(), appRuntime.SandboxSpec{SessionID: "session", Image: "base", Role: appRuntime.RoleLogin}); err == nil || sandbox.ContainerID != "" {
		t.Fatalf("Create() sandbox=%+v error=%v", sandbox, err)
	}
	if engine.listCalls != 0 || slices.Contains(engine.containerEvents, "remove") {
		t.Fatalf("ambiguous create triggered destructive discovery: lists=%d events=%v", engine.listCalls, engine.containerEvents)
	}
}

func TestDeleteTreatsConcurrentContainerRemovalAsSuccess(t *testing.T) {
	runtime := &Runtime{engine: &failureEngine{removeErr: errdefs.ErrNotFound}, installationID: "test-installation"}
	if err := runtime.Delete(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}); err != nil {
		t.Fatalf("Delete after concurrent removal: %v", err)
	}
}

func TestDeleteChecksFenceAgainAfterIdentityInspection(t *testing.T) {
	fence := &delayedFenceContext{done: make(chan struct{})}
	engine := &failureEngine{afterInspect: fence.expire}
	runtime := &Runtime{engine: engine, installationID: "test-installation", mutationCtx: fence}
	err := runtime.Delete(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace})
	if err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("Delete() error=%v, want fenced failure", err)
	}
	if slices.Contains(engine.containerEvents, "remove") {
		t.Fatalf("post-expiry Docker deletion occurred: %v", engine.containerEvents)
	}
}

func TestDeleteRefusesContainerFromAnotherInstallation(t *testing.T) {
	engine := &failureEngine{containerLabels: map[string]string{
		managedLabel: "true", installationLabel: "different-installation", sessionLabel: "session",
	}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	if err := runtime.Delete(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace}); err == nil || !strings.Contains(err.Error(), "different Pandbox installation") {
		t.Fatalf("Delete foreign container error = %v", err)
	}
	if slices.Contains(engine.containerEvents, "remove") {
		t.Fatalf("foreign container was removed: %v", engine.containerEvents)
	}
}

func TestDeleteRefusesDifferentSessionInSameInstallation(t *testing.T) {
	engine := &failureEngine{containerLabels: map[string]string{
		managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session-b", roleLabel: workspaceRole,
	}}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	err := runtime.Delete(context.Background(), appRuntime.Sandbox{ContainerID: "container", SessionID: "session-a", Role: appRuntime.RoleWorkspace})
	if err == nil || !strings.Contains(err.Error(), "identity mismatch") {
		t.Fatalf("Delete mismatched session error = %v", err)
	}
	if slices.Contains(engine.containerEvents, "remove") {
		t.Fatalf("mismatched container was removed: %v", engine.containerEvents)
	}
}

func TestRunStreamTerminatesExecWhenAttachResultIsUncertain(t *testing.T) {
	engine := &failureEngine{attachErr: errors.New("attach disconnected"), execRunning: true}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	_, err := runtime.RunStream(context.Background(), appRuntime.RunRequest{ContainerID: "container", Argv: []string{"codex"}}, io.Discard, io.Discard)
	if err == nil || errors.Is(err, appRuntime.ErrTerminationUnconfirmed) || engine.restarts != 1 {
		t.Fatalf("RunStream error=%v restarts=%d", err, engine.restarts)
	}
}

func TestRunStreamTerminatesExecAfterUnexpectedStreamReadFailure(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	go func() {
		_, _ = serverConn.Write([]byte{9, 0, 0, 0, 0, 0, 0, 1, 'x'})
		_ = serverConn.Close()
	}()
	engine := &failureEngine{attach: client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: clientConn, Reader: bufio.NewReader(clientConn)}}, execRunning: true}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	_, err := runtime.RunStream(context.Background(), appRuntime.RunRequest{ContainerID: "container", Argv: []string{"codex"}}, io.Discard, io.Discard)
	if err == nil || errors.Is(err, appRuntime.ErrTerminationUnconfirmed) || engine.restarts != 1 {
		t.Fatalf("RunStream error=%v restarts=%d", err, engine.restarts)
	}
}

func TestRunStreamTerminatesExecWhenCleanStreamEndsWhileExecIsRunning(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	_ = serverConn.Close()
	engine := &failureEngine{
		attach:      client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: clientConn, Reader: bufio.NewReader(clientConn)}},
		execRunning: true,
	}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	_, err := runtime.RunStream(context.Background(), appRuntime.RunRequest{ContainerID: "container", Argv: []string{"codex"}}, io.Discard, io.Discard)
	if err == nil || errors.Is(err, appRuntime.ErrTerminationUnconfirmed) || engine.restarts != 1 {
		t.Fatalf("RunStream error=%v restarts=%d, want confirmed restart after premature EOF", err, engine.restarts)
	}
}

func TestRunStreamMarksFinalInspectFailureAsUnconfirmed(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	_ = serverConn.Close()
	engine := &failureEngine{
		attach:         client.ExecAttachResult{HijackedResponse: client.HijackedResponse{Conn: clientConn, Reader: bufio.NewReader(clientConn)}},
		execInspectErr: errors.New("inspect disconnected"),
	}
	runtime := &Runtime{engine: engine, installationID: "test-installation"}
	_, err := runtime.RunStream(context.Background(), appRuntime.RunRequest{ContainerID: "container", Argv: []string{"codex"}}, io.Discard, io.Discard)
	if !errors.Is(err, appRuntime.ErrTerminationUnconfirmed) {
		t.Fatalf("RunStream error=%v, want ErrTerminationUnconfirmed", err)
	}
}

func TestRunStreamMarksUnconfirmedTermination(t *testing.T) {
	for _, test := range []struct {
		name   string
		engine *failureEngine
	}{
		{name: "restart failure", engine: &failureEngine{attachErr: errors.New("attach disconnected"), execRunning: true, restartErr: errors.New("restart failed")}},
		{name: "inspect failure", engine: &failureEngine{attachErr: errors.New("attach disconnected"), execInspectErr: errors.New("inspect failed")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &Runtime{engine: test.engine, installationID: "test-installation"}
			_, err := runtime.RunStream(context.Background(), appRuntime.RunRequest{ContainerID: "container", Argv: []string{"codex"}}, io.Discard, io.Discard)
			if !errors.Is(err, appRuntime.ErrTerminationUnconfirmed) {
				t.Fatalf("RunStream error=%v, want ErrTerminationUnconfirmed", err)
			}
		})
	}
}

func TestScopedFileTarget(t *testing.T) {
	for _, test := range []struct {
		name, filename, root, relative string
		valid                          bool
	}{
		{name: "workspace", filename: "/workspace/attachments/result.txt", root: "/workspace", relative: "attachments/result.txt", valid: true},
		{name: "home", filename: "/home/sandbox/.codex/auth.json", root: "/home/sandbox", relative: ".codex/auth.json", valid: true},
		{name: "private runtime", filename: "/var/lib/pandbox-runtime/runtime.json"},
		{name: "traversal", filename: "/workspace/attachments/../../var/lib/pandbox-runtime/runtime.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, relative, err := scopedFileTarget(test.filename)
			if test.valid && (err != nil || root != test.root || relative != test.relative) {
				t.Fatalf("scopedFileTarget()=(%q,%q,%v)", root, relative, err)
			}
			if !test.valid && err == nil {
				t.Fatalf("scopedFileTarget accepted %q", test.filename)
			}
		})
	}
}

type failureEngine struct {
	createErr           error
	startErr            error
	listCalls           int
	attach              client.ExecAttachResult
	attachErr           error
	execRunning         bool
	execInspectErr      error
	restartErr          error
	removeOptions       client.ContainerRemoveOptions
	removeErr           error
	restarts            int
	info                system.Info
	listed              []containertypes.Summary
	stats               map[string]containertypes.StatsResponse
	startedAt           string
	execCreate          client.ExecCreateOptions
	containerEvents     []string
	containerLabels     map[string]string
	containerImage      string
	containerOptions    client.ContainerCreateOptions
	containerRunning    *bool
	containerExitCode   int
	removeMakesMissing  bool
	removed             bool
	startSetsRunning    bool
	containerInspectErr error
	copyCalls           int
	createCalls         int
	afterCreate         func()
	afterInspect        func()
	copyFrom            client.CopyFromContainerResult
	copyFromErr         error
	imageLabels         map[string]string
}

func (engine *failureEngine) ImageInspect(_ context.Context, image string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{InspectResponse: imagetypes.InspectResponse{ID: testInspectedImageID(image), Os: "linux", Architecture: "amd64", Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Labels: engine.imageLabels}}}}, nil
}

func (engine *failureEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	engine.createCalls++
	engine.containerOptions = options
	if options.Config != nil {
		engine.containerLabels = options.Config.Labels
		engine.containerImage = options.Config.Image
	}
	if engine.afterCreate != nil {
		engine.afterCreate()
	}
	return client.ContainerCreateResult{ID: "container"}, engine.createErr
}
func (engine *failureEngine) ContainerStart(context.Context, string, client.ContainerStartOptions) (client.ContainerStartResult, error) {
	engine.containerEvents = append(engine.containerEvents, "start")
	if engine.startSetsRunning && engine.containerRunning != nil {
		*engine.containerRunning = true
		engine.startedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return client.ContainerStartResult{}, engine.startErr
}
func (engine *failureEngine) ContainerWait(context.Context, string, client.ContainerWaitOptions) client.ContainerWaitResult {
	engine.containerEvents = append(engine.containerEvents, "wait")
	result := make(chan containertypes.WaitResponse, 1)
	errors := make(chan error, 1)
	result <- containertypes.WaitResponse{StatusCode: 0}
	return client.ContainerWaitResult{Result: result, Error: errors}
}
func (engine *failureEngine) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if engine.removed {
		return client.ContainerInspectResult{}, errdefs.ErrNotFound
	}
	if engine.containerInspectErr != nil {
		return client.ContainerInspectResult{}, engine.containerInspectErr
	}
	labels := engine.containerLabels
	if labels == nil {
		labels = map[string]string{managedLabel: "true", installationLabel: "test-installation", sessionLabel: "session"}
	}
	if engine.afterInspect != nil {
		engine.afterInspect()
	}
	running := true
	if engine.containerRunning != nil {
		running = *engine.containerRunning
	}
	return client.ContainerInspectResult{Container: containertypes.InspectResponse{ID: "container", Image: engine.containerImage, Config: &containertypes.Config{Labels: labels}, State: &containertypes.State{Running: running, ExitCode: engine.containerExitCode, StartedAt: engine.startedAt}}}, nil
}
func (engine *failureEngine) ContainerLogs(context.Context, string, client.ContainerLogsOptions) (client.ContainerLogsResult, error) {
	return io.NopCloser(bytes.NewReader(nil)), nil
}
func (engine *failureEngine) ContainerRemove(_ context.Context, _ string, options client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	engine.removeOptions = options
	engine.containerEvents = append(engine.containerEvents, "remove")
	if engine.removeErr == nil && engine.removeMakesMissing {
		engine.removed = true
	}
	return client.ContainerRemoveResult{}, engine.removeErr
}
func (engine *failureEngine) ContainerRestart(context.Context, string, client.ContainerRestartOptions) (client.ContainerRestartResult, error) {
	engine.restarts++
	if engine.restartErr == nil {
		engine.execRunning = false
	}
	return client.ContainerRestartResult{}, engine.restartErr
}
func (engine *failureEngine) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	engine.listCalls++
	return client.ContainerListResult{Items: engine.listed}, nil
}
func (engine *failureEngine) CopyToContainer(context.Context, string, client.CopyToContainerOptions) (client.CopyToContainerResult, error) {
	engine.copyCalls++
	return client.CopyToContainerResult{}, nil
}
func (engine *failureEngine) CopyFromContainer(context.Context, string, client.CopyFromContainerOptions) (client.CopyFromContainerResult, error) {
	return engine.copyFrom, engine.copyFromErr
}
func (engine *failureEngine) ExecCreate(_ context.Context, _ string, options client.ExecCreateOptions) (client.ExecCreateResult, error) {
	engine.execCreate = options
	return client.ExecCreateResult{ID: "exec"}, nil
}
func (engine *failureEngine) ExecAttach(context.Context, string, client.ExecAttachOptions) (client.ExecAttachResult, error) {
	return engine.attach, engine.attachErr
}
func (engine *failureEngine) ExecInspect(context.Context, string, client.ExecInspectOptions) (client.ExecInspectResult, error) {
	return client.ExecInspectResult{ID: "exec", ContainerID: "container", Running: engine.execRunning}, engine.execInspectErr
}
func (*failureEngine) ExecResize(context.Context, string, client.ExecResizeOptions) (client.ExecResizeResult, error) {
	return client.ExecResizeResult{}, nil
}
func (*failureEngine) Ping(context.Context, client.PingOptions) (client.PingResult, error) {
	return client.PingResult{}, nil
}
func (engine *failureEngine) Info(context.Context, client.InfoOptions) (client.SystemInfoResult, error) {
	info := engine.info
	if info.ID == "" {
		info.ID = "test-engine"
	}
	if info.OSType == "" {
		info.OSType = "linux"
	}
	if info.Architecture == "" {
		info.Architecture = "amd64"
	}
	return client.SystemInfoResult{Info: info}, nil
}
func (engine *failureEngine) ContainerStats(_ context.Context, id string, _ client.ContainerStatsOptions) (client.ContainerStatsResult, error) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(engine.stats[id]); err != nil {
		return client.ContainerStatsResult{}, err
	}
	return client.ContainerStatsResult{Body: io.NopCloser(&body)}, nil
}
func (*failureEngine) Close() error { return nil }

// delayedFenceContext is the source lease context. Tests deliberately pass a
// still-live child operation context to model delayed cancellation propagation.
type delayedFenceContext struct {
	expired atomic.Bool
	done    chan struct{}
}

func (*delayedFenceContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *delayedFenceContext) Done() <-chan struct{}     { return c.done }
func (c *delayedFenceContext) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return nil
}
func (*delayedFenceContext) Value(any) any { return nil }
func (c *delayedFenceContext) expire() {
	if c.expired.CompareAndSwap(false, true) {
		close(c.done)
	}
}

func testInspectedImageID(value string) string {
	if strings.HasPrefix(value, "sha256:") && len(value) == 71 {
		return value
	}
	return "sha256:" + value
}

// Exercise the real SDK serialization boundary, not just the options object.
func TestSandboxUnlimitedPIDPolicyReachesDockerCreate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/containers/create") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		var body struct {
			HostConfig struct {
				PidsLimit *int64
				Memory    int64
				NanoCPUs  int64 `json:"NanoCpus"`
				CPUShares int64 `json:"CpuShares"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if body.HostConfig.PidsLimit == nil || *body.HostConfig.PidsLimit != -1 || body.HostConfig.Memory != 0 || body.HostConfig.NanoCPUs != 0 || body.HostConfig.CPUShares != 1024 {
			t.Errorf("wrong wire resource policy: %+v", body.HostConfig)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"Id":"created","Warnings":[]}`)
	}))
	defer server.Close()
	cli, err := client.New(client.WithHost(server.URL), client.WithAPIVersion("1.52"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	options, err := buildCreateOptions(appRuntime.SandboxSpec{SessionID: "wire", Image: "base", AgentRuntime: true}, "installation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerCreate(t.Context(), options); err != nil {
		t.Fatal(err)
	}
}
