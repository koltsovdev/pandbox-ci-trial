//go:build e2e

package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/koltsovdev/pandbox/internal/installation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
)

const crashWorkerEnvironment = "PANDBOX_LIFECYCLE_CRASH_WORKER"

// TestLifecycleCrashWindowRecovery runs the controller in a real subprocess
// against MongoDB and Docker. Each case kills that process after an external
// side effect and before its durable receipt, then lets a new manager recover
// the same installation. This is intentionally separate from in-process
// fault-injection tests: process death is the behavior under test.
func TestLifecycleCrashWindowRecovery(t *testing.T) {
	if os.Getenv(crashWorkerEnvironment) != "" {
		runLifecycleCrashWorker(t)
		return
	}
	baseURI := os.Getenv("MONGO_TEST_URI")
	baseImage := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	codexImage := os.Getenv("PANDBOX_TEST_CODEX_IMAGE")
	gitLabCLIImage := os.Getenv("PANDBOX_TEST_GITLAB_CLI_IMAGE")
	if baseURI == "" || baseImage == "" || codexImage == "" || gitLabCLIImage == "" {
		if os.Getenv("REQUIRE_MONGO") != "" {
			t.Fatal("crash-window E2E requires MongoDB and all sandbox/tool images")
		}
		t.Skip("crash-window E2E prerequisites are unavailable")
	}
	windows := []string{"workspace_created", "initial_start", "clone_running", "checkout_published", "deletion_in_progress"}
	for _, window := range windows {
		t.Run(window, func(t *testing.T) {
			runCrashWindow(t, baseURI, baseImage, codexImage, gitLabCLIImage, window)
		})
	}
	t.Run("normal_create_with_periodic_scan", func(t *testing.T) {
		runCrashWindowWithoutKill(t, baseURI, baseImage, codexImage, gitLabCLIImage)
	})
}

func runCrashWindow(t *testing.T, baseURI, baseImage, codexImage, gitLabCLIImage, window string) {
	t.Helper()
	parsed, err := url.Parse(baseURI)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_crash_%s_%d", strings.ReplaceAll(window, "_", ""), time.Now().UnixNano())
	uri := parsed.String()
	registerCrashCleanup(t, uri)
	directory := t.TempDir()
	barrier := filepath.Join(directory, "barrier")
	result := filepath.Join(directory, "result.json")
	environment := []string{
		crashWorkerEnvironment + "=1", "PANDBOX_CRASH_MONGO_URI=" + uri,
		"PANDBOX_CRASH_BASE_IMAGE=" + baseImage, "PANDBOX_CRASH_CODEX_IMAGE=" + codexImage,
		"PANDBOX_CRASH_GLAB_IMAGE=" + gitLabCLIImage, "PANDBOX_CRASH_BARRIER=" + barrier,
		"PANDBOX_CRASH_RESULT=" + result,
	}

	var sessionID string
	if window == "deletion_in_progress" {
		runWorkerToCompletion(t, append(environment, "PANDBOX_CRASH_ACTION=create", "PANDBOX_CRASH_WINDOW="))
		sessionID = readCrashResult(t, result).SessionID
		_ = os.Remove(result)
	}
	workerEnvironment := append(environment, "PANDBOX_CRASH_WINDOW="+window)
	if window == "deletion_in_progress" {
		workerEnvironment = append(workerEnvironment, "PANDBOX_CRASH_ACTION=delete", "PANDBOX_CRASH_SESSION_ID="+sessionID)
	} else {
		workerEnvironment = append(workerEnvironment, "PANDBOX_CRASH_ACTION=create")
	}
	command := crashWorkerCommand(workerEnvironment)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_, _ = command.Process.Wait()
		}
	})
	waitForFile(t, barrier, 90*time.Second)
	checkpoint := loadOnlyCrashSession(t, uri)
	evidence := readCrashEvidence(t, barrier)
	if window == "clone_running" {
		assertCrashInitializerStillRunning(t, uri, checkpoint, evidence)
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = command.Process.Wait()
	expireCrashLease(t, uri)
	if sessionID == "" {
		sessionID = loadOnlyCrashSession(t, uri).ID
	}
	_ = os.Remove(barrier)
	runWorkerToCompletion(t, append(environment, "PANDBOX_CRASH_ACTION=recover", "PANDBOX_CRASH_WINDOW=", "PANDBOX_CRASH_SESSION_ID="+sessionID))
	got := readCrashResult(t, result)
	want := session.StateReady
	if window == "deletion_in_progress" {
		want = session.StateDeleted
	}
	if got.Status != want {
		if got.ContainerID != "" {
			capture, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			logs, logErr := exec.CommandContext(capture, "docker", "logs", "--tail", "80", got.ContainerID).CombinedOutput()
			t.Logf("owned crash fixture bootstrap evidence: %s (capture=%v)", logs, logErr)
		}
		t.Fatalf("recovered status=%s failure=%q, want %s", got.Status, got.Failure, want)
	}
	assertCrashContinuity(t, checkpoint, evidence, got, window)
	if window == "clone_running" || window == "checkout_published" {
		assertCrashInitializerIdentity(t, uri, got, evidence)
	}
	assertSingleCrashResources(t, uri, sessionID, window == "deletion_in_progress")
}

func runCrashWindowWithoutKill(t *testing.T, baseURI, baseImage, codexImage, gitLabCLIImage string) {
	t.Helper()
	parsed, err := url.Parse(baseURI)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_crash_scan_%d", time.Now().UnixNano())
	registerCrashCleanup(t, parsed.String())
	directory := t.TempDir()
	result := filepath.Join(directory, "result.json")
	environment := []string{
		crashWorkerEnvironment + "=1", "PANDBOX_CRASH_MONGO_URI=" + parsed.String(),
		"PANDBOX_CRASH_BASE_IMAGE=" + baseImage, "PANDBOX_CRASH_CODEX_IMAGE=" + codexImage,
		"PANDBOX_CRASH_GLAB_IMAGE=" + gitLabCLIImage, "PANDBOX_CRASH_BARRIER=" + filepath.Join(directory, "unused"),
		"PANDBOX_CRASH_RESULT=" + result, "PANDBOX_CRASH_ACTION=create", "PANDBOX_CRASH_WINDOW=",
	}
	runWorkerToCompletion(t, environment)
	got := readCrashResult(t, result)
	if got.Status != session.StateReady || got.ContainerID == "" {
		t.Fatalf("create with concurrent periodic scan=%+v", got)
	}
	assertSingleCrashResources(t, parsed.String(), got.SessionID, false)
}

type crashResult struct {
	SessionID              string        `json:"session_id"`
	Status                 session.State `json:"status"`
	Failure                string        `json:"failure"`
	ContainerID            string        `json:"container_id"`
	RuntimeIncarnation     string        `json:"runtime_incarnation"`
	ProvisionOperationID   string        `json:"provision_operation_id"`
	PreparationExecutionID string        `json:"preparation_execution_id"`
	SpecFingerprint        string        `json:"spec_fingerprint"`
}

type crashBarrierEvidence struct {
	Window             string `json:"window"`
	ContainerID        string `json:"container_id,omitempty"`
	ExecutionID        string `json:"execution_id,omitempty"`
	ExecutionStatus    string `json:"execution_status,omitempty"`
	RuntimeIncarnation string `json:"runtime_incarnation,omitempty"`
	SupervisorPID      int    `json:"supervisor_pid,omitempty"`
	PayloadPID         int    `json:"payload_pid,omitempty"`
	EverStarted        bool   `json:"ever_started,omitempty"`
}

func crashWorkerCommand(extra []string) *exec.Cmd {
	command := exec.Command(os.Args[0], "-test.run=^TestLifecycleCrashWindowRecovery$", "-test.v")
	command.Env = append(os.Environ(), extra...)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	return command
}

func runWorkerToCompletion(t *testing.T, environment []string) {
	t.Helper()
	command := crashWorkerCommand(environment)
	if err := command.Run(); err != nil {
		t.Fatalf("lifecycle worker: %v", err)
	}
}

func runLifecycleCrashWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, err := mongodb.Connect(ctx, os.Getenv("PANDBOX_CRASH_MONGO_URI"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	manager, err := installation.Acquire(ctx, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if err := store.SetMutationContext(manager.MutationContext()); err != nil {
		t.Fatal(err)
	}
	if err := store.Initialize(manager.MutationContext()); err != nil {
		t.Fatal(err)
	}
	seedReadyDefaultE2E(t, manager.MutationContext(), store, os.Getenv("PANDBOX_CRASH_BASE_IMAGE"), os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE"))
	prepareCIAuthVolume(t, manager.InstallationID())
	base, err := dockerRuntime.OpenWithMutationContext(manager.MutationContext(), manager.InstallationID(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	base.SetManagerAuthorityProvider(manager.Authority)
	defer base.Close()
	runtime := &crashBarrierRuntime{Runtime: base, window: os.Getenv("PANDBOX_CRASH_WINDOW"), barrier: os.Getenv("PANDBOX_CRASH_BARRIER")}
	resolver := e2eImages{image: os.Getenv("PANDBOX_CRASH_BASE_IMAGE")}
	planner := crashWorkspacePlanner{}
	service, err := session.NewServiceWithMutationContext(manager.MutationContext(), store, runtime, planner, resolver, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller, err := session.NewController(manager.MutationContext(), int64(manager.Generation()), store, runtime, runtime, planner, resolver, session.ControllerConfig{Workers: 1, QueueItems: 16, ScanPage: 16, ScanEvery: 20 * time.Millisecond}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetController(controller); err != nil {
		t.Fatal(err)
	}
	controller.Start()
	defer controller.Close()

	action := os.Getenv("PANDBOX_CRASH_ACTION")
	sessionID := os.Getenv("PANDBOX_CRASH_SESSION_ID")
	switch action {
	case "create":
		request := session.CreateRequest{OwnerID: "owner", IdempotencyKey: "crash-window-session", ProfileID: "default", ProfileRevision: 1}
		if runtime.window == "clone_running" || runtime.window == "checkout_published" {
			request.RepositoryID = "42"
			request.Capabilities = []string{"gitlab"}
		}
		record, createErr := service.Create(ctx, request)
		if createErr != nil {
			t.Fatal(createErr)
		}
		sessionID = record.ID
	case "delete":
		if _, err := service.Delete(ctx, "owner", sessionID, true); err != nil && !errors.Is(err, session.ErrOperationPending) {
			t.Fatal(err)
		}
	case "recover":
		// The scanner owns recovery. Polling only observes its durable result.
	default:
		t.Fatalf("unknown crash worker action %q", action)
	}
	deadline := time.Now().Add(150 * time.Second)
	for {
		record, loadErr := store.SessionByID(ctx, sessionID)
		if loadErr == nil && (record.Status == session.StateReady || record.Status == session.StateDeleted || record.Status == session.StateFailed) {
			if record.Status == session.StateFailed && record.Lifecycle.Provision.Spec.Preparation.ExecutionID != "" {
				fmt.Fprintf(os.Stderr, "initializer diagnostics: %s\n", crashExecutionDiagnostics(ctx, runtime, record))
			}
			writeCrashResult(t, crashResult{SessionID: record.ID, Status: record.Status, Failure: record.Failure, ContainerID: record.ContainerID, RuntimeIncarnation: record.RuntimeIncarnation, ProvisionOperationID: record.Lifecycle.Provision.OperationID, PreparationExecutionID: record.Lifecycle.Provision.Spec.Preparation.ExecutionID, SpecFingerprint: record.Lifecycle.Provision.Spec.Fingerprint})
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s did not converge: %v", sessionID, loadErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type crashWorkspacePlanner struct{}

func (crashWorkspacePlanner) Prepare(context.Context, session.Record) error { return nil }
func (crashWorkspacePlanner) MaterializeWorkspace(context.Context, session.Record, session.PreparationPlan) (session.MaterializedWorkspace, error) {
	return session.MaterializedWorkspace{}, nil
}
func (crashWorkspacePlanner) BuildPreparationPlan(_ context.Context, record session.Record) (session.PreparationPlan, error) {
	if record.RepositoryID == "" {
		return session.PreparationPlan{}, nil
	}
	return session.PreparationPlan{RepositoryID: record.RepositoryID, CloneURL: "https://github.com/octocat/Hello-World.git", DefaultBranch: "master"}, nil
}

type crashBarrierRuntime struct {
	*dockerRuntime.Runtime
	window  string
	barrier string
}

func (r *crashBarrierRuntime) stopAt(name string, details any) {
	if r.window != name {
		return
	}
	encoded, _ := json.Marshal(details)
	if err := publishCrashBarrier(r.barrier, bytes.NewReader(encoded)); err != nil {
		panic(err)
	}
	select {}
}

// Publish only a complete checkpoint: the parent treats existence as readiness.
func publishCrashBarrier(name string, data io.Reader) error {
	file, err := os.CreateTemp(filepath.Dir(name), ".crash-barrier-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := io.Copy(file, data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), name)
}

func (r *crashBarrierRuntime) EnsureWorkspace(ctx context.Context, spec appRuntime.WorkspaceSpec) (appRuntime.ProvisioningResult, error) {
	result, err := r.Runtime.EnsureWorkspace(ctx, spec)
	if err == nil && result.Outcome == appRuntime.OutcomeConfirmed {
		r.stopAt("workspace_created", crashBarrierEvidence{Window: "workspace_created", ContainerID: result.Sandbox.ContainerID})
	}
	return result, err
}
func (r *crashBarrierRuntime) EnsureInitialWorkspaceStart(ctx context.Context, expected appRuntime.Sandbox, identity appRuntime.OperationIdentity) (appRuntime.ProvisioningResult, error) {
	result, err := r.Runtime.EnsureInitialWorkspaceStart(ctx, expected, identity)
	if err == nil && result.Outcome == appRuntime.OutcomeConfirmed {
		r.stopAt("initial_start", crashBarrierEvidence{Window: "initial_start", ContainerID: expected.ContainerID, EverStarted: result.Sandbox.EverStarted})
	}
	return result, err
}
func (r *crashBarrierRuntime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.Runtime.OpenAgent(ctx, expected)
	if err != nil {
		return nil, err
	}
	return &crashBarrierBridge{AgentBridge: bridge, runtime: r}, nil
}
func (r *crashBarrierRuntime) ReadFile(ctx context.Context, expected appRuntime.Sandbox, name string, limit int64) ([]byte, error) {
	content, err := r.Runtime.ReadFile(ctx, expected, name, limit)
	if err == nil && strings.HasSuffix(name, "/.git/pandbox-provisioning.json") {
		evidence := r.runtimeExecutionEvidence(ctx, expected, "pandbox-init-"+expected.SessionID)
		evidence.Window, evidence.ContainerID = "checkout_published", expected.ContainerID
		r.stopAt("checkout_published", evidence)
	}
	return content, err
}

func (r *crashBarrierRuntime) runtimeExecutionEvidence(ctx context.Context, expected appRuntime.Sandbox, executionID string) crashBarrierEvidence {
	bridge, err := r.Runtime.OpenAgent(ctx, expected)
	if err != nil {
		return crashBarrierEvidence{ExecutionID: executionID, RuntimeIncarnation: expected.RuntimeIncarnation}
	}
	defer bridge.Close()
	requestID := appRuntime.NewRequestID("crash-evidence")
	if err := bridge.Send(ctx, map[string]any{"type": "execution.inspect", "request_id": requestID, "runtime_incarnation": expected.RuntimeIncarnation, "execution_id": executionID}); err != nil {
		return crashBarrierEvidence{ExecutionID: executionID, RuntimeIncarnation: expected.RuntimeIncarnation}
	}
	var response struct {
		appRuntime.AgentMessage
		Execution struct {
			ID                 string `json:"id"`
			Status             string `json:"status"`
			RuntimeIncarnation string `json:"runtime_incarnation"`
			SupervisorPID      int    `json:"supervisor_pid"`
			PayloadPID         int    `json:"payload_pid"`
		} `json:"execution"`
	}
	for {
		if err := bridge.Receive(ctx, &response); err != nil {
			return crashBarrierEvidence{ExecutionID: executionID, RuntimeIncarnation: expected.RuntimeIncarnation}
		}
		if !appRuntime.IsAgentReply(requestID, response.AgentMessage) {
			continue
		}
		if response.Execution.ID == executionID {
			return crashBarrierEvidence{ExecutionID: response.Execution.ID, ExecutionStatus: response.Execution.Status, RuntimeIncarnation: response.Execution.RuntimeIncarnation, SupervisorPID: response.Execution.SupervisorPID, PayloadPID: response.Execution.PayloadPID}
		}
		return crashBarrierEvidence{ExecutionID: executionID, RuntimeIncarnation: expected.RuntimeIncarnation}
	}
}
func (r *crashBarrierRuntime) Delete(ctx context.Context, expected appRuntime.Sandbox) error {
	err := r.Runtime.Delete(ctx, expected)
	if err == nil && expected.Role == appRuntime.RoleWorkspace {
		r.stopAt("deletion_in_progress", crashBarrierEvidence{Window: "deletion_in_progress", ContainerID: expected.ContainerID, RuntimeIncarnation: expected.RuntimeIncarnation})
	}
	return err
}

type crashBarrierBridge struct {
	appRuntime.AgentBridge
	runtime *crashBarrierRuntime
}

func (b *crashBarrierBridge) Send(ctx context.Context, value any) error {
	return b.AgentBridge.Send(ctx, value)
}

func (b *crashBarrierBridge) Receive(ctx context.Context, destination any) error {
	if err := b.AgentBridge.Receive(ctx, destination); err != nil {
		return err
	}
	if b.runtime.window != "clone_running" {
		return nil
	}
	encoded, _ := json.Marshal(destination)
	var message struct {
		Type      string `json:"type"`
		Execution struct {
			ID                 string `json:"id"`
			Status             string `json:"status"`
			RuntimeIncarnation string `json:"runtime_incarnation"`
			SupervisorPID      int    `json:"supervisor_pid"`
			PayloadPID         int    `json:"payload_pid"`
		} `json:"execution"`
	}
	_ = json.Unmarshal(encoded, &message)
	if message.Type == "execution.start.result" && strings.HasPrefix(message.Execution.ID, "pandbox-init-") && message.Execution.Status == "running" && message.Execution.SupervisorPID > 0 && message.Execution.PayloadPID > 0 {
		b.runtime.stopAt("clone_running", crashBarrierEvidence{Window: "clone_running", ExecutionID: message.Execution.ID, ExecutionStatus: message.Execution.Status, RuntimeIncarnation: message.Execution.RuntimeIncarnation, SupervisorPID: message.Execution.SupervisorPID, PayloadPID: message.Execution.PayloadPID})
	}
	return nil
}

func crashExecutionDiagnostics(ctx context.Context, runtime appRuntime.AgentRuntime, record session.Record) string {
	bridge, err := runtime.OpenAgent(ctx, record.RuntimeIdentity())
	if err != nil {
		return "open agent: " + err.Error()
	}
	defer bridge.Close()
	requestID := appRuntime.NewRequestID("crash-diagnostics")
	if err := bridge.Send(ctx, map[string]any{"type": "execution.subscribe", "request_id": requestID, "runtime_incarnation": record.RuntimeIncarnation, "execution_id": record.Lifecycle.Provision.Spec.Preparation.ExecutionID, "after_cursor": 0}); err != nil {
		return "subscribe: " + err.Error()
	}
	for {
		var response struct {
			appRuntime.AgentMessage
			Output struct {
				Chunks []struct {
					Stream string `json:"stream"`
					Data   string `json:"data"`
				} `json:"chunks"`
			} `json:"output"`
		}
		if err := bridge.Receive(ctx, &response); err != nil {
			return "receive: " + err.Error()
		}
		if !appRuntime.IsAgentReply(requestID, response.AgentMessage) {
			continue
		}
		var output strings.Builder
		for _, chunk := range response.Output.Chunks {
			decoded, decodeErr := base64.StdEncoding.DecodeString(chunk.Data)
			if decodeErr != nil {
				fmt.Fprintf(&output, "[%s invalid base64: %v]", chunk.Stream, decodeErr)
				continue
			}
			fmt.Fprintf(&output, "[%s] %s", chunk.Stream, decoded)
		}
		return output.String()
	}
}

func waitForFile(t *testing.T, name string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(name); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for crash barrier %s", name)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func readCrashResult(t *testing.T, name string) crashResult {
	t.Helper()
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var result crashResult
	if err := json.Unmarshal(content, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func readCrashEvidence(t *testing.T, name string) crashBarrierEvidence {
	t.Helper()
	content, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var evidence crashBarrierEvidence
	if err := json.Unmarshal(content, &evidence); err != nil {
		t.Fatal(err)
	}
	if evidence.Window == "" {
		t.Fatal("crash barrier did not publish its reached window")
	}
	return evidence
}

func assertCrashContinuity(t *testing.T, before session.Record, evidence crashBarrierEvidence, after crashResult, window string) {
	t.Helper()
	if evidence.Window != window {
		t.Fatalf("barrier window=%q, want %q", evidence.Window, window)
	}
	if after.ProvisionOperationID != before.Lifecycle.Provision.OperationID || after.SpecFingerprint != before.Lifecycle.Provision.Spec.Fingerprint {
		t.Fatalf("provisioning identity changed: before operation=%q fingerprint=%q after operation=%q fingerprint=%q", before.Lifecycle.Provision.OperationID, before.Lifecycle.Provision.Spec.Fingerprint, after.ProvisionOperationID, after.SpecFingerprint)
	}
	if before.Lifecycle.Provision.Spec.Preparation.ExecutionID != "" && after.PreparationExecutionID != before.Lifecycle.Provision.Spec.Preparation.ExecutionID {
		t.Fatalf("initializer execution changed: before=%q after=%q", before.Lifecycle.Provision.Spec.Preparation.ExecutionID, after.PreparationExecutionID)
	}
	if before.RuntimeIncarnation != "" && after.RuntimeIncarnation != before.RuntimeIncarnation {
		t.Fatalf("runtime incarnation changed: before=%q after=%q", before.RuntimeIncarnation, after.RuntimeIncarnation)
	}
	if window == "deletion_in_progress" {
		if after.ContainerID != before.ContainerID || after.ContainerID != evidence.ContainerID {
			t.Fatalf("deleted session lost its audit identity: before=%q evidence=%q after=%q", before.ContainerID, evidence.ContainerID, after.ContainerID)
		}
		return
	}
	wantContainer := before.ContainerID
	if wantContainer == "" {
		wantContainer = evidence.ContainerID
	}
	if wantContainer == "" {
		t.Fatal("checkpoint did not capture a concrete external identity")
	}
	if wantContainer != "" && after.ContainerID != wantContainer {
		t.Fatalf("workspace was replaced: before=%q after=%q", wantContainer, after.ContainerID)
	}
	switch window {
	case "initial_start":
		if !evidence.EverStarted {
			t.Fatalf("initial-start barrier was reached before Docker confirmed start: %+v", evidence)
		}
	case "clone_running":
		if evidence.ExecutionID != before.Lifecycle.Provision.Spec.Preparation.ExecutionID || evidence.ExecutionStatus != "running" || evidence.SupervisorPID <= 0 || evidence.PayloadPID <= 0 {
			t.Fatalf("clone barrier did not capture a live initializer: %+v", evidence)
		}
	}
}

func assertCrashInitializerIdentity(t *testing.T, uri string, after crashResult, before crashBarrierEvidence) {
	t.Helper()
	if before.ExecutionID == "" || before.SupervisorPID <= 0 || before.PayloadPID <= 0 {
		t.Fatalf("crash checkpoint lacks a live initializer identity: %+v", before)
	}
	store, err := mongodb.Connect(context.Background(), uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	installationID, err := store.InstallationID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dockerRuntime.Open(installationID, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	runtime.SetDeletedFilesRepository(store)
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	expected := appRuntime.Sandbox{
		ContainerID:        after.ContainerID,
		SessionID:          after.SessionID,
		Role:               appRuntime.RoleWorkspace,
		RuntimeIncarnation: after.RuntimeIncarnation,
	}
	evidence := (&crashBarrierRuntime{Runtime: runtime}).runtimeExecutionEvidence(ctx, expected, before.ExecutionID)
	if evidence.ExecutionID != before.ExecutionID {
		t.Fatalf("initializer %q disappeared after recovery: %+v", before.ExecutionID, evidence)
	}
	if evidence.RuntimeIncarnation != before.RuntimeIncarnation {
		t.Fatalf("initializer runtime incarnation changed: before=%q after=%q", before.RuntimeIncarnation, evidence.RuntimeIncarnation)
	}
	if evidence.SupervisorPID != before.SupervisorPID || evidence.PayloadPID != before.PayloadPID {
		t.Fatalf("initializer was started again: before supervisor/payload=%d/%d after=%d/%d", before.SupervisorPID, before.PayloadPID, evidence.SupervisorPID, evidence.PayloadPID)
	}
}

func assertCrashInitializerStillRunning(t *testing.T, uri string, record session.Record, before crashBarrierEvidence) {
	t.Helper()
	if before.ExecutionID == "" || before.SupervisorPID <= 0 || before.PayloadPID <= 0 {
		t.Fatalf("clone checkpoint lacks a live initializer identity: %+v", before)
	}
	store, err := mongodb.Connect(context.Background(), uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	installationID, err := store.InstallationID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dockerRuntime.Open(installationID, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	runtime.SetDeletedFilesRepository(store)
	defer runtime.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	evidence := (&crashBarrierRuntime{Runtime: runtime}).runtimeExecutionEvidence(ctx, record.RuntimeIdentity(), before.ExecutionID)
	if evidence.ExecutionStatus != "running" || evidence.SupervisorPID != before.SupervisorPID || evidence.PayloadPID != before.PayloadPID {
		t.Fatalf("initializer was not still running at SIGKILL checkpoint: before=%+v observed=%+v", before, evidence)
	}
}

func writeCrashResult(t *testing.T, result crashResult) {
	t.Helper()
	encoded, _ := json.Marshal(result)
	if err := os.WriteFile(os.Getenv("PANDBOX_CRASH_RESULT"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func expireCrashLease(t *testing.T, uri string) {
	t.Helper()
	parsed, _ := url.Parse(uri)
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	if _, err := client.Database(strings.TrimPrefix(parsed.Path, "/")).Collection(mongodb.ManagerLocksCollection).UpdateOne(context.Background(), bson.M{"_id": "manager"}, bson.M{"$set": bson.M{"expires_at": time.Unix(0, 0).UTC()}}); err != nil {
		t.Fatal(err)
	}
}

func loadOnlyCrashSession(t *testing.T, uri string) session.Record {
	t.Helper()
	store, err := mongodb.Connect(context.Background(), uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	records, err := store.ListRecoverableSessions(context.Background())
	if err != nil || len(records) != 1 {
		t.Fatalf("recoverable sessions=%d error=%v", len(records), err)
	}
	return records[0]
}

func assertSingleCrashResources(t *testing.T, uri, sessionID string, deleted bool) {
	t.Helper()
	store, err := mongodb.Connect(context.Background(), uri)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(context.Background())
	installationID, err := store.InstallationID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dockerRuntime.Open(installationID, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	runtime.SetDeletedFilesRepository(store)
	defer runtime.Close()
	items, err := runtime.ListManaged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	var owned []appRuntime.Sandbox
	for _, item := range items {
		if item.SessionID == sessionID {
			count++
			owned = append(owned, item)
		}
	}
	if (!deleted && count != 1) || (deleted && count != 0) {
		t.Fatalf("managed resources for session=%d deleted=%v", count, deleted)
	}
	for _, item := range owned {
		if err := runtime.Delete(context.Background(), item); err != nil {
			t.Errorf("cleanup crash-window resource %s: %v", item.ContainerID, err)
		}
	}
}

func registerCrashCleanup(t *testing.T, uri string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := mongodb.Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	installation, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dockerRuntime.Open(installation, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	runtime.SetDeletedFilesRepository(store)
	t.Cleanup(func() { _ = runtime.Close() })
	retainedfiles.Register(t, store, installation)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		items, err := runtime.ListManaged(cleanup)
		if err != nil {
			t.Error(err)
			return
		}
		for _, item := range items {
			if err := runtime.Delete(cleanup, item); err != nil {
				t.Errorf("cleanup crashed fixture container %s: %v", item.ContainerID, err)
			}
		}
	})
}
