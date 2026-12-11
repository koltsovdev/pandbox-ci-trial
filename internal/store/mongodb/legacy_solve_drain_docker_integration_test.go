//go:build integration

package mongodb

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestLegacySolveFixtureHolds(t *testing.T) {
	if os.Getenv("PANDBOX_LEGACY_SOLVE_FIXTURE") != "1" {
		t.Skip("runs inside the incumbent BuildKit Solve")
	}
	time.Sleep(time.Hour)
}

// Create the builder with the previous release's actual executable. The
// fixture records what its dispatcher leaves behind around a live
// Solve, while the new Worker can only drain that recorded incarnation.
func startLegacySolve(t *testing.T, ctx context.Context, store *Store, builder *tools.BuildxBuilder, oldImage, oldRevision string) (assertRecovered func(), assertAliasCleanup func(*tools.Worker)) {
	t.Helper()
	docker := func(ctx context.Context, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("legacy fixture Docker %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := docker(ctx, "image", "inspect", "--format", `{{index .Config.Labels "org.opencontainers.image.revision"}}`, oldImage); got != oldRevision {
		t.Fatalf("legacy Worker image revision = %q", got)
	}

	builder.ManagedBuilder, builder.BuilderOwner = true, builder.OwnerScope
	ownerDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(builder.BuilderOwner+"\x00"+builder.EngineID)))
	name := "pandbox-preparation-" + ownerDigest[:24]
	containerName := "buildx_buildkit_" + name + "0"
	cache := containerName + "_state"
	registerCleanup := func(kind, name string, args ...string) {
		t.Helper()
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			out, err := exec.CommandContext(cleanup, "docker", append([]string{kind, "rm"}, append(args, name)...)...).CombinedOutput()
			if err != nil && !strings.Contains(strings.ToLower(string(out)), "no such ") {
				t.Errorf("legacy fixture %s cleanup: %v %s", kind, err, out)
			}
		})
	}
	registerCleanup("volume", cache)
	registerCleanup("container", containerName, "-f")
	labels, err := json.Marshal(builder.ImageLabels)
	if err != nil {
		t.Fatal(err)
	}
	const configPath = "/tmp/legacy-buildx"
	args := append([]string{"create", "--pull=never", "--entrypoint", "/bin/sh"},
		dockerRetentionLabels("--label", builder.ImageLabels)...)
	args = append(args, "-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-e", "DOCKER_HOST=unix:///var/run/docker.sock", "-e", "BUILDX_CONFIG="+configPath,
		"-e", "PANDBOX_TOOL_PLATFORM=linux/amd64", "-e", "PANDBOX_DEPLOYMENT_OWNER="+builder.BuilderOwner,
		"-e", "PANDBOX_ENGINE_ID="+builder.EngineID, "-e", "PANDBOX_RESOURCE_LABELS="+string(labels),
		oldImage, "-ceu", "mkdir -p "+configPath+"; exec sleep 240")
	previous := docker(ctx, args...)
	registerCleanup("container", previous, "-f")
	docker(ctx, "start", previous)
	const binary = "/usr/local/bin/pandbox-tool-worker"
	var receipt struct {
		LocalImage artifact.LocalImage `json:"local_image"`
	}
	// The pinned worker writes JSON to stdout. Its Docker diagnostics can
	// arrive on stderr even after the command has produced a valid receipt.
	readback, err := exec.CommandContext(ctx, "docker", "exec", previous, binary, "local-artifact", "verify").Output()
	if err != nil {
		t.Fatalf("previous Worker could not verify its local artifact: %v", err)
	}
	if err := json.Unmarshal(readback, &receipt); err != nil ||
		receipt.LocalImage.Validate() != nil || receipt.LocalImage.EngineID != builder.EngineID {
		t.Fatalf("previous Worker did not create its exact builder: %v", err)
	}
	docker(ctx, "exec", "-e", "PANDBOX_LOCAL_IMAGE="+receipt.LocalImage.ImageID, "-e", "PANDBOX_LOCAL_ENGINE_ID="+builder.EngineID,
		previous, binary, "local-artifact", "cleanup")
	state := t.TempDir()
	docker(ctx, "cp", previous+":"+configPath+"/.", state)
	t.Setenv("BUILDX_CONFIG", state)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("DOCKER_HOST", "unix:///var/run/docker.sock")

	binding, err := builder.BuilderBinding(ctx)
	if err != nil || binding.Name != name || binding.ContainerID == "" {
		t.Fatalf("owned builder not confirmed: %+v %v", binding, err)
	}
	cacheIdentity := docker(ctx, "volume", "inspect", "--format", "{{.Name}} {{.CreatedAt}}", cache)
	currentMount := func() string {
		return docker(ctx, "container", "inspect", "--format",
			`{{range .Mounts}}{{if eq .Destination "/var/lib/buildkit"}}{{.Name}}{{end}}{{end}}`, binding.ContainerID)
	}
	if currentMount() != cache {
		t.Fatal("incumbent builder did not use its exact cache")
	}

	contextDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\nCOPY hold /hold\nENV PANDBOX_LEGACY_SOLVE_FIXTURE=1\nRUN [\"/hold\", \"-test.run\", \"^TestLegacySolveFixtureHolds$\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "hold"), data, 0755); err != nil {
		t.Fatal(err)
	}
	solveCtx, cancelSolve := context.WithCancel(ctx)
	command := exec.CommandContext(solveCtx, "docker", "buildx", "build", "--builder", binding.Name, "--platform", "linux/amd64",
		"--network", "none", "--output=type=cacheonly", contextDir)
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err := command.Start(); err != nil {
		cancelSolve()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait(); close(done) }()
	t.Cleanup(func() { cancelSolve(); <-done })
	deadline := time.Now().Add(15 * time.Second)
	for {
		active := docker(ctx, "buildx", "history", "ls", "--builder", binding.Name, "--filter", "status=running", "--format", "{{.Ref}}")
		if active != "" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("incumbent BuildKit client exited early: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("incumbent Solve was never active")
		}
	}
	slot, row := recordInterruptedLegacySolve(t, ctx, store, builder.EngineID, binding.ContainerID)
	// A cache-only Solve cannot create an image. Seed the exact old alias
	// and a subsequent generation's alias with their real ownership labels.
	seedArgs := append([]string{"create", "--pull=never", "--network=none"}, dockerRetentionLabels("--label", builder.ImageLabels)...)
	seed := docker(ctx, append(seedArgs, oldImage)...)
	registerCleanup("container", seed, "-f")
	seedAlias := func(id string) (string, string) {
		t.Helper()
		ref := "pandbox-artifact:" + id
		owned := map[string]string{"io.pandbox.artifact-owner": builder.OwnerScope, "io.pandbox.artifact-attempt": id,
			"io.pandbox.artifact-build-key": row.BuildKey, "io.pandbox.artifact-input": row.BuildInputDigest}
		args := append([]string{"commit"}, dockerRetentionLabels("--change", builder.ImageLabels)...)
		args = append(args, dockerRetentionLabels("--change", owned)...)
		docker(ctx, append(args, seed, ref)...)
		registerCleanup("image", ref)
		return ref, docker(ctx, "image", "inspect", "--format", "{{.Id}}", ref)
	}
	oldAlias, oldImageID := seedAlias(row.Attempt.ID)
	newAlias, newImageID := seedAlias(legacyFixtureAttemptID(row.BuildKey, "newer-worker", row.Generation+1))
	docker(ctx, "container", "rm", seed)

	assertStillPending := func() tools.Artifact {
		t.Helper()
		result, err := store.Artifact(ctx, row.BuildKey)
		if err != nil || result.Status != tools.ArtifactFailed || !result.CleanupPending ||
			result.CleanupFailure != tools.ManagedSolveStopped || result.CleanupNextAttemptAt == nil ||
			result.CleanupNextAttemptAt.Before(result.UpdatedAt.Add(tools.ArtifactCycleBudget)) ||
			result.Attempt == nil || result.Attempt.ID != row.Attempt.ID || !result.Attempt.Finished {
			t.Fatalf("legacy dispatch did not leave the exact pending cleanup: %+v %v", result, err)
		}
		if got := docker(ctx, "image", "inspect", "--format", "{{.Id}}", oldAlias); got != oldImageID {
			t.Fatalf("old alias changed during deferred cleanup: %s", got)
		}
		return result
	}
	assertBuilderUnchanged := func() {
		t.Helper()
		after, err := builder.BuilderBinding(ctx)
		if err != nil || after.ContainerID != binding.ContainerID || currentMount() != cache ||
			docker(ctx, "container", "inspect", "--format", "{{.State.Running}}", binding.ContainerID) != "false" ||
			docker(ctx, "volume", "inspect", "--format", "{{.Name}} {{.CreatedAt}}", cache) != cacheIdentity {
			t.Fatalf("recovery replaced or restarted the old builder or cache: %+v %v", after, err)
		}
	}
	return func() {
			t.Helper()
			assertStillPending()
			assertBuilderUnchanged()
			if !time.Now().Before(slot.LeaseUntil) || row.LeaseExpiresAt == nil || !time.Now().Before(*row.LeaseExpiresAt) {
				t.Fatal("recovery did not finish while both incumbent leases were live")
			}
			t.Log("PANDBOX_LEGACY_SOLVE_DRAIN same_stopped_builder=true same_cache=true foreground_unit=published")
		}, func(worker *tools.Worker) {
			t.Helper()
			if err := worker.MaintainArtifacts(ctx); err != nil {
				t.Fatal(err)
			}
			pending := assertStillPending()
			// Move the existing deadline only, after observing the protected alias.
			aged, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx,
				bson.M{"_id": row.BuildKey, "generation": pending.Generation, "attempt.id": row.Attempt.ID, "cleanup_pending": true},
				bson.M{"$set": bson.M{"cleanup_next_attempt_at": time.Now().UTC().Add(-time.Second)}})
			if err != nil || aged.ModifiedCount != 1 {
				t.Fatalf("age exact cleanup receipt: %v %v", aged, err)
			}
			if err := worker.MaintainArtifacts(ctx); err != nil {
				t.Fatal(err)
			}
			cleaned, err := store.Artifact(ctx, row.BuildKey)
			if err != nil || cleaned.CleanupPending || cleaned.Generation != pending.Generation ||
				cleaned.Attempt == nil || cleaned.Attempt.ID != row.Attempt.ID || !cleaned.Attempt.Finished {
				t.Fatalf("cleanup lost the exact legacy generation: %+v %v", cleaned, err)
			}
			if dockerRetentionImagePresent(t, oldAlias) || docker(ctx, "image", "inspect", "--format", "{{.Id}}", newAlias) != newImageID {
				t.Fatal("cleanup did not remove only the old alias")
			}
			assertBuilderUnchanged()
			t.Log("PANDBOX_LEGACY_SOLVE_ALIAS_CLEANUP pending_during_foreground=true old_alias=removed newer_alias=retained")
		}
}

// Mirror the pinned predecessor's identity for an attempt that had no receipt.
func legacyFixtureAttemptID(key, claimant string, generation int64) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", key, claimant, generation)))
}

func recordInterruptedLegacySolve(t *testing.T, ctx context.Context, store *Store, engineID, containerID string) (tools.PreparationSlot, tools.Artifact) {
	t.Helper()
	const oldOwner = "previous-image-worker"
	fingerprint := strings.Repeat("a", 64)
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := store.TouchWorkerHeartbeat(ctx, oldOwner, fingerprint, now); err != nil {
		t.Fatal(err)
	}
	slot, selected, err := store.AcquirePreparationSlot(ctx, oldOwner, 21*time.Minute)
	if err != nil || !selected {
		t.Fatalf("reserve incumbent slot: %t %v", selected, err)
	}
	// Seed the predecessor's dispatched row directly. The candidate's claim
	// API is reserved for recovery and cannot initiate this legacy operation.
	row := toolWorkerCrashArtifact("live-incumbent-solve-" + slot.OperationID)
	expires := now.Add(20 * time.Minute)
	row.Status, row.Stage, row.Claimant, row.Generation = tools.ArtifactBuilding, "building", oldOwner, 1
	row.CreatedAt, row.UpdatedAt, row.LeaseExpiresAt = now, now, &expires
	row.CycleStartedAt, row.CycleDeadline, row.ExecutionAttempts = now, now.Add(tools.ArtifactCycleBudget), 1
	row.BuildInput = []byte("offline legacy Solve fixture")
	row.BuildInputDigest = fmt.Sprintf("%x", sha256.Sum256(row.BuildInput))
	token := legacyFixtureAttemptID(row.BuildKey, row.Claimant, row.Generation)
	row.Attempt = &tools.MaterializationAttempt{ID: token, EngineID: engineID, Locator: "pandbox-artifact:" + token,
		Claimant: row.Claimant, Generation: row.Generation, BuilderContainerID: containerID, Dispatched: true}
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(ctx, row); err != nil {
		t.Fatalf("seed the predecessor's dispatched row: %v", err)
	}
	slot.Kind, slot.Stage, slot.BuildKey, slot.Generation = "build", "building", row.BuildKey, row.Generation
	if err := store.UpdatePreparationSlot(ctx, slot); err != nil {
		t.Fatal(err)
	}
	// Model the Worker stopping only after it recorded the live dispatch.
	if err := store.TouchWorkerHeartbeat(ctx, oldOwner, fingerprint, now.Add(-workerHeartbeatLease-time.Second)); err != nil {
		t.Fatal(err)
	}
	return slot, row
}

func TestLegacySolveFixtureLeavesBothLeasesLiveForTakeover(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	slot, row := recordInterruptedLegacySolve(t, ctx, store, "fixture-engine", strings.Repeat("d", 64))
	const replacement = "replacement-worker"
	if err := store.TouchWorkerHeartbeat(ctx, replacement, strings.Repeat("b", 64), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	recovered, acquired, err := store.AcquirePreparationSlot(ctx, replacement, time.Minute)
	if err != nil || !acquired || !recovered.Recovery || recovered.RecoveryClaimant != row.Claimant ||
		recovered.RecoveryAttempt == nil || recovered.RecoveryAttempt.ID != row.Attempt.ID ||
		!time.Now().Before(slot.LeaseUntil) || row.LeaseExpiresAt == nil || !time.Now().Before(*row.LeaseExpiresAt) {
		t.Fatalf("replacement did not take over the exact incumbent while both leases were live: %+v %t %v", recovered, acquired, err)
	}
}
