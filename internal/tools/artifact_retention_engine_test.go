package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeContainerDocker writes a Docker CLI stand-in that serves ps and
// container inspect from files, writes noise to standard error on every call
// and, in mode cut, cuts the first inspected line inside its container ID.
// The files ghost and flood add the modes described in the script.
func fakeContainerDocker(t *testing.T, count int) (string, []string, []string) {
	t.Helper()
	directory := t.TempDir()
	var ps, inspect strings.Builder
	var ids, images []string
	for i := range count {
		sum := sha256.Sum256([]byte(fmt.Sprintf("container-%d", i)))
		id := hex.EncodeToString(sum[:])
		image := "sha256:" + hex.EncodeToString(func() []byte { s := sha256.Sum256([]byte(fmt.Sprintf("image-%d", i))); return s[:] }())
		// Half the containers were created from an image ID, half from a
		// long tag, so every inspected batch exceeds 16 KiB.
		config := image
		if i%2 == 1 {
			config = fmt.Sprintf("registry.example.invalid/%s/workspace-environment-with-a-long-repository-name:%d", strings.Repeat("team", 40), i)
		}
		ids, images = append(ids, id), append(images, image, config)
		fmt.Fprintln(&ps, id)
		fmt.Fprintf(&inspect, "%s %s %s\n", id, image, config)
	}
	for name, content := range map[string]string{"ps": ps.String(), "inspect": inspect.String()} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
dir="$(dirname "$0")"
echo "WARNING: a daemon notice on standard error" >&2
case "$1" in
ps)
  # flood: a reply over the structured output limit. ghost: a container
  # that is listed by the next N listings but is gone before its inspection.
  if [ -f "$dir/flood" ]; then awk 'BEGIN { for (i = 0; i < 140000; i++) printf "%064d\n", i }'; exit 0; fi
  cat "$dir/ps"
  if [ -s "$dir/ghost" ]; then
    left="$(cat "$dir/ghost")"
    if [ "$left" -gt 0 ]; then echo "$((left - 1))" > "$dir/ghost"; printf '%064d\n' 7; fi
  fi ;;
container)
  shift 4
  first=1
  for id in "$@"; do
    line="$(grep "^$id " "$dir/inspect")" || { echo "Error: No such container: $id" >&2; exit 1; }
    if [ "$first" = 1 ] && [ -f "$dir/cut" ]; then line="${line#????????}"; fi
    first=0
    echo "$line"
  done ;;
sleep) exec sleep 30 ;;
*) echo "unsupported $*" >&2; exit 2 ;;
esac
`
	binary := filepath.Join(directory, "docker")
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary, ids, images
}

// TestContainerImagesReadsTheCompleteInventory lists and inspects 300
// containers. Both the list and each inspected batch exceed the 16 KiB
// diagnostic buffer, standard error carries noise, and Config.Image is an
// image ID for some containers and a tag for others. Every root must be
// returned, the first and last container included; a reply cut inside its
// first line, with the line count unchanged, leaves the roots unknown.
func TestContainerImagesReadsTheCompleteInventory(t *testing.T) {
	binary, ids, images := fakeContainerDocker(t, 300)
	if size := len(ids) * 65; size <= 16<<10 {
		t.Fatalf("the container list is only %d bytes", size)
	}
	inspect, err := os.ReadFile(filepath.Join(filepath.Dir(binary), "inspect"))
	if err != nil {
		t.Fatal(err)
	}
	if batch := strings.SplitAfterN(string(inspect), "\n", containerInspectBatch+1); len(strings.Join(batch[:containerInspectBatch], "")) <= 16<<10 {
		t.Fatal("one inspected batch fits the 16 KiB diagnostic buffer")
	}
	builder := BuildxBuilder{DockerBinary: binary}
	roots, err := builder.ContainerImages(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, image := range images {
		want[image] = true
	}
	if len(roots) != len(want) {
		t.Fatalf("roots = %d, want %d", len(roots), len(want))
	}
	for image := range want {
		if !roots[image] {
			t.Fatalf("missing root %s", image)
		}
	}
	if !roots[images[0]] || !roots[images[len(images)-1]] {
		t.Fatal("the first or last container is missing")
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(binary), "cut"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if roots, err := builder.ContainerImages(t.Context()); err == nil || roots != nil {
		t.Fatalf("a cut inspection was accepted: %d roots, %v", len(roots), err)
	}
}

// TestContainerImagesStopsWithItsContext cancels a hung Docker call; the
// inventory is unknown and the call returns promptly.
func TestContainerImagesStopsWithItsContext(t *testing.T) {
	binary, _, _ := fakeContainerDocker(t, 1)
	hung := filepath.Join(filepath.Dir(binary), "docker-hung")
	if err := os.WriteFile(hung, []byte("#!/bin/sh\nexec \""+binary+"\" sleep\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	roots, err := BuildxBuilder{DockerBinary: hung}.ContainerImages(ctx)
	if err == nil || roots != nil {
		t.Fatalf("a hung inventory returned %v, %v", roots, err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the hung call was not stopped: %v", elapsed)
	}
}

// TestAttemptLocatorIsNotAbsentOnAnotherEngine connects the builder to an
// Engine other than the one that owns the attempt, where the tag is missing.
// That observation is another Engine, not proof that the image is gone: the
// locator is not reported absent.
func TestAttemptLocatorIsNotAbsentOnAnotherEngine(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "docker")
	script := `#!/bin/sh
case "$1" in
info) echo '{"ID":"engine-b","OSType":"linux","Architecture":"x86_64","DriverStatus":[]}' ;;
image) echo "Error: No such image: $5" >&2; exit 1 ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	a := retentionTestArtifact("k", "1")
	a.Status = ArtifactFailed
	absent, err := BuildxBuilder{DockerBinary: binary, OwnerScope: "owner"}.AttemptLocatorAbsent(t.Context(), a)
	if absent || err == nil {
		t.Fatalf("another Engine reported the locator absent: %v %v", absent, err)
	}
}

// TestContainerImagesListsAgainAfterAContainerVanished lists a container that
// is gone before its inspection. One such container is listed again and the
// complete inventory is returned; a container that vanishes from two
// listings in a row leaves the roots unknown instead of a partial inventory.
func TestContainerImagesListsAgainAfterAContainerVanished(t *testing.T) {
	binary, _, images := fakeContainerDocker(t, 70)
	builder := BuildxBuilder{DockerBinary: binary}
	ghost := filepath.Join(filepath.Dir(binary), "ghost")
	if err := os.WriteFile(ghost, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := builder.ContainerImages(t.Context())
	if err != nil {
		t.Fatalf("after one vanished container: %v", err)
	}
	for _, image := range images {
		if !roots[image] {
			t.Fatalf("after one vanished container the root %s is missing", image)
		}
	}
	if left, _ := os.ReadFile(ghost); strings.TrimSpace(string(left)) != "0" {
		t.Fatalf("the inventory was not listed again: %q", left)
	}
	if err := os.WriteFile(ghost, []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if roots, err := builder.ContainerImages(t.Context()); err == nil || roots != nil || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("two vanished listings in a row: %d roots, %v", len(roots), err)
	}
}

// TestContainerImagesRefusesAReplyOverItsLimit makes the container list
// larger than the structured output limit. The reply is refused as a whole,
// never parsed as a shortened inventory.
func TestContainerImagesRefusesAReplyOverItsLimit(t *testing.T) {
	binary, _, _ := fakeContainerDocker(t, 1)
	if err := os.WriteFile(filepath.Join(filepath.Dir(binary), "flood"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if 140000*65 <= machineOutputLimit {
		t.Fatal("the flood does not exceed the limit")
	}
	roots, err := BuildxBuilder{DockerBinary: binary}.ContainerImages(t.Context())
	if err == nil || roots != nil || !strings.Contains(err.Error(), fmt.Sprintf("exceeds %d bytes", machineOutputLimit)) {
		t.Fatalf("an oversized reply: %d roots, %v", len(roots), err)
	}
}

// TestEvictionCleanupOnAnotherEngineStaysBlocked reproduces the cleanup of an
// unfinished removal after the worker was connected to another Engine. The
// cleanup refuses before it touches any image, ends blocked after its retry
// limit, and a Retry that reopens it ends blocked again: nothing is removed,
// completed or forgotten on the ground of another Engine, so the key stays
// held by its eviction until the original Engine is reachable again.
func TestEvictionCleanupOnAnotherEngineStaysBlocked(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "docker")
	calls := filepath.Join(directory, "calls")
	script := `#!/bin/sh
echo "$*" >> "` + calls + `"
case "$1" in
info) echo '{"ID":"engine-b","OSType":"linux","Architecture":"x86_64","DriverStatus":[]}' ;;
ps) ;;
*) echo "unexpected Docker call" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	evicting := retentionTestArtifact("k", "1")
	evicting.Status, evicting.CleanupPending = ArtifactFailed, true
	evicting.Eviction = &ArtifactEviction{Phase: EvictionRemoving, Reason: "unreferenced", Generation: evicting.Generation, AttemptID: evicting.Attempt.ID}
	repository := &cleanupRepository{artifact: evicting}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, BuildxBuilder{DockerBinary: binary, OwnerScope: "owner"}, WorkerConfig{Service: ServiceConfig{BaseImage: "base"}})
	if err != nil {
		t.Fatal(err)
	}
	for retry := range 2 {
		for range ArtifactCleanupMaxAttempts + 2 {
			_, _ = worker.cleanupOne(t.Context())
		}
		a := repository.artifact
		if repository.blocked != retry+1 || repository.completed || !a.CleanupBlocked || !a.EvictionRemoving() || a.Attempt == nil || a.Attempt.ID != evicting.Attempt.ID ||
			!strings.Contains(a.CleanupFailure, "another Engine or platform") {
			t.Fatalf("after Retry %d: blocked=%d completed=%v artifact=%+v", retry, repository.blocked, repository.completed, a)
		}
		// The Retry of the profile or of the operator reopens the cleanup of
		// the same attempt with a fresh budget.
		repository.artifact.CleanupPending, repository.artifact.CleanupBlocked, repository.artifact.CleanupAttempts = true, false, 0
	}
	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(recorded)), "\n") {
		if !strings.HasPrefix(line, "info ") && !strings.HasPrefix(line, "ps ") {
			t.Fatalf("cleanup on another Engine called Docker with %q", line)
		}
	}
}
