//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestArtifactRetentionReleasesOnlyUnheldImagesOnDocker runs the production
// worker and builder against the Docker Engine. Two ready artifacts own real
// images tagged pandbox-artifact:<attempt>; a stopped container holds one of
// them. The pass must keep the held image, release the other through the
// existing cleanup (its own tag only), keep the locator until that cleanup is
// done, leave no image of the attempt behind, and prepare the released
// artifact again when a root asks for it.
func TestArtifactRetentionReleasesOnlyUnheldImagesOnDocker(t *testing.T) {
	if os.Getenv("PANDBOX_TOOL_WORKER_CRASH_TESTS") != "1" || os.Getenv("PANDBOX_REAL_TOOL_WORKER_CRASH_TESTS") != "1" {
		t.Skip("real Docker tool-worker tests are disabled")
	}
	base := os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	baseURI := os.Getenv("MONGO_TEST_URI")
	if base == "" || baseURI == "" {
		t.Fatal("PANDBOX_TEST_SANDBOX_IMAGE and MONGO_TEST_URI are required")
	}
	uri, owner := isolatedIntegrationURI(t, baseURI)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, owner) })
	store := openToolWorkerStore(t, uri)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	ctx := t.Context()
	engine := dockerRetentionEngine(t)
	labels := ciToolImageLabels()

	seed := dockerRetentionRun(t, append(append([]string{"create"}, dockerRetentionLabels("--label", labels)...), base, "true")...)
	t.Cleanup(func() { _, _ = exec.Command("docker", "rm", "-f", seed).CombinedOutput() })
	held := dockerRetentionArtifact(t, store, owner, engine, seed, labels, "held")
	released := dockerRetentionArtifact(t, store, owner, engine, seed, labels, "released")
	dockerRetentionRun(t, "rm", seed)
	// The only root of the held image is a stopped container created from
	// its tag; no Mongo root names either artifact.
	holder := dockerRetentionRun(t, append(append([]string{"create"}, dockerRetentionLabels("--label", labels)...), held.Attempt.Locator, "true")...)
	t.Cleanup(func() { _, _ = exec.Command("docker", "rm", "-f", holder).CombinedOutput() })

	// The live manager announced the consumer protocol; the warm set is the
	// (empty) published catalog of the worker's only provider.
	epoch := time.Unix(0, 0).UTC()
	if _, err := store.database.Collection(ManagerLocksCollection).InsertOne(ctx, bson.M{"_id": "manager", "holder_id": strings.Repeat("0", 32), "generation": int64(0), "revision": int64(0), "acquired_at": epoch, "confirmed_at": epoch, "expires_at": epoch}); err != nil {
		t.Fatal(err)
	}
	grant, acquired, err := store.AcquireManagerLock(ctx, strings.Repeat("a", 32), 10*time.Minute)
	if err != nil || !acquired {
		t.Fatal(acquired, err)
	}
	if err := store.RecordRetentionConsumers(ctx, int64(grant.Generation)); err != nil {
		t.Fatal(err)
	}
	config := tools.ServiceConfig{BaseImage: "sha256:" + strings.Repeat("b", 64), Platform: engine.Platform, RecipeRevision: tools.CurrentRecipeRevision}
	requestCatalog(t, store, ctx, config.ComponentKey("tools", toolWorkerProvider{}.Tool()), tools.CatalogRequest{Action: "ensure"}, time.Now().UTC())
	if err := store.RequestArtifactRetention(ctx); err != nil {
		t.Fatal(err)
	}

	// The pass log is part of the evidence: the held image must be kept by
	// its container root, not by an unrelated operation.
	passLog := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, passLog), nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	worker, err := tools.NewWorker(retentionHeartbeatRepository{store}, []tools.ReleaseProvider{toolWorkerProvider{}}, tools.BuildxBuilder{OwnerScope: owner, ImageLabels: labels}, tools.WorkerConfig{BuildTimeout: time.Minute, Lease: 2 * time.Minute, Service: config})
	if err != nil {
		t.Fatal(err)
	}
	sawRemoving := false
	deadline := time.Now().Add(90 * time.Second)
	for {
		if err := worker.MaintainArtifacts(ctx); err != nil {
			t.Logf("worker step: %v", err)
		}
		current := readArtifact(t, store, released.BuildKey)
		if current.EvictionRemoving() && !sawRemoving {
			sawRemoving = true
			// Between the commit and the cleanup the record keeps the locator
			// and the image, and a root asking for it does not requeue it.
			if current.Attempt == nil || current.Attempt.Locator != released.Attempt.Locator || current.Eviction.LocalImage != released.LocalImage || !dockerRetentionImagePresent(t, released.Attempt.Locator) {
				t.Fatalf("eviction lost its locator before cleanup: %+v", current)
			}
			if ensured, created, err := store.EnsureArtifact(ctx, tools.Artifact{BuildKey: released.BuildKey}, 4); err != nil || created || !ensured.EvictionRemoving() {
				t.Fatalf("a root requeued an eviction in progress: %+v %v %v", ensured, created, err)
			}
		}
		pass, err := store.RetentionPass(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if current.Evicted() && pass.Completed >= pass.Requested {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retention did not release the unheld image: %+v pass %+v", current, pass)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !sawRemoving {
		t.Fatal("the eviction was never observed before its cleanup")
	}

	if summary := passLog.String(); !strings.Contains(summary, "outcome=completed") || !strings.Contains(summary, " examined=2 evicted=1 ") || !strings.Contains(summary, " kept_container=1 kept=1") {
		t.Fatalf("the pass did not keep the held image by its container root:\n%s", summary)
	}
	gone := readArtifact(t, store, released.BuildKey)
	if gone.LocalImage.ImageID != "" || gone.Image != "" || gone.Eviction.LocalImage != released.LocalImage {
		t.Fatalf("Mongo still names the removed image: %+v", gone)
	}
	if dockerRetentionImagePresent(t, released.Attempt.Locator) || dockerRetentionImagePresent(t, released.LocalImage.ImageID) {
		t.Fatal("the released image is still on the Engine")
	}
	if orphans := dockerRetentionRun(t, "image", "ls", "--quiet", "--filter", "label=io.pandbox.artifact-attempt="+released.Attempt.ID); orphans != "" {
		t.Fatalf("the released attempt left images behind: %s", orphans)
	}
	kept := readArtifact(t, store, held.BuildKey)
	if kept.Status != tools.ArtifactReady || kept.LocalImage != held.LocalImage || kept.Eviction != nil || !dockerRetentionImagePresent(t, held.Attempt.Locator) {
		t.Fatalf("the image of a stopped container was released: %+v", kept)
	}
	if state := dockerRetentionRun(t, "container", "inspect", "--format", "{{.State.Status}}", holder); state != "created" && state != "exited" {
		t.Fatalf("holder container state = %q", state)
	}

	// A root asks for the released artifact: it is prepared again at once.
	requeued, created, err := store.EnsureArtifact(ctx, tools.Artifact{BuildKey: released.BuildKey}, 4)
	if err != nil || !created || requeued.Status != tools.ArtifactQueued || requeued.Attempt != nil {
		t.Fatalf("requeue = %+v %v %v", requeued, created, err)
	}
	claimed, ok, err := store.claimLegacyImageFixture(ctx, "worker-2", time.Minute)
	if err != nil || !ok || claimed.BuildKey != released.BuildKey || claimed.Generation != released.Generation+1 {
		t.Fatalf("claim = %+v %v %v", claimed, ok, err)
	}
	t.Logf("released %s (%s), kept %s held by stopped container %s", released.Attempt.Locator, released.LocalImage.ImageID, held.Attempt.Locator, holder)
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// retentionHeartbeatRepository stands in for the heartbeat loop of
// Worker.Run: every fenced retention
// step first renews the live ownership of the stepping worker.
type retentionHeartbeatRepository struct{ *Store }

func (r retentionHeartbeatRepository) AdvanceRetentionPass(ctx context.Context, instanceID string, revision int64, cursor string) error {
	if err := r.Store.TouchWorkerHeartbeat(ctx, instanceID, zeroFingerprint, time.Now().UTC()); err != nil {
		return err
	}
	return r.Store.AdvanceRetentionPass(ctx, instanceID, revision, cursor)
}

func dockerRetentionRun(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// Only standard output carries the value; warnings go to standard error.
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, "docker", args...)
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, stderr.Bytes())
	}
	return strings.TrimSpace(string(output))
}

func dockerRetentionImagePresent(t *testing.T, reference string) bool {
	t.Helper()
	output, err := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", reference).CombinedOutput()
	if err == nil {
		return true
	}
	message := strings.ToLower(string(output))
	if !strings.Contains(message, "no such image") && !strings.Contains(message, "not found") {
		t.Fatalf("docker image inspect %s: %v: %s", reference, err, output)
	}
	return false
}

func dockerRetentionEngine(t *testing.T) artifact.LocalImage {
	t.Helper()
	fields := strings.Fields(dockerRetentionRun(t, "info", "--format", "{{.ID}} {{.OSType}} {{.Architecture}}"))
	if len(fields) != 3 {
		t.Fatalf("docker info = %v", fields)
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[fields[2]]
	if arch == "" {
		arch = fields[2]
	}
	return artifact.LocalImage{EngineID: fields[0], Platform: fields[1] + "/" + arch}
}

func dockerRetentionLabels(flag string, labels map[string]string) []string {
	var args []string
	for key, value := range labels {
		if flag == "--change" {
			args = append(args, flag, "LABEL "+strconv.Quote(key)+"="+strconv.Quote(value))
		} else {
			args = append(args, flag, key+"="+value)
		}
	}
	return args
}

// dockerRetentionArtifact commits a small image owned by one attempt, as
// materialization labels and tags it, and stores its ready artifact aged past
// the retention delay.
func dockerRetentionArtifact(t *testing.T, store *Store, owner string, engine artifact.LocalImage, container string, labels map[string]string, name string) tools.Artifact {
	t.Helper()
	digest := func(part string) string {
		sum := sha256.Sum256([]byte(owner + "\x00" + name + "\x00" + part))
		return hex.EncodeToString(sum[:])
	}
	key, attemptID, input := digest("key"), digest("attempt"), digest("input")
	locator := "pandbox-artifact:" + attemptID
	owned := map[string]string{"io.pandbox.artifact-owner": owner, "io.pandbox.artifact-attempt": attemptID, "io.pandbox.artifact-build-key": key, "io.pandbox.artifact-input": input}
	args := append([]string{"commit"}, dockerRetentionLabels("--change", labels)...)
	args = append(args, dockerRetentionLabels("--change", owned)...)
	dockerRetentionRun(t, append(args, container, locator)...)
	t.Cleanup(func() { _, _ = exec.Command("docker", "image", "rm", locator).CombinedOutput() })
	inspected := strings.Fields(dockerRetentionRun(t, "image", "inspect", "--format", "{{.Id}} {{.Os}}/{{.Architecture}}", locator))
	if len(inspected) != 2 || inspected[1] != engine.Platform {
		t.Fatalf("committed image %v does not match the Engine platform %s", inspected, engine.Platform)
	}
	local := artifact.LocalImage{EngineID: engine.EngineID, ImageID: inspected[0], Platform: engine.Platform}
	candidate := local
	old := time.Now().UTC().Add(-2 * tools.ArtifactRetentionDelay).Truncate(time.Millisecond)
	doc := tools.Artifact{
		BuildKey: key, Tool: "gitlab-cli", Version: "1.0.0-" + name, SourceIdentity: "npm:" + name, SourceURL: "https://example.invalid/" + name, Integrity: "sha512-" + name,
		Platform: engine.Platform, BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Status: tools.ArtifactReady, Stage: "verified",
		Generation: 1, Image: local.ImageID, LocalImage: local, BuildInputDigest: input, CycleStartedAt: old, CycleDeadline: old.Add(time.Hour), CreatedAt: old, UpdatedAt: old,
		Attempt: &tools.MaterializationAttempt{ID: attemptID, Locator: locator, EngineID: engine.EngineID, Generation: 1, Claimant: "worker", Dispatched: true, Finished: true, Candidate: &candidate},
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(t.Context(), doc); err != nil {
		t.Fatal(err)
	}
	return readArtifact(t, store, key)
}
