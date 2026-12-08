//go:build e2e

package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/testutil/retainedfiles"
	"github.com/moby/moby/client"
)

// This runs inside the existing isolated lifecycle fixture, with real prepared
// images and Docker. Lost container acknowledgement is injected at the external
// boundary; a real mount reference causes the subsequent volume-removal error.
func runCodexDisposableCleanupE2E(t *testing.T, ctx context.Context, rt *dockerRuntime.Runtime, installation, image string, retainedFiles appRuntime.DeletedFilesRepository) {
	t.Helper()
	retainedfiles.Register(t, retainedFiles, installation)
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	generation := appRuntime.NewRequestID("cleanup-authority")
	home, err := rt.EnsureCodexOwnerHome(ctx, generation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = rt.DisposeCodexOwnerHome(cleanup, home)
	})
	neighbor, err := rt.EnsureCodexOwnerHome(ctx, appRuntime.NewRequestID("neighbor-cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = rt.DisposeCodexOwnerHome(cleanup, neighbor)
	})
	local := e2eLocalImage(t, ctx, image)
	spec := appRuntime.SandboxSpec{
		SessionID: appRuntime.NewRequestID("cleanup-owner"), Image: local.ImageID, LocalImage: local,
		Role: appRuntime.RoleLogin, AgentRuntime: true, CodexAuthOwner: true, CodexAuthProjection: true,
		PrivateHome: &home, AgentEnvironment: []string{"PANDBOX_RUNTIME_CODEX_AUTH_GENERATION=" + generation},
	}
	result, err := rt.EnsureSandbox(ctx, appRuntime.ProvisioningSpec{SandboxSpec: spec, OperationID: generation, SpecFingerprint: strings.Repeat("c", 64)})
	if result.Sandbox.ContainerID != "" {
		registerAuthProjectionSandboxCleanup(t, rt, result.Sandbox)
	}
	if err != nil || result.Outcome != appRuntime.OutcomeConfirmed {
		t.Fatalf("create isolated owner: %s %v", result.Outcome, err)
	}
	owner, err := rt.Inspect(ctx, result.Sandbox.ContainerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(owner.DisposableVolumes) == 0 {
		t.Fatal("fixture has no real disposable mounts")
	}
	// Serialize exact authority as the coordinator does before destructive work.
	raw, err := json.Marshal(owner)
	if err != nil {
		t.Fatal(err)
	}
	var retained appRuntime.Sandbox
	if err = json.Unmarshal(raw, &retained); err != nil {
		t.Fatal(err)
	}
	blockerID := createRetainedDockerFixture(t, ctx, docker, installation, appRuntime.NewRequestID("cleanup-blocker"), appRuntime.RoleWorkspace, generation, generation, local.ImageID, appRuntime.CurrentContractDigest(), "", owner.DisposableVolumes[0].Name, "/held", ":")
	blocker, err := rt.Inspect(ctx, blockerID)
	if err != nil {
		t.Fatal(err)
	}
	// Remove only the known writer, then lose the response before any volume
	// cleanup. The production retry must use retained authority, not mount lookup.
	if _, err = docker.ContainerRemove(ctx, owner.ContainerID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: false}); err != nil {
		t.Fatal(err)
	}
	if err = rt.Delete(ctx, retained); err == nil {
		t.Fatal("real in-use volume falsely confirmed clean")
	}
	if _, err = docker.VolumeInspect(ctx, owner.DisposableVolumes[0].Name, client.VolumeInspectOptions{}); err != nil {
		t.Fatal("blocked volume unexpectedly removed", err)
	}
	restarted, err := dockerRuntime.Open(installation, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	restarted.SetDeletedFilesRepository(retainedFiles)
	t.Cleanup(func() { _ = restarted.Close() })
	if err = restarted.Delete(ctx, blocker); err != nil {
		t.Fatal(err)
	}
	if err = restarted.Delete(ctx, retained); err != nil {
		t.Fatal("restart did not finish exact owned cleanup", err)
	}
	for _, volume := range retained.DisposableVolumes {
		if _, err = docker.VolumeInspect(ctx, volume.Name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
			t.Fatal("owned transient volume remains", err)
		}
	}
	if err = restarted.VerifyCodexOwnerHome(ctx, neighbor); err != nil {
		t.Fatal("neighbor home touched", err)
	}
	if err = restarted.VerifyCodexOwnerHome(ctx, home); err != nil {
		t.Fatal("private home was touched by transient cleanup", err)
	}
	if err = restarted.Delete(ctx, retained); err != nil {
		t.Fatal("repeat cleanup is not idempotent", err)
	}
	if err = restarted.DisposeCodexOwnerHome(ctx, home); err != nil {
		t.Fatal(err)
	}
	if _, err = docker.VolumeInspect(ctx, home.Volume, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatal("explicit home disposal not confirmed", err)
	}
	t.Log("PANDBOX_CI_PASS:codex-owner-transient-cleanup-lost-ack-restart")
	t.Log("PANDBOX_CI_PASS:codex-owner-transient-cleanup-confirmed")
}
