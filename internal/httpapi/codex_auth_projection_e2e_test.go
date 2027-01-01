//go:build e2e

package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/provisioning"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/tools"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
	"github.com/moby/moby/client"
)

func TestProductionCodexOwnerRotatesReadOnlyProjectionAcrossTwoSandboxes(t *testing.T) {
	baseImage, codexImage := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE"), os.Getenv("PANDBOX_TEST_CODEX_AUTH_IMAGE")
	if codexImage == "" {
		codexImage = os.Getenv("PANDBOX_TEST_CODEX_IMAGE")
	}
	if baseImage == "" || codexImage == "" || os.Getenv("MONGO_TEST_URI") == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("production Sandbox/Codex images and MongoDB are required")
		}
		t.Skip("production Sandbox/Codex images and MongoDB are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	uri, err := url.Parse(os.Getenv("MONGO_TEST_URI"))
	if err != nil || uri.Scheme == "" {
		t.Fatal("real MongoDB is required for coordinator recovery")
	}
	uri.Path = fmt.Sprintf("/pandbox_auth_recovery_%d", time.Now().UnixNano())
	store, err := mongodb.Open(ctx, uri.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	installationID := fmt.Sprintf("%032x", time.Now().UnixNano())
	runtime, err := dockerRuntime.Open(installationID, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.SetDeletedFilesRepository(store)
	retainedfiles.Register(t, store, installationID)
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-codex-auth-e2e-resources"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	volumeName := "pandbox-" + installationID + "-codex-auth"
	labels := ciResourceLabels(t)
	if _, err := docker.VolumeCreate(ctx, client.VolumeCreateOptions{Name: volumeName, Labels: labels}); err != nil {
		t.Fatalf("create auth projection volume: %v", err)
	}
	t.Cleanup(func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		_, _ = docker.VolumeRemove(cleanup, volumeName, client.VolumeRemoveOptions{Force: true})
	})
	access := []string{codexAuthE2EJWT("projection-0"), codexAuthE2EJWT("projection-1"), codexAuthE2EJWT("projection-2"), codexAuthE2EJWT("projection-3")}
	const ownerProviderPort = 18081
	providerHost := createAuthProjectionSandbox(t, ctx, runtime, appRuntime.SandboxSpec{SessionID: appRuntime.NewRequestID("auth-provider"), Image: baseImage, AgentRuntime: true})
	provider := startCodexAuthProviderFixture(t, ctx, providerHost.ContainerID, ownerProviderPort)
	if err := provider.configure(ctx, access); err != nil {
		t.Fatal(err)
	}
	ownerProviderURL := provider.url
	ownerProviderEnvironment := []string{
		"CODEX_REFRESH_TOKEN_URL_OVERRIDE=" + ownerProviderURL + "/oauth/token",
		"NO_PROXY=" + provider.host + ",127.0.0.1,localhost", "no_proxy=" + provider.host + ",127.0.0.1,localhost",
		"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "http_proxy=", "https_proxy=", "all_proxy=",
	}

	owner := createAuthProjectionSandbox(t, ctx, runtime, appRuntime.SandboxSpec{
		SessionID: appRuntime.NewRequestID("auth-owner"), Image: baseImage,
		ToolBundles: []appRuntime.ToolBundle{{Name: "codex", Image: codexImage}},
		Role:        appRuntime.RoleLogin, AgentRuntime: true, CodexAuthProjection: true, CodexAuthOwner: true,
		Environment: ownerProviderEnvironment,
		// The auth owner is hosted by runtime-agent, not by a managed payload.
		// Pass the provider boundary to the agent explicitly; Sandbox Environment
		// is intentionally scoped to terminal/execution processes and must not be
		// relied on for daemon configuration.
		AgentEnvironment: []string{
			"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=e2e-owner-generation",
			"PANDBOX_RUNTIME_CODEX_REFRESH_TOKEN_URL_OVERRIDE=" + ownerProviderURL + "/oauth/token",
			"PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY=" + provider.host + ",127.0.0.1,localhost",
		},
	})
	networkEnvironment := []string{
		"NO_PROXY=" + provider.host + ",127.0.0.1,localhost",
		"no_proxy=" + provider.host + ",127.0.0.1,localhost",
		"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "http_proxy=", "https_proxy=", "all_proxy=",
	}
	ownerBridge, err := runtime.OpenAgent(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ownerBridge.Close() })
	owner.RuntimeIncarnation = ownerBridge.Identity().Incarnation
	identity := ownerBridge.Identity()
	if !identity.HasCapability(appRuntime.CapabilityCodexAuthOwnerBootstrapV1) || !identity.CodexAuthOwner.Valid("e2e-owner-generation") {
		t.Fatalf("auth owner bootstrap identity=%+v", identity)
	}
	emptyStore, err := appRuntime.RunManaged(ctx, runtime, owner, appRuntime.RunRequest{
		ContainerID: owner.ContainerID,
		Argv:        []string{"/bin/sh", "-ceu", `test "$(stat -c '%u:%g:%a' "$CODEX_HOME")" = "1000:1000:700" && test ! -e "$CODEX_HOME/auth.json"`},
		WorkingDir:  "/home/sandbox",
		Environment: []string{"CODEX_HOME=" + identity.CodexAuthOwner.PrivateHome},
		Timeout:     10 * time.Second,
	})
	if err != nil || emptyStore.ExitCode != 0 {
		t.Fatalf("product bootstrap did not prepare an empty private auth store: result=%+v err=%v", emptyStore, err)
	}
	privateAuth := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":%q,"refresh_token":"owner-refresh-0","account_id":"account"},"last_refresh":"2026-09-16T00:00:00Z"}`+"\n", access[0], access[0])
	ownerConfig := fmt.Sprintf("cli_auth_credentials_store=\"file\"\nchatgpt_base_url=%q\ncheck_for_update_on_startup=false\n", ownerProviderURL)
	// Publish configuration before the credential. The production owner treats
	// the credential as the admission boundary; once it exists, a scheduled
	// check may start Codex immediately and that client must already be pinned
	// to the intended provider.
	for _, file := range []struct{ path, value string }{
		{"/home/sandbox/.codex-owner/config.toml", ownerConfig},
		{"/home/sandbox/.codex-owner/auth.json", privateAuth},
	} {
		if err := runtime.PutFile(ctx, owner, file.path, []byte(file.value), 0o600); err != nil {
			t.Fatalf("write auth owner fixture %s: %v", file.path, err)
		}
	}
	if status := checkCodexAuthOwner(t, ctx, ownerBridge); status.State != "connected" {
		t.Fatalf("initial owner status = %+v provider=%+v", status, provider.state(t, ctx))
	}
	t.Run("limits_poll", func(t *testing.T) { runCodexLimitsPollE2E(t, ctx, runtime, owner, provider) })

	consumers := make([]appRuntime.Sandbox, 0, 2)
	for index := range 2 {
		consumer := createAuthProjectionSandbox(t, ctx, runtime, appRuntime.SandboxSpec{
			SessionID: appRuntime.NewRequestID(fmt.Sprintf("auth-consumer-%d", index)), Image: baseImage,
			ToolBundles:  []appRuntime.ToolBundle{{Name: "codex", Image: codexImage}},
			AgentRuntime: true, CodexAuthProjection: true,
			Environment: networkEnvironment,
		})
		config := fmt.Sprintf(`model="gpt-5.6-terra"
model_provider="probe"
cli_auth_credentials_store="file"
chatgpt_base_url=%q
check_for_update_on_startup=false
[projects."/workspace/repo"]
trust_level="trusted"
[model_providers.probe]
name="Synthetic"
base_url=%q
wire_api="responses"
requires_openai_auth=true
supports_websockets=false
`, provider.url, provider.url+"/v1")
		if err := runtime.PutFile(ctx, consumer, "/home/sandbox/.codex/config.toml", []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		inspection, inspectErr := provider.client.ContainerInspect(ctx, consumer.ContainerID, client.ContainerInspectOptions{})
		if inspectErr != nil {
			t.Fatalf("inspect consumer %d: %v", index, inspectErr)
		}
		projectionReadOnly := false
		for _, mounted := range inspection.Container.Mounts {
			if mounted.Destination == "/var/lib/pandbox-auth-projection" {
				projectionReadOnly = !mounted.RW
			}
		}
		if !projectionReadOnly {
			t.Fatalf("consumer %d does not have a read-only Codex credential projection", index)
		}
		consumers = append(consumers, consumer)
	}

	results := make([]appRuntime.RunResult, len(consumers))
	errorsByConsumer := make([]error, len(consumers))
	var wait sync.WaitGroup
	for index, consumer := range consumers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			marker := fmt.Sprintf("consumer-%d", index)
			script := `set -eu
if printf mutation > /var/lib/pandbox-auth-projection/auth.json 2>/dev/null; then exit 91; fi
codex exec --skip-git-repo-check --ephemeral --json --sandbox read-only -C /workspace/repo "$1" &
launcher_pid=$!
printf '%s\n' "$launcher_pid" > /tmp/pandbox-codex-consumer.launcher-pid
wait "$launcher_pid"`
			results[index], errorsByConsumer[index] = appRuntime.RunManaged(ctx, runtime, consumer, appRuntime.RunRequest{
				ContainerID: consumer.ContainerID, Argv: []string{"/bin/sh", "-ceu", script, "pandbox-consumer", "Reply with projection-ok " + marker + "."},
				WorkingDir: "/workspace/repo", Environment: networkEnvironment, Timeout: 90 * time.Second,
			})
		}()
	}
	provider.waitForGenerations(t, ctx, map[string][]int{"consumer-0": {0}, "consumer-1": {0}})
	identities := make([]string, len(consumers))
	for index, consumer := range consumers {
		identities[index] = readCodexConsumerIdentity(t, ctx, runtime, consumer)
	}
	if err := provider.control(ctx, "reject-old"); err != nil {
		t.Fatal(err)
	}
	if status := checkCodexAuthOwner(t, ctx, ownerBridge); status.State != "unavailable" || status.Reason != "refresh_unconfirmed" {
		t.Fatalf("transient refresh status = %+v", status)
	}
	if status := checkCodexAuthOwner(t, ctx, ownerBridge); status.State != "connected" || status.CredentialRevision < 2 {
		t.Fatalf("recovered owner status = %+v", status)
	}
	if err := provider.control(ctx, "release-old"); err != nil {
		t.Fatal(err)
	}
	provider.waitForGenerations(t, ctx, map[string][]int{"consumer-0": {0, 1}, "consumer-1": {0, 1}})
	for index, consumer := range consumers {
		if current := readCodexConsumerIdentity(t, ctx, runtime, consumer); current != identities[index] {
			t.Fatalf("consumer %d Codex process changed across credential rotation: before=%q after=%q", index, identities[index], current)
		}
	}
	if err := provider.control(ctx, "release-new"); err != nil {
		t.Fatal(err)
	}
	wait.Wait()
	for index := range consumers {
		if errorsByConsumer[index] != nil || results[index].ExitCode != 0 || !bytes.Contains(results[index].Stdout, []byte("projection-ok")) {
			t.Fatalf("consumer %d: result=%+v err=%v stderr=%s", index, results[index], errorsByConsumer[index], results[index].Stderr)
		}
	}
	state := provider.state(t, ctx)
	if state.RefreshCalls != 2 {
		t.Fatalf("refresh calls = %d, want one transient and one successful owner refresh", state.RefreshCalls)
	}
	for index, consumer := range consumers {
		projection, runErr := appRuntime.RunManaged(ctx, runtime, consumer, appRuntime.RunRequest{
			ContainerID: consumer.ContainerID, Argv: []string{"/bin/sh", "-ceu", "cat /var/lib/pandbox-auth-projection/auth.json"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second,
		})
		if runErr != nil || projection.ExitCode != 0 || !bytes.Contains(projection.Stdout, []byte(access[1])) || bytes.Contains(projection.Stdout, []byte("owner-refresh")) {
			t.Fatalf("consumer %d final projection is invalid: result=%+v err=%v", index, projection, runErr)
		}
	}
	t.Run("automatic_owner_replacement", func(t *testing.T) {
		runSavedCodexOwnerRecoveryE2E(t, ctx, store, runtime, owner, consumers, provider, baseImage, codexImage, installationID)
	})

}

// runCodexLimitsPollE2E runs the command of the limits poll as the Manager does:
// a bare docker exec into the login container.
func runCodexLimitsPollE2E(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, owner appRuntime.Sandbox, provider *codexAuthProviderFixture) {
	shell := func(script string) string {
		t.Helper()
		result, err := appRuntime.RunManaged(ctx, runtime, owner, appRuntime.RunRequest{
			ContainerID: owner.ContainerID, Argv: []string{"/bin/sh", "-ceu", script}, WorkingDir: "/home/sandbox", Timeout: 10 * time.Second,
		})
		if err != nil || result.ExitCode != 0 {
			t.Fatalf("inspect the login container: result=%+v err=%v", result, err)
		}
		return strings.TrimSpace(string(result.Stdout))
	}
	request := func(providerURL string) appRuntime.RunRequest {
		t.Helper()
		request, err := integrations.CodexLimitsRequest("e2e-owner-generation", owner.RuntimeIncarnation, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Argv = append(request.Argv, "-c", fmt.Sprintf("chatgpt_base_url=%q", providerURL))
		request.Environment = append(request.Environment, "NO_PROXY="+provider.host, "no_proxy="+provider.host,
			"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "http_proxy=", "https_proxy=", "all_proxy=")
		return request
	}
	const homes = "find /tmp -maxdepth 1 -name 'pandbox-codex-limits-*'"
	const login = "cd /home/sandbox/.codex-owner && sha256sum auth.json /var/lib/pandbox-auth-projection/auth.json"
	before := shell(login)

	// The outer timeout kills everything the command has started.
	silent := request(provider.url + "/silent")
	silent.Argv[2] = "4s" // before the script gives up on its own
	result, err := runtime.RunReadOnly(ctx, owner, silent)
	if err != nil || result.ExitCode != 137 {
		t.Fatalf("a silent provider: result=%+v err=%v", result, err)
	}
	if left := shell(homes); left == "" {
		t.Fatal("the command was killed before Codex started")
	}
	if left := shell("sleep 1; grep -lsa '/[s]ilent' /proc/[0-9]*/cmdline || true"); left != "" {
		t.Fatalf("processes outlived the timeout: %s", left)
	}

	measured := time.Now()
	result, err = runtime.RunReadOnly(ctx, owner, request(provider.url))
	if err != nil {
		t.Fatal(err)
	}
	usage, err := integrations.ParseCodexLimits(result, measured)
	if err != nil || usage.Plan != "pro" || len(usage.Windows) != 1 || usage.Windows[0].Scope != "" || usage.Windows[0].DurationMinutes != 60 ||
		usage.Windows[0].UsedPercent != 0 || usage.Windows[0].ResetsAt.Unix() != 2000000000 {
		t.Fatalf("usage=%+v err=%v stderr=%s", usage, err, result.Stderr)
	}
	if left := shell(homes); left != "" {
		t.Fatalf("temporary homes are left: %s", left)
	}
	if after := shell(login); after != before {
		t.Fatalf("the poll changed the login:\n%s\n%s", before, after)
	}
}

func readCodexConsumerIdentity(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, sandbox appRuntime.Sandbox) string {
	t.Helper()
	result, err := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{
		ContainerID: sandbox.ContainerID,
		Argv: []string{"/bin/sh", "-ceu", `launcher=$(cat /tmp/pandbox-codex-consumer.launcher-pid)
test -r "/proc/$launcher/status"
is_launcher_descendant() {
  current="$1"
  while test "$current" -gt 1 2>/dev/null; do
    parent=$(awk '/^PPid:/{print $2}' "/proc/$current/status" 2>/dev/null || true)
    test "$parent" = "$launcher" && return 0
    test -n "$parent" || return 1
    current="$parent"
  done
  return 1
}
native_pid=
native_exe=
for status in /proc/[0-9]*/status; do
  pid=${status#/proc/}; pid=${pid%/status}
  exe=$(readlink "/proc/$pid/exe" 2>/dev/null || true)
  case "$exe" in
    */codex) if is_launcher_descendant "$pid"; then native_pid="$pid"; native_exe="$exe"; break; fi ;;
  esac
done
test -n "$native_pid"
start_time=$(awk '{print $22}' "/proc/$native_pid/stat")
printf '%s %s %s' "$native_pid" "$start_time" "$native_exe"`},
		WorkingDir: "/workspace/repo", Timeout: 10 * time.Second,
	})
	if err != nil || result.ExitCode != 0 || len(bytes.TrimSpace(result.Stdout)) == 0 {
		t.Fatalf("read live Codex process identity: result=%+v err=%v", result, err)
	}
	return string(bytes.TrimSpace(result.Stdout))
}

type codexAuthOwnerE2EStatus struct {
	appRuntime.AgentMessage
	Status struct {
		State              string `json:"state"`
		Reason             string `json:"reason"`
		CredentialRevision int64  `json:"credential_revision"`
	} `json:"status"`
}

func (r *codexAuthOwnerE2EStatus) AgentEnvelope() appRuntime.AgentMessage { return r.AgentMessage }

func checkCodexAuthOwner(t *testing.T, ctx context.Context, bridge appRuntime.AgentBridge) (status struct {
	State              string `json:"state"`
	Reason             string `json:"reason"`
	CredentialRevision int64  `json:"credential_revision"`
}) {
	t.Helper()
	requestID := appRuntime.NewRequestID("auth-e2e-check")
	if err := bridge.Send(ctx, map[string]any{"type": "codex.auth.check", "request_id": requestID, "runtime_incarnation": bridge.Identity().Incarnation}); err != nil {
		t.Fatal(err)
	}
	var response codexAuthOwnerE2EStatus
	if err := bridge.Receive(ctx, &response); err != nil {
		t.Fatal(err)
	}
	if response.RequestID != requestID || response.Type == "error" {
		t.Fatalf("unexpected auth owner response: %+v", response)
	}
	return response.Status
}

func createAuthProjectionSandbox(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, spec appRuntime.SandboxSpec) appRuntime.Sandbox {
	t.Helper()
	spec.LocalImage = e2eLocalImage(t, ctx, spec.Image)
	spec.Image = spec.LocalImage.ImageID
	var sandbox appRuntime.Sandbox
	var err error
	sandbox, err = createAuthProjectionWorkspace(t, ctx, runtime, spec)
	if err != nil {
		t.Fatalf("create %s: %v", spec.SessionID, err)
	}
	return sandbox
}

func registerAuthProjectionSandboxCleanup(t *testing.T, runtime *dockerRuntime.Runtime, sandbox appRuntime.Sandbox) {
	t.Helper()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := runtime.Delete(cleanup, sandbox); err != nil {
			t.Errorf("delete auth-projection fixture sandbox %s: %v", sandbox.ContainerID, err)
		}
	})
}

func createAuthProjectionWorkspace(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, spec appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	t.Helper()
	base, err := runtime.ResolveImage(ctx, spec.Image)
	if err != nil {
		return appRuntime.Sandbox{}, err
	}
	spec.LocalImage = e2eLocalImage(t, ctx, base)
	tools := append([]appRuntime.ToolBundle(nil), spec.ToolBundles...)
	for index := range tools {
		tools[index].Image, err = runtime.ResolveImage(ctx, tools[index].Image)
		if err != nil {
			return appRuntime.Sandbox{}, err
		}
		tools[index].LocalImage = e2eLocalImage(t, ctx, tools[index].Image)
	}
	spec.Image, spec.ToolBundles = base, nil
	operationID := appRuntime.NewRequestID("auth-provision")
	fingerprint := strings.Repeat("a", 64)
	created, err := runtime.EnsureSandbox(ctx, appRuntime.ProvisioningSpec{SandboxSpec: spec, OperationID: operationID, SpecFingerprint: fingerprint})
	if created.Sandbox.ContainerID != "" {
		registerAuthProjectionSandboxCleanup(t, runtime, created.Sandbox)
	}
	if err != nil || created.Outcome != appRuntime.OutcomeConfirmed {
		return created.Sandbox, errors.Join(err, fmt.Errorf("ensure workspace outcome %s: %s", created.Outcome, created.Reason))
	}
	workspace := created.Sandbox
	for index, tool := range tools {
		stepID := fmt.Sprintf("tool-%02d-%s", index+1, tool.Name)
		identity := appRuntime.OperationIdentity{SessionID: spec.SessionID, Role: "tool-installer", OperationID: operationID, StepID: stepID, SpecFingerprint: fingerprint, ImageID: tool.Image}
		installer, ensureErr := runtime.EnsureToolInstaller(ctx, appRuntime.ToolInstallerSpec{Workspace: workspace, Index: index, Bundle: tool, OperationID: operationID, StepID: stepID, SpecFingerprint: fingerprint})
		if installer.Sandbox.ContainerID != "" {
			registerAuthProjectionSandboxCleanup(t, runtime, installer.Sandbox)
		}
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
	started, err := runtime.EnsureInitialStart(ctx, workspace, appRuntime.OperationIdentity{SessionID: spec.SessionID, Role: func() string {
		if spec.Role == appRuntime.RoleLogin {
			return appRuntime.RoleLogin
		}
		return appRuntime.RoleWorkspace
	}(), OperationID: operationID, SpecFingerprint: fingerprint, ImageID: base})
	if err != nil || started.Outcome != appRuntime.OutcomeConfirmed {
		return workspace, errors.Join(err, fmt.Errorf("start workspace outcome %s: %s", started.Outcome, started.Reason))
	}
	bridge, err := runtime.OpenAgent(ctx, started.Sandbox)
	if err != nil {
		return started.Sandbox, fmt.Errorf("authenticate provisioned workspace runtime: %w", err)
	}
	started.Sandbox.RuntimeIncarnation = bridge.Identity().Incarnation
	if err := bridge.Close(); err != nil {
		return started.Sandbox, fmt.Errorf("close provisioned workspace identity bridge: %w", err)
	}
	return started.Sandbox, nil
}

type codexAuthProviderFixture struct {
	client      *client.Client
	containerID string
	host        string
	port        int
	url         string
	controlURL  string
}

type codexAuthProviderState struct {
	Observed     map[string][]int `json:"observed"`
	RefreshCalls int              `json:"refresh_calls"`
	Requests     []string         `json:"requests"`
}

func startCodexAuthProviderFixture(t *testing.T, ctx context.Context, containerID string, port int) *codexAuthProviderFixture {
	t.Helper()
	docker, err := client.New(client.FromEnv, client.WithUserAgent("pandbox-codex-auth-e2e"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := &codexAuthProviderFixture{client: docker, containerID: containerID, port: port}
	t.Cleanup(func() {
		_ = docker.Close()
	})
	// The owner keeps its ordinary bridge address for the two real consumer
	// sandboxes. Attach the same container to the runner's job network only so
	// the test process can drive the synthetic provider's control endpoint.
	controlNetwork := ""
	if hostname, hostnameErr := os.Hostname(); hostnameErr == nil {
		if runner, inspectErr := docker.ContainerInspect(ctx, hostname, client.ContainerInspectOptions{}); inspectErr == nil && runner.Container.NetworkSettings != nil {
			for networkName := range runner.Container.NetworkSettings.Networks {
				if networkName == "bridge" {
					continue
				}
				if _, connectErr := docker.NetworkConnect(ctx, networkName, client.NetworkConnectOptions{Container: containerID}); connectErr != nil {
					t.Fatalf("connect auth owner to runner network %s: %v", networkName, connectErr)
				}
				controlNetwork = networkName
				break
			}
		}
	}
	inspection, err := docker.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil || inspection.Container.NetworkSettings == nil {
		t.Fatalf("inspect auth provider: %v", err)
	}
	endpoint := inspection.Container.NetworkSettings.Networks["bridge"]
	if endpoint == nil || !endpoint.IPAddress.IsValid() {
		t.Fatalf("auth provider has no bridge address")
	}
	fixture.host = endpoint.IPAddress.String()
	fixture.url = fmt.Sprintf("http://%s:%d", fixture.host, port)
	fixture.controlURL = fixture.url
	if controlNetwork != "" {
		if controlEndpoint := inspection.Container.NetworkSettings.Networks[controlNetwork]; controlEndpoint != nil && controlEndpoint.IPAddress.IsValid() {
			fixture.controlURL = fmt.Sprintf("http://%s:%d", controlEndpoint.IPAddress.String(), port)
		}
	}
	return fixture
}

func (f *codexAuthProviderFixture) configure(ctx context.Context, access []string) error {
	source := `
const http=require('node:http');
const access=JSON.parse(Buffer.from(process.env.ACCESS_B64,'base64').toString());
let rejectOld=false,rejectCurrent=false,rejectAll=false,rejectAfterRefresh=false,releaseOld=false,releaseNew=false,transient=1,refreshCalls=0;const observed={},requests=[];
function reply(res,status,value,headers={}){const body=JSON.stringify(value);res.writeHead(status,{'content-type':'application/json','content-length':Buffer.byteLength(body),...headers});res.end(body)}
http.createServer(async(req,res)=>{const chunks=[];for await(const chunk of req)chunks.push(chunk);const body=Buffer.concat(chunks).toString();
 if(req.url==='/control/status')return reply(res,200,{observed,refresh_calls:refreshCalls,requests});
 if(req.url==='/control/reject-current'){rejectCurrent=true;return reply(res,200,{ok:true})}
 if(req.url==='/control/reject-all'){rejectAll=true;return reply(res,200,{ok:true})}
 if(req.url==='/control/reject-after-refresh'){rejectAll=false;rejectAfterRefresh=true;return reply(res,200,{ok:true})}
 if(req.url==='/control/reject-old'){rejectOld=true;return reply(res,200,{ok:true})}
 if(req.url==='/control/release-old'){releaseOld=true;return reply(res,200,{ok:true})}
 if(req.url==='/control/release-new'){releaseNew=true;return reply(res,200,{ok:true})}
 requests.push(req.url);
 const bearer=req.headers.authorization||'';
 if(req.url==='/oauth/token'){refreshCalls++;if(rejectAll)return reply(res,400,{error:'invalid_grant'});if(transient-->0)return reply(res,503,{error:'temporarily_unavailable'});const index=rejectAfterRefresh?3:(rejectCurrent?2:1);return reply(res,200,{access_token:access[index],id_token:access[index],refresh_token:'owner-refresh-'+index,token_type:'Bearer',expires_in:3600})}
 if(req.url.startsWith('/silent/'))return;
 if(req.url.endsWith('/usage')){if(rejectAll||rejectAfterRefresh||(rejectOld&&bearer==='Bearer '+access[0])||(rejectCurrent&&bearer==='Bearer '+access[1]))return reply(res,401,{error:{message:'expired',type:'authentication_error'}});return reply(res,200,{account_id:'account',plan_type:'pro',rate_limit:{allowed:true,limit_reached:false,primary_window:{used_percent:0,limit_window_seconds:3600,reset_after_seconds:3600,reset_at:2000000000}},rate_limit_reset_credits:{available_count:0}})}
 if(req.url.endsWith('/rate-limit-reset-credits'))return reply(res,200,{credits:[],available_count:0,total_earned_count:0});
 if(req.url.endsWith('/responses')){const generation=access.findIndex(value=>bearer==='Bearer '+value);const marker=(body.match(/consumer-[01]/)||['unknown'])[0];(observed[marker]??=[]).push(generation);if(generation===0){while(!releaseOld)await new Promise(r=>setTimeout(r,10));return reply(res,401,{error:{message:'expired',type:'authentication_error',code:'invalid_api_key'}})}if(generation<1||rejectAll)return reply(res,401,{error:{message:'missing authorization'}});while(!releaseNew)await new Promise(r=>setTimeout(r,10));const message={id:'msg',type:'message',role:'assistant',status:'completed',content:[{type:'output_text',text:'projection-ok',annotations:[]}]};const complete={id:'resp',object:'response',status:'completed',output:[message],usage:{input_tokens:1,output_tokens:1,total_tokens:2}};const events=[{type:'response.created',response:{id:'resp',status:'in_progress'}},{type:'response.output_item.added',output_index:0,item:{...message,status:'in_progress',content:[]}},{type:'response.output_text.delta',item_id:'msg',output_index:0,content_index:0,delta:'projection-ok'},{type:'response.output_item.done',output_index:0,item:message},{type:'response.completed',response:complete}];const stream=events.map(value=>'data: '+JSON.stringify(value)+'\n\n').join('');res.writeHead(200,{'content-type':'text/event-stream','content-length':Buffer.byteLength(stream)});return res.end(stream)}
 return reply(res,200,req.url.includes('/models')?{models:[]}:{});
}).listen(Number(process.env.PORT),'0.0.0.0');`
	execID, err := f.client.ExecCreate(ctx, f.containerID, client.ExecCreateOptions{User: "root", Env: []string{"ACCESS_B64=" + base64.StdEncoding.EncodeToString(mustJSON(access)), "PORT=" + fmt.Sprint(f.port)}, Cmd: []string{"node", "-e", source}})
	if err != nil {
		return err
	}
	if _, err := f.client.ExecStart(ctx, execID.ID, client.ExecStartOptions{Detach: true}); err != nil {
		return err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		request, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.controlURL+"/control/status", nil)
		if response, requestErr := http.DefaultClient.Do(request); requestErr == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("auth provider did not start")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *codexAuthProviderFixture) control(ctx context.Context, operation string) error {
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, f.controlURL+"/control/"+operation, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("provider control %s returned %d", operation, response.StatusCode)
	}
	return nil
}

func (f *codexAuthProviderFixture) state(t *testing.T, ctx context.Context) codexAuthProviderState {
	t.Helper()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.controlURL+"/control/status", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var state codexAuthProviderState
	if err := json.NewDecoder(response.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (f *codexAuthProviderFixture) waitForGenerations(t *testing.T, ctx context.Context, expected map[string][]int) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		state := f.state(t, ctx)
		ready := true
		for consumer, generations := range expected {
			for _, generation := range generations {
				found := false
				for _, observed := range state.Observed[consumer] {
					found = found || observed == generation
				}
				ready = ready && found
			}
		}
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("provider generations = %+v, want %+v", state.Observed, expected)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func codexAuthE2EJWT(marker string) string {
	encode := func(value any) string {
		payload, _ := json.Marshal(value)
		return base64.RawURLEncoding.EncodeToString(payload)
	}
	return encode(map[string]any{"alg": "none"}) + "." + encode(map[string]any{
		"exp": 4102444800, "marker": marker, "email": "probe@example.invalid",
		"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "synthetic-user", "chatgpt_account_id": "account", "chatgpt_plan_type": "pro"},
	}) + ".synthetic"
}

func mustJSON(value any) []byte {
	result, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return result
}

// Fault injection is confined to acknowledgments at real Docker/database
// boundaries. Storage, stop proof, provisioning, RPCs and publication run the
// production implementations against actual release images and official Codex.
type recoveringCodexE2ERuntime struct {
	*dockerRuntime.Runtime
	stopLost, createLost, startLost atomic.Bool
	created                         chan struct{}
	stopped                         chan struct{}
}

func (r *recoveringCodexE2ERuntime) StopCodexOwner(ctx context.Context, v appRuntime.Sandbox) error {
	err := r.Runtime.StopCodexOwner(ctx, v)
	if err == nil && r.stopLost.CompareAndSwap(true, false) {
		close(r.stopped)
		return context.DeadlineExceeded
	}
	return err
}
func (r *recoveringCodexE2ERuntime) EnsureSandbox(ctx context.Context, v appRuntime.ProvisioningSpec) (appRuntime.ProvisioningResult, error) {
	result, err := r.Runtime.EnsureSandbox(ctx, v)
	if err == nil && result.Outcome == appRuntime.OutcomeConfirmed && r.createLost.CompareAndSwap(true, false) {
		close(r.created)
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, context.DeadlineExceeded
	}
	return result, err
}
func (r *recoveringCodexE2ERuntime) EnsureInitialStart(ctx context.Context, v appRuntime.Sandbox, id appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	result, err := r.Runtime.EnsureInitialStart(ctx, v, id)
	if err == nil && result.Outcome == appRuntime.OutcomeConfirmed && r.startLost.CompareAndSwap(true, false) {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeUnknown}, context.DeadlineExceeded
	}
	return result, err
}

type recoveringCodexE2ERepository struct {
	credentials.Repository
	vault          *cryptoutil.AEAD
	loseActivation atomic.Bool
	activated      chan struct{}
}

func (r *recoveringCodexE2ERepository) ReplaceCredentialVersion(ctx context.Context, v credentials.Record, expected []byte) (bool, error) {
	applied, err := r.Repository.ReplaceCredentialVersion(ctx, v, expected)
	if err != nil || !applied || !r.loseActivation.Load() {
		return applied, err
	}
	raw, err := r.vault.Open(v.Ciphertext, []byte("credential:"+v.OwnerID+":"+v.ID))
	if err != nil {
		return applied, err
	}
	var state struct {
		Phase    string           `json:"phase"`
		Recovery *json.RawMessage `json:"recovery"`
	}
	if json.Unmarshal(raw, &state) == nil && state.Phase == "active" && state.Recovery != nil && r.loseActivation.CompareAndSwap(true, false) {
		close(r.activated)
		return false, context.DeadlineExceeded
	}
	return applied, nil
}

func runSavedCodexOwnerRecoveryE2E(t *testing.T, ctx context.Context, store *mongodb.Store, rt *dockerRuntime.Runtime, owner appRuntime.Sandbox, consumers []appRuntime.Sandbox, provider *codexAuthProviderFixture, baseImage, codexImage, installation string) {
	t.Helper()
	vault, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	repository := &recoveringCodexE2ERepository{Repository: store, vault: vault, activated: make(chan struct{})}
	repository.loseActivation.Store(true)
	credentialService, err := credentials.NewService(repository, vault)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := authService.Bootstrap(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	limited, err := authService.Login(ctx, "owner", bootstrap.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	login, err := authService.SetInitialPassword(ctx, limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := tools.NewCatalogService(store, tools.ServiceConfig{BaseImage: e2eLocalImage(t, ctx, baseImage).ImageID, Platform: "linux/amd64", RecipeRevision: tools.CurrentRecipeRevision, MaxQueued: 8})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := session.NewService(store, rt, provisioning.Workspace{Runtime: rt, GitLab: e2eGitProvider{}, Credentials: credentialService}, catalog)
	if err != nil {
		t.Fatal(err)
	}
	boundary := &recoveringCodexE2ERuntime{Runtime: rt, stopped: make(chan struct{}), created: make(chan struct{})}
	boundary.stopLost.Store(true)
	boundary.createLost.Store(true)
	boundary.startLost.Store(true)
	deviceBoundary := &recoveringProviderBoundary{url: provider.url, host: provider.host}
	var service *integrations.Service
	var workspace *workspaceDomain.Manager
	var apiService atomic.Pointer[integrations.Service]
	loginCatalog := seedMountedCodexE2E(t, ctx, installation, baseImage, codexImage)
	start := func(generation int64) {
		t.Helper()
		var e error
		service, e = integrations.NewServiceWithCatalog(ctx, ctx, credentialService, e2eGitProvider{}, authService, boundary, loginCatalog, slog.Default())
		if e != nil {
			t.Fatal(e)
		}
		if e = service.SetCodexLoginBoundary(deviceBoundary); e != nil {
			t.Fatal(e)
		}
		if e = service.SetManagerGeneration(generation); e != nil {
			t.Fatal(e)
		}
		apiService.Store(service)
		if workspace != nil {
			service.SetChangeNotifier(workspace.InvalidateIntegrations)
			credentialService.SetChangeNotifier(workspace.InvalidateIntegrations)
		}
		service.StartCoordinator()
	}
	defer func() {
		if service != nil {
			shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = service.Shutdown(shutdown)
		}
	}()
	home, err := rt.AdoptCodexOwnerHome(ctx, owner, "e2e-owner-generation")
	if err != nil {
		t.Fatal(err)
	}
	before, err := appRuntime.RunManaged(ctx, rt, owner, appRuntime.RunRequest{ContainerID: owner.ContainerID, Argv: []string{"sha256sum", "/home/sandbox/.codex-owner/auth.json"}, WorkingDir: "/home/sandbox", Timeout: 10 * time.Second})
	if err != nil || before.ExitCode != 0 {
		t.Fatal("private credential checksum", err)
	}
	old := cloneHistoricalCodexOwner(t, ctx, rt, provider.client, owner, "")
	// Deployed active records can carry implicit acceptance from the legacy
	// schema. Recovery must preserve it without starting a new device login.
	metadata := map[string]any{"schema_version": 1, "revision": 1, "manager_generation": 1, "phase": "active", "step": "verify_and_accept", "operation_id": old.OperationID, "spec_fingerprint": old.SpecFingerprint, "generation": "e2e-owner-generation", "session_id": old.SessionID, "container_id": old.ContainerID, "image": old.ImageID, "local_image": e2eLocalImage(t, ctx, baseImage), "acceptance": "", "owner_version": login.Owner.SessionVersion}
	// Freeze only the real runtime provider boundary, never the complete environment.
	metadata["agent_environment"] = []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=e2e-owner-generation", "PANDBOX_RUNTIME_CODEX_REFRESH_TOKEN_URL_OVERRIDE=" + provider.url + "/oauth/token", "PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY=" + provider.host + ",127.0.0.1,localhost"}
	raw, _ := json.Marshal(metadata)
	if _, err := credentialService.Put(ctx, login.Owner.ID, "codex", "connection", raw); err != nil {
		t.Fatal(err)
	}
	// The existing boundary interface supplies the controlled external provider on
	// catalog resolution. It does not implement any recovery or credential logic.
	newService := func(generation int64) { start(generation) }
	newService(1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux := http.NewServeMux()
		integrationAPI{service: apiService.Load(), auth: authAPI{service: authService}}.register(mux)
		mux.ServeHTTP(w, r)
	}))
	defer server.Close()
	workspace, err = workspaceDomain.NewManager(ctx, workspaceDomain.ServiceSource{Sessions: sessions, Integrations: service}, workspaceDomain.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()
	service.SetChangeNotifier(workspace.InvalidateIntegrations)
	credentialService.SetChangeNotifier(workspace.InvalidateIntegrations)
	subscription, err := workspace.Subscribe(ctx, login.Owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer subscription.Close()
	var current struct {
		Integrations integrations.Status `json:"integrations"`
	}
	select {
	case <-boundary.stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("coordinator did not stop historical writer")
	}
	decodeResponse(t, ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations", http.StatusOK), &current)
	if current.Integrations.Codex.State != "checking" || current.Integrations.Codex.Reason != "owner_recovering" {
		t.Fatalf("recovery was not delivered: %+v", current.Integrations.Codex)
	}
	shutdown, cancel := context.WithTimeout(ctx, 20*time.Second)
	if err := service.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
	cancel()
	if observed, err := rt.Inspect(ctx, old.ContainerID); err != nil || observed.Running {
		t.Fatal("lost stop acknowledgment left a writer running", err)
	}
	newService(2)
	select {
	case <-boundary.created:
	case <-time.After(30 * time.Second):
		t.Fatal("candidate creation boundary not reached")
	}
	shutdown, cancel = context.WithTimeout(ctx, 20*time.Second)
	if err := service.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
	cancel()
	newService(3)
	select {
	case <-repository.activated:
	case <-time.After(45 * time.Second):
		t.Fatal("candidate activation boundary not reached")
	}
	shutdown, cancel = context.WithTimeout(ctx, 20*time.Second)
	if err := service.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
	cancel()
	newService(4)
	deadline := time.Now().Add(90 * time.Second)
	for {
		decodeResponse(t, ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations", http.StatusOK), &current)
		if current.Integrations.Codex.State == "connected" && current.Integrations.Codex.InstanceID != "" {
			break
		}
		if time.Now().After(deadline) || current.Integrations.Codex.Reason == "owner_recovery_blocked" {
			t.Fatalf("recovery status=%+v", current.Integrations.Codex)
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case <-repository.activated:
	default:
		t.Fatal("lost activation acknowledgment was not exercised")
	}
	if current.Integrations.Codex.Generation != "e2e-owner-generation" {
		t.Fatal("logical authorization changed")
	}
	var replacement appRuntime.Sandbox
	for {
		items, e := rt.ListManaged(ctx)
		if e != nil {
			t.Fatal(e)
		}
		writers := 0
		for _, v := range items {
			if v.Role == appRuntime.RoleLogin && v.Running {
				writers++
				replacement = v
			}
		}
		if writers != 1 {
			t.Fatalf("running authorization writers=%d", writers)
		}
		if _, e = rt.Inspect(ctx, old.ContainerID); errors.Is(e, appRuntime.ErrSandboxContainerMissing) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("predecessor not retired")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if replacement.ContainerID == old.ContainerID {
		t.Fatal("historical owner was not replaced")
	}
	previousInstance := current.Integrations.Codex.InstanceID
	shutdown, cancel = context.WithTimeout(ctx, 20*time.Second)
	if err := service.Shutdown(shutdown); err != nil {
		t.Fatal(err)
	}
	cancel()
	explicitOld := cloneHistoricalCodexOwner(t, ctx, rt, provider.client, replacement, "historical-explicit-contract")
	saved, err := credentialService.Get(ctx, login.Owner.ID, "codex", "connection")
	if err != nil {
		t.Fatal(err)
	}
	var retained map[string]any
	if err = json.Unmarshal(saved, &retained); err != nil {
		t.Fatal(err)
	}
	retained["revision"] = retained["revision"].(float64) + 1
	retained["container_id"], retained["session_id"], retained["operation_id"], retained["spec_fingerprint"] = explicitOld.ContainerID, explicitOld.SessionID, explicitOld.OperationID, explicitOld.SpecFingerprint
	retained["runtime_incarnation"] = ""
	retained["health"] = nil
	saved, _ = json.Marshal(retained)
	if _, err := credentialService.Put(ctx, login.Owner.ID, "codex", "connection", saved); err != nil {
		t.Fatal(err)
	}
	newService(5)
	deadline = time.Now().Add(60 * time.Second)
	for {
		decodeResponse(t, ownerAPIRequest(t, server.URL, login.Token, http.MethodGet, "/api/v1/integrations", http.StatusOK), &current)
		if current.Integrations.Codex.State == "connected" && current.Integrations.Codex.InstanceID != "" && current.Integrations.Codex.InstanceID != previousInstance {
			if _, e := rt.Inspect(ctx, explicitOld.ContainerID); errors.Is(e, appRuntime.ErrSandboxContainerMissing) {
				break
			}
		}
		if time.Now().After(deadline) || current.Integrations.Codex.Reason == "owner_recovery_blocked" {
			t.Fatalf("second recovery did not converge: %+v", current.Integrations.Codex)
		}
		time.Sleep(50 * time.Millisecond)
	}
	items, err := rt.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writers := 0
	for _, v := range items {
		if v.Role == appRuntime.RoleLogin && v.Running {
			writers++
			replacement = v
		}
	}
	if writers != 1 {
		t.Fatalf("second recovery authorized duplicate writers: %d", writers)
	}
	bridge, err := rt.OpenAgent(ctx, replacement)
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	replacement.RuntimeIncarnation = bridge.Identity().Incarnation
	if replacement.RuntimeIncarnation == "" || replacement.RuntimeIncarnation != current.Integrations.Codex.InstanceID {
		t.Fatal("replacement handshake does not match delivered instance")
	}
	t.Log("PANDBOX_CI_PASS:codex-owner-recovery-repeat-single-writer")
	adopted, err := rt.AdoptCodexOwnerHome(ctx, replacement, "e2e-owner-generation")
	if err != nil || adopted.Volume != home.Volume {
		t.Fatal("private home identity changed", err)
	}
	after, err := appRuntime.RunManaged(ctx, rt, replacement, appRuntime.RunRequest{ContainerID: replacement.ContainerID, Argv: []string{"sha256sum", "/home/sandbox/.codex-owner/auth.json"}, WorkingDir: "/home/sandbox", Timeout: 10 * time.Second})
	if err != nil || !bytes.Equal(before.Stdout, after.Stdout) {
		t.Fatal("replacement changed valid saved credential bytes", err)
	}
	streamCtx, stopStream := context.WithTimeout(ctx, 10*time.Second)
	defer stopStream()
	delivered := false
	for !delivered {
		frame, e := subscription.Next(streamCtx)
		if e != nil {
			t.Fatal(e)
		}
		delivered = bytes.Contains(frame, []byte(`"instance_id":"`+current.Integrations.Codex.InstanceID+`"`)) && bytes.Contains(frame, []byte(`"state":"connected"`))
	}
	t.Log("PANDBOX_CI_PASS:codex-owner-recovery-workspace")
	for _, consumer := range consumers {
		result, e := appRuntime.RunManaged(ctx, rt, consumer, appRuntime.RunRequest{ContainerID: consumer.ContainerID, Argv: []string{"codex", "exec", "--skip-git-repo-check", "--ephemeral", "--json", "--sandbox", "read-only", "-C", "/workspace/repo", "Reply with projection-ok consumer-0."}, WorkingDir: "/workspace/repo", Timeout: 30 * time.Second})
		if e != nil || result.ExitCode != 0 || !bytes.Contains(result.Stdout, []byte("projection-ok")) {
			t.Fatal("existing consumer failed after replacement", e)
		}
	}
	if err := provider.control(ctx, "reject-current"); err != nil {
		t.Fatal(err)
	}
	if status := checkCodexAuthOwner(t, ctx, bridge); status.State != "connected" {
		t.Fatalf("post-replacement refresh=%+v", status)
	}
	if provider.state(t, ctx).RefreshCalls != 3 {
		t.Fatal("sole replacement did not refresh through official Codex")
	}
	t.Log("PANDBOX_CI_PASS:codex-owner-recovery-saved-home-and-refresh")
	if err := provider.control(ctx, "reject-all"); err != nil {
		t.Fatal(err)
	}
	// Official Codex completes account/read even when this refresh response is
	// invalid_grant. Without a changed file or an exposed RPC cause, preserve
	// the existing unknown verdict rather than inventing authorization loss.
	if status := checkCodexAuthOwner(t, ctx, bridge); status.State != "unavailable" || status.Reason != "refresh_unconfirmed" {
		t.Fatalf("opaque refresh failure=%+v", status)
	}
	if err := provider.control(ctx, "reject-after-refresh"); err != nil {
		t.Fatal(err)
	}
	// A changed durable credential followed by an explicit protected-endpoint
	// rejection is observable evidence for the existing permanent verdict.
	if status := checkCodexAuthOwner(t, ctx, bridge); status.State != "reconnect_required" || status.Reason != "authorization_rejected" {
		t.Fatalf("genuine provider rejection=%+v", status)
	}
	if err := service.Disconnect(ctx, login.Owner.ID, "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.client.VolumeInspect(ctx, home.Volume, client.VolumeInspectOptions{}); err == nil {
		t.Fatal("explicit Disconnect retained private credential store")
	}
	if deviceBoundary.attempted.Load() {
		t.Fatal("recovery attempted device login")
	}
	for _, request := range provider.state(t, ctx).Requests {
		if strings.Contains(request, "device") {
			t.Fatal("recovery requested another device login")
		}
	}
	t.Log("PANDBOX_CI_PASS:codex-owner-recovery-no-device-login-cleanup")
}

type recoveringProviderBoundary struct {
	url, host string
	attempted atomic.Bool
}

func (b *recoveringProviderBoundary) CodexLoginAgentEnvironment() []string {
	return []string{"PANDBOX_RUNTIME_CODEX_REFRESH_TOKEN_URL_OVERRIDE=" + b.url + "/oauth/token", "PANDBOX_RUNTIME_CODEX_AUTH_NO_PROXY=" + b.host + ",127.0.0.1,localhost"}
}
func (b *recoveringProviderBoundary) DeviceLogin(context.Context, appRuntime.SandboxRuntime, appRuntime.AgentRuntime, appRuntime.Sandbox, string, io.Writer, io.Writer) (appRuntime.RunResult, error) {
	b.attempted.Store(true)
	return appRuntime.RunResult{}, errors.New("accepted recovery must not start device login")
}
func (b *recoveringProviderBoundary) VerifyLogin(context.Context, appRuntime.SandboxRuntime, appRuntime.AgentRuntime, appRuntime.Sandbox, string) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, errors.New("accepted recovery must verify through the auth-owner")
}

// Establish historical metadata using the real trusted graph and the same
// volume references. No credential bytes leave the private volume.
func cloneHistoricalCodexOwner(t *testing.T, ctx context.Context, rt *dockerRuntime.Runtime, docker *client.Client, source appRuntime.Sandbox, contract string) appRuntime.Sandbox {
	t.Helper()
	original, err := docker.ContainerInspect(ctx, source.ContainerID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.StopCodexOwner(ctx, source); err != nil {
		t.Fatal(err)
	}
	id, op := appRuntime.NewRequestID("historical-owner"), appRuntime.NewRequestID("historical-operation")
	config := *original.Container.Config
	host := *original.Container.HostConfig
	config.Labels = map[string]string{}
	for k, v := range original.Container.Config.Labels {
		config.Labels[k] = v
	}
	for k, v := range ciResourceLabels(t) {
		config.Labels[k] = v
	}
	config.Labels["io.pandbox.session-id"] = id
	config.Labels["io.pandbox.operation-id"] = op
	config.Labels["io.pandbox.spec-fingerprint"] = strings.Repeat("d", 64)
	// Docker merges absent keys from image labels. An explicit empty value
	// models historical missing metadata without inheriting today's contract.
	config.Labels["io.pandbox.runtime.contract"] = contract
	config.Labels["io.pandbox.runtime.build"] = "historical"
	config.Env = append([]string(nil), config.Env...)
	for i, v := range config.Env {
		if strings.HasPrefix(v, "PANDBOX_SESSION_ID=") {
			config.Env[i] = "PANDBOX_SESSION_ID=" + id
		}
	}
	config.Volumes = nil
	host.Mounts = nil
	host.VolumesFrom = nil
	host.RestartPolicy = containertypes.RestartPolicy{Name: containertypes.RestartPolicyUnlessStopped}
	for _, m := range original.Container.Mounts {
		if string(m.Type) != "volume" {
			t.Fatal("unexpected non-volume fixture mount")
		}
		host.Mounts = append(host.Mounts, mounttypes.Mount{Type: mounttypes.TypeVolume, Source: m.Name, Target: m.Destination, ReadOnly: !m.RW})
	}
	created, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{Name: "pandbox-" + id, Config: &config, HostConfig: &host})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = docker.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: false})
	})
	if _, err := docker.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := docker.ContainerRemove(ctx, source.ContainerID, client.ContainerRemoveOptions{RemoveVolumes: false}); err != nil {
		t.Fatal(err)
	}
	historical, err := rt.Inspect(ctx, created.ID)
	if err != nil || historical.RuntimeContract != contract {
		t.Fatal("historical fixture identity", err)
	}
	return historical
}
