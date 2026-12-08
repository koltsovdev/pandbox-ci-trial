//go:build e2e

package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/installation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	terminalDomain "github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
	"github.com/moby/moby/client"
)

type runtimeLossE2ERecovery struct {
	terminal   *terminalDomain.Service
	executions *execution.Service
}

func (r runtimeLossE2ERecovery) EnsureRecovered(ctx context.Context, record session.Record, _ int64) error {
	if err := r.terminal.RecoverSession(ctx, record); err != nil {
		return fmt.Errorf("recover terminal: %w", err)
	}
	if err := r.executions.RecoverSession(ctx, record); err != nil {
		return fmt.Errorf("recover executions: %w", err)
	}
	return nil
}

func TestReadyRuntimeStopPublishesLossAndReleasesExecutionCapacity(t *testing.T) {
	baseURI, image := os.Getenv("MONGO_TEST_URI"), os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	if baseURI == "" || image == "" {
		t.Skip("MONGO_TEST_URI and PANDBOX_TEST_SANDBOX_IMAGE are required")
	}
	parsed, err := url.Parse(baseURI)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = fmt.Sprintf("/pandbox_runtime_loss_e2e_%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	store, err := mongodb.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		_ = store.Close(closeCtx)
	})
	seedReadyDefaultE2E(t, ctx, store, image, os.Getenv("PANDBOX_TEST_WORKSPACE_IMAGE"))
	installationID, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	prepareCIAuthVolume(t, installationID)
	runtime, err := dockerRuntime.Open(installationID, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	// The Manager's transport configuration: one shared channel per sandbox.
	runtime.EnableSharedChannels()
	t.Cleanup(func() { _ = runtime.Close() })
	retainedfiles.Register(t, store, installationID)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		managed, listErr := runtime.ListManaged(cleanupCtx)
		if listErr != nil {
			t.Errorf("list managed runtime-loss fixtures: %v", listErr)
			return
		}
		for _, sandbox := range managed {
			if deleteErr := runtime.Delete(cleanupCtx, sandbox); deleteErr != nil {
				t.Errorf("delete runtime-loss fixture %s: %v", sandbox.ContainerID, deleteErr)
			}
		}
	})

	sessions, err := session.NewService(store, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image})
	if err != nil {
		t.Fatal(err)
	}
	controller, err := session.NewController(ctx, 1, store, runtime, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image}, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.SetController(controller); err != nil {
		t.Fatal(err)
	}
	quotaManager, outputBudget := outputBudgetE2E(t, ctx, store, sessions, runtime)
	defer quotaManager.Close()
	executions, err := execution.NewService(store, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	executions.SetOutputBudget(outputBudget)
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		_ = executions.Shutdown(shutdownCtx)
	}()
	terminals, err := terminalDomain.NewService(ctx, store, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer terminals.Shutdown()
	controller.SetResourceRecovery(runtimeLossE2ERecovery{terminal: terminals, executions: executions})
	controller.SetOutputGrantRecovery(outputBudget)
	controller.Start()
	defer func() { _ = controller.Close() }()

	first := createReadyRuntimeLossSession(t, ctx, sessions, "runtime-loss-first")
	proof := []byte(fmt.Sprintf("recovery proof %d\n", time.Now().UnixNano()))
	if err := runtime.PutFile(ctx, first.RuntimeIdentity(), "/workspace/recovery-proof.txt", proof, 0644); err != nil {
		t.Fatal(err)
	}
	terminal, err := terminals.Open(ctx, terminalDomain.OpenRequest{OwnerID: "owner", SessionID: first.ID, OperationID: "runtime-loss-terminal"})
	if err != nil {
		t.Fatal(err)
	}
	job, err := executions.Create(ctx, execution.CreateRequest{OwnerID: "owner", SessionID: first.ID, IdempotencyKey: "runtime-loss-job", Argv: []string{"sleep", "120"}})
	if err != nil {
		t.Fatal(err)
	}
	waitRuntimeLossExecutionState(t, ctx, executions, job.ID, execution.StateRunning)

	dockerClient, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer dockerClient.Close()
	zero := 0
	// A caller still pinned to the stopped incarnation (like the output
	// budget's reconciliation with the old grant) keeps opening the runtime
	// while the recovery runs: it must never reach another incarnation, and
	// its refusals must not decide for the recovery.
	oldPin := first.RuntimeIdentity()
	pinCtx, stopPin := context.WithCancel(ctx)
	pinned := make(chan error, 1)
	go func() {
		var admitted error
		for pinCtx.Err() == nil {
			openCtx, cancelOpen := context.WithTimeout(pinCtx, 5*time.Second)
			bridge, openErr := runtime.OpenAgent(openCtx, oldPin)
			cancelOpen()
			if openErr == nil {
				if got := bridge.Identity().Incarnation; got != oldPin.RuntimeIncarnation && admitted == nil {
					admitted = fmt.Errorf("a caller pinned to %s reached incarnation %s", oldPin.RuntimeIncarnation, got)
				}
				_ = bridge.Close()
			}
			select {
			case <-pinCtx.Done():
			case <-time.After(200 * time.Millisecond):
			}
		}
		pinned <- admitted
	}()
	if _, err := dockerClient.ContainerStop(ctx, first.ContainerID, client.ContainerStopOptions{Timeout: &zero}); err != nil {
		stopPin()
		t.Fatal(err)
	}
	controller.Notify(first.ID)
	// The loss is published and its owners are settled: the running
	// execution is lost, its capacity released, the terminal ended.
	waitRuntimeLossExecutionState(t, ctx, executions, job.ID, execution.StateLost)
	endedTerminal, err := terminals.Get(ctx, "owner", terminal.ID)
	if err != nil || endedTerminal.State != terminalDomain.StateEnded {
		t.Fatalf("terminal after runtime loss=%+v error=%v", endedTerminal, err)
	}
	second := createReadyRuntimeLossSession(t, ctx, sessions, "runtime-loss-second")
	replacement, err := executions.Create(ctx, execution.CreateRequest{OwnerID: "owner", SessionID: second.ID, IdempotencyKey: "capacity-after-runtime-loss", Argv: []string{"true"}})
	if err != nil {
		t.Fatalf("execution capacity was not released: %v", err)
	}
	waitRuntimeLossExecutionState(t, ctx, executions, replacement.ID, execution.StateSucceeded)

	// The same container and its files recover by themselves, with the old
	// pin still opening.
	recovered := waitRuntimeLossRecovered(t, ctx, store, first, "")
	stopPin()
	if err := <-pinned; err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.OpenAgent(ctx, oldPin); !errors.Is(err, appRuntime.ErrSandboxIdentityMismatch) {
		t.Fatalf("old pin after recovery: %v", err)
	}
	lost, err := executions.Get(ctx, "owner", job.ID)
	if err != nil || lost.Status != execution.StateLost || lost.ResourceState != "drained" {
		t.Fatalf("the lost execution after recovery=%+v error=%v", lost, err)
	}
	assertRecoveredWorkspace(t, ctx, runtime, executions, recovered, proof, "after-recovery")
	assertRecoveredGrant(t, ctx, outputBudget, recovered)

	t.Run("previous_release_state_after_manager_restart", func(t *testing.T) {
		// The previous release left a stopped, failed sandbox with its stop
		// proof and no next attempt; a new Manager recovers it.
		_ = controller.Close()
		current, err := store.SessionByID(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dockerClient.ContainerStop(ctx, first.ContainerID, client.ContainerStopOptions{Timeout: &zero}); err != nil {
			t.Fatal(err)
		}
		stopped := time.Now().UTC()
		previous := current.Lifecycle.Clone()
		previous.Recovery = nil
		previous.NextAttemptAt = nil
		previous.RuntimeStoppedAt = &stopped
		previous.Provision.Step = session.StepFailed
		failed, failure, unreachable, cleanup := session.StateFailed, "sandbox container stopped; automatic restart is disabled", false, true
		if _, outcome, err := store.CommitSessionLifecycle(ctx, first.ID, current.Lifecycle.Revision, current.Lifecycle.OwnerGeneration, "", session.LifecyclePatch{Status: &failed, Failure: &failure, RuntimeReachable: &unreachable, CleanupPending: &cleanup, Lifecycle: previous}, stopped); err != nil || outcome != session.LifecycleApplied {
			t.Fatalf("seed previous release state: %v %v", outcome, err)
		}
		restartedSessions, err := session.NewService(store, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image})
		if err != nil {
			t.Fatal(err)
		}
		restarted, err := session.NewController(ctx, 2, store, runtime, runtime, e2eProvisioner{runtime: runtime}, e2eImages{image: image}, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		if err := restartedSessions.SetController(restarted); err != nil {
			t.Fatal(err)
		}
		restarted.SetResourceRecovery(runtimeLossE2ERecovery{terminal: terminals, executions: executions})
		restarted.SetOutputGrantRecovery(outputBudget)
		restarted.Start()
		defer func() { _ = restarted.Close() }()
		if err := restartedSessions.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		again := waitRuntimeLossRecovered(t, ctx, store, first, recovered.RuntimeIncarnation)
		assertRecoveredWorkspace(t, ctx, runtime, executions, again, proof, "after-manager-restart")
		assertRecoveredGrant(t, ctx, outputBudget, again)

		// A container that is gone is not replaced: recovery stops with
		// its reason and nothing is created.
		before, err := runtime.ListManaged(ctx)
		if err != nil {
			t.Fatal(err)
		}
		mounts := runtimeLossAnonymousVolumes(t, ctx, dockerClient, second.ContainerID)
		if _, err := dockerClient.ContainerRemove(ctx, second.ContainerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			t.Fatal(err)
		}
		for destination, name := range mounts {
			if _, err := dockerClient.VolumeInspect(ctx, name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
				t.Fatalf("anonymous fixture volume %s at %s still exists or its removal is unconfirmed: %v", name, destination, err)
			}
		}
		t.Logf("runtime-loss removed anonymous mounts: %v", mounts)
		restarted.Notify(second.ID)
		deadline := time.Now().Add(60 * time.Second)
		for {
			record, err := restartedSessions.Get(ctx, "owner", second.ID)
			if err != nil {
				t.Fatal(err)
			}
			if record.Recovery != nil && record.Recovery.State == session.RecoveryRequired {
				if record.Recovery.ReasonCode != session.RecoveryContainerMissing || record.Status != session.StateFailed || record.ReadyForWork {
					t.Fatalf("missing container: %+v %+v", record.Status, record.Recovery)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing container did not stop recovery: %+v %+v", record.Status, record.Recovery)
			}
			time.Sleep(200 * time.Millisecond)
		}
		if _, err := executions.Create(ctx, execution.CreateRequest{OwnerID: "owner", SessionID: second.ID, IdempotencyKey: "after-container-missing", Argv: []string{"true"}}); !errors.Is(err, execution.ErrSandboxRecoveryRequired) {
			t.Fatalf("admission after a missing container: %v", err)
		}
		after, err := runtime.ListManaged(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, sandbox := range after {
			if sandbox.SessionID == second.ID {
				t.Fatalf("a replacement container was created: %+v", sandbox)
			}
		}
		if len(after) != len(before)-1 {
			t.Fatalf("managed containers before=%d after=%d", len(before), len(after))
		}
		fmt.Printf("PANDBOX_SANDBOX_RECOVERY_PASS container=same files=kept execution=new manager_restart=recovered missing=%s\n", session.RecoveryContainerMissing)
	})
}

func runtimeLossAnonymousVolumes(t *testing.T, ctx context.Context, docker *client.Client, containerID string) map[string]string {
	t.Helper()
	container, err := docker.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil || container.Container.ID != containerID || container.Container.Config == nil {
		t.Fatalf("inspect exact runtime-loss fixture %s: %v", containerID, err)
	}
	mounts := make(map[string]string)
	for _, mount := range container.Container.Mounts {
		if _, implicit := container.Container.Config.Volumes[mount.Destination]; !implicit || string(mount.Type) != "volume" {
			continue
		}
		volume, err := docker.VolumeInspect(ctx, mount.Name, client.VolumeInspectOptions{})
		if err != nil || volume.Volume.Name != mount.Name {
			t.Fatalf("inspect fixture volume %s at %s: %v", mount.Name, mount.Destination, err)
		}
		if _, anonymous := volume.Volume.Labels["com.docker.volume.anonymous"]; !anonymous {
			t.Fatalf("fixture volume %s at %s is missing Docker's anonymous marker", mount.Name, mount.Destination)
		}
		mounts[mount.Destination] = mount.Name
	}
	if mounts["/opt/pandbox/tools"] == "" {
		t.Fatal("runtime-loss fixture has no anonymous tools volume")
	}
	return mounts
}

// waitRuntimeLossRecovered waits until the stopped workspace recovered by
// itself: the same container, a new runtime incarnation, admission open.
func waitRuntimeLossRecovered(t *testing.T, ctx context.Context, store *mongodb.Store, original session.Record, previous string) session.Record {
	t.Helper()
	if previous == "" {
		previous = original.RuntimeIncarnation
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		record, err := store.SessionByID(ctx, original.ID)
		if err != nil {
			t.Fatal(err)
		}
		if record.Status == session.StateReady && record.IsReadyForWork() && record.Lifecycle.ResourcesRecoveredGeneration == record.Lifecycle.OwnerGeneration &&
			record.Lifecycle.Recovery != nil && record.Lifecycle.Recovery.State == session.RecoveryCompleted {
			if p := record.Lifecycle.ProjectPreparation; p != nil && !p.ContextConfirmed {
				t.Fatalf("admission opened before the context of the new runtime was confirmed: %+v", p)
			}
			if record.ContainerID != original.ContainerID || record.RuntimeIncarnation == previous || record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation != record.RuntimeIncarnation || record.Lifecycle.RuntimeStoppedAt != nil {
				t.Fatalf("recovered binding: container %s->%s incarnation %s->%s target %s", original.ContainerID, record.ContainerID, previous, record.RuntimeIncarnation, record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation)
			}
			return record
		}
		if record.Lifecycle.Recovery != nil && record.Lifecycle.Recovery.State == session.RecoveryRequired {
			t.Fatalf("recovery stopped: %+v", record.Lifecycle.Recovery)
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandbox did not recover: status=%s recovery=%+v retry=%+v", record.Status, record.Lifecycle.Recovery, record.Lifecycle.Retry)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// assertRecoveredGrant: the sandbox's output grant follows its new runtime
// incarnation, and no second grant was made for it.
func assertRecoveredGrant(t *testing.T, ctx context.Context, budget *installation.OutputBudget, record session.Record) {
	t.Helper()
	policy, err := budget.View(ctx, record.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	grant, ok := policy.Grants[record.ID]
	if !ok || grant.Sandbox.RuntimeIncarnation != record.RuntimeIncarnation || grant.Sandbox.ContainerID != record.ContainerID || grant.Pending != nil {
		t.Fatalf("output grant after recovery: %+v (sandbox %s on %s)", grant, record.ContainerID, record.RuntimeIncarnation)
	}
}

// assertRecoveredWorkspace proves the recovered sandbox is the same one and
// works: its file is there and a new execution runs on the new incarnation
// (its output grant follows the incarnation).
func assertRecoveredWorkspace(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, executions *execution.Service, record session.Record, proof []byte, key string) {
	t.Helper()
	data, err := runtime.ReadFile(ctx, record.RuntimeIdentity(), "/workspace/recovery-proof.txt", 1024)
	if err != nil || string(data) != string(proof) {
		t.Fatalf("workspace file after recovery: %q %v", data, err)
	}
	job, err := executions.Create(ctx, execution.CreateRequest{OwnerID: "owner", SessionID: record.ID, IdempotencyKey: "recovered-" + key, Argv: []string{"cat", "/workspace/recovery-proof.txt"}})
	if err != nil {
		t.Fatalf("execution after recovery: %v", err)
	}
	done := waitRuntimeLossExecutionState(t, ctx, executions, job.ID, execution.StateSucceeded)
	if done.RuntimeIncarnation != record.RuntimeIncarnation {
		t.Fatalf("execution ran on %s, sandbox is %s", done.RuntimeIncarnation, record.RuntimeIncarnation)
	}
}

func createReadyRuntimeLossSession(t *testing.T, ctx context.Context, service *session.Service, key string) session.Record {
	t.Helper()
	record, err := service.Create(ctx, session.CreateRequest{OwnerID: "owner", IdempotencyKey: key, ProfileID: "default", ProfileRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(45 * time.Second)
	for !record.IsReadyForWork() {
		if record.Status == session.StateFailed || record.ProjectPreparation != nil && record.ProjectPreparation.State == "failed" {
			t.Fatalf("session preparation failed: %+v", record)
		}
		if time.Now().After(deadline) {
			t.Fatalf("session did not become ready: %+v", record)
		}
		time.Sleep(100 * time.Millisecond)
		record, err = service.Get(ctx, "owner", record.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if record.Status != session.StateReady {
		t.Fatalf("session provisioning result=%+v", record)
	}
	return record
}

func waitRuntimeLossExecutionState(t *testing.T, ctx context.Context, service *execution.Service, id string, want execution.State) execution.Record {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		record, err := service.Get(ctx, "owner", id)
		if err != nil {
			t.Fatal(err)
		}
		if record.Status == want {
			return record
		}
		if record.Status.Terminal() && record.Status != want {
			t.Fatalf("execution ended as %s, want %s: %+v", record.Status, want, record)
		}
		if time.Now().After(deadline) {
			t.Fatalf("execution state=%s, want %s: %+v", record.Status, want, record)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
