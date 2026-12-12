package tools

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const finiteCleanupDocker = `#!/bin/sh
set -eu
state=$(dirname "$0")
for arg in "$@"; do last="$arg"; done
printf '%s\n' "$*" >> "$state/calls"
if [ "$1" = info ]; then echo '{"ID":"test-engine","OSType":"linux","Architecture":"amd64"}'; exit 0; fi
case "$1 $2" in
  'image ls')
    case "$*" in
      *label=io.pandbox.artifact-owner=owner*label=io.pandbox.artifact-build-key=BUILDKEY*label=io.pandbox.artifact-attempt=ATTEMPT*)
        if [ -e "$state/owned-present" ]; then echo 'sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd'; fi; exit 0;;
    esac
    exit 0;;
  'image rm')
    case "$last" in
      sha256:dddd*) rm -f "$state/owned-present"; exit 0;;
      pandbox-build-prerequisite:*) rm -f "$state/prerequisite-present"; exit 0;;
    esac;;
  'image inspect')
    case "$last" in
      BASE) echo '{"io.pandbox.dependencies.base":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","io.pandbox.runtime.protocol":"current","io.pandbox.runtime.contract":"current"}'; exit 0;;
      sha256:cccc*) echo '{"Id":"sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","Os":"linux","Architecture":"amd64"}'; exit 0;;
      pandbox-build-prerequisite:*)
        if [ -e "$state/prerequisite-present" ]; then printf '%s\n' 'sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc'; exit 0; fi;;
    esac
    printf 'No such image\n' >&2; exit 1;;
esac
exit 99
`

func finiteCleanupFixture(t *testing.T) (BuildxBuilder, Artifact, string) {
	t.Helper()
	dir := t.TempDir()
	base := "sha256:" + strings.Repeat("b", 64)
	buildKey, attemptID := strings.Repeat("e", 64), strings.Repeat("a", 64)
	script := strings.NewReplacer("BUILDKEY", buildKey, "ATTEMPT", attemptID, "BASE", base).Replace(finiteCleanupDocker)
	binary := filepath.Join(dir, "docker")
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"owned-present", "prerequisite-present"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The production shape: Solve dispatched, exporter output saved, import
	// never confirmed, artifact failed long ago.
	a := Artifact{BuildKey: buildKey, Status: ArtifactFailed, BaseImage: base, Platform: "linux/amd64", UpdatedAt: time.Now().Add(-2 * abandonedAttemptQuietPeriod), Attempt: &MaterializationAttempt{
		EngineID: "test-engine", ID: attemptID, Locator: "pandbox-artifact:" + attemptID, Dispatched: true,
		Output: &MaterializationOutput{Repository: "localhost:5000/pandbox", Metadata: localExporterMetadata{ManifestDigest: "sha256:" + strings.Repeat("f", 64)}},
	}}
	return BuildxBuilder{DockerBinary: binary, OwnerScope: "owner"}, a, dir
}

func TestAbandonedInterruptedAttemptIsResolvedByOwnerLabels(t *testing.T) {
	b, a, dir := finiteCleanupFixture(t)
	if err := b.cleanupUnpublishedAttempt(t.Context(), a); err != nil {
		t.Fatalf("abandoned attempt was not resolved: %v", err)
	}
	for _, name := range []string{"owned-present", "prerequisite-present"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Fatalf("%s survived resolution", name)
		}
	}
	if err := b.cleanupUnpublishedAttempt(t.Context(), a); err != nil {
		t.Fatalf("repeated resolution is not idempotent: %v", err)
	}
}

func TestRecentInterruptedAttemptWaitsForQuietPeriod(t *testing.T) {
	b, a, dir := finiteCleanupFixture(t)
	a.UpdatedAt = time.Now().Add(-time.Minute)
	err := b.cleanupUnpublishedAttempt(t.Context(), a)
	var pending *CleanupPendingError
	if !errors.As(err, &pending) || !pending.Until.Equal(a.UpdatedAt.Add(abandonedAttemptQuietPeriod)) {
		t.Fatalf("recent attempt was not deferred to its quiet period: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "owned-present")); err != nil {
		t.Fatal("a possibly live attempt image was removed")
	}
}

func TestAbandonedAttemptResolutionRequiresOwnerScope(t *testing.T) {
	b, a, dir := finiteCleanupFixture(t)
	b.OwnerScope = ""
	if err := b.cleanupUnpublishedAttempt(t.Context(), a); err == nil {
		t.Fatal("resolution without owner scope reported success")
	}
	if _, err := os.Stat(filepath.Join(dir, "owned-present")); err != nil {
		t.Fatal("image removed without owner proof")
	}
}

func TestCleanupBlocksOnceAfterRetryLimit(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	// The production counter is far beyond the limit; one resolution pass
	// still runs first and only its failure becomes terminal.
	artifact := Artifact{BuildKey: strings.Repeat("a", 64), Generation: 3, Status: ArtifactFailed, CleanupPending: true, CleanupAttempts: 49_600}
	repository := &cleanupRepository{artifact: artifact}
	cleaner := &cleanupBuilder{failures: 100}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, cleaner, WorkerConfig{Service: ServiceConfig{BaseImage: "sha256:base"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_, _ = worker.cleanupOne(context.Background())
	}
	if cleaner.calls != 1 || repository.blocked != 1 || repository.deferred || !repository.artifact.CleanupBlocked || repository.artifact.CleanupPending {
		t.Fatalf("cleanup was not terminal after one attempt: calls=%d blocked=%d deferred=%t artifact=%+v", cleaner.calls, repository.blocked, repository.deferred, repository.artifact)
	}
	if repository.artifact.CleanupFailure == "" {
		t.Fatal("blocked cleanup lost its sanitized reason")
	}
	if count := strings.Count(logs.String(), `"event":"artifact_cleanup_blocked"`); count != 1 {
		t.Fatalf("blocked warning emitted %d times:\n%s", count, logs.String())
	}
	if !strings.Contains(logs.String(), `"failure_message":`) {
		t.Fatalf("blocked warning has no failure message:\n%s", logs.String())
	}
}

type pendingCleanupBuilder struct {
	cleanupBuilder
	until time.Time
}

func (b *pendingCleanupBuilder) CleanupArtifactResources(context.Context, Artifact) error {
	b.calls++
	return &CleanupPendingError{Until: b.until, Err: errors.New("interrupted build outcome remains uncertain")}
}

func TestPendingCleanupDefersToQuietPeriodWithoutBlocking(t *testing.T) {
	artifact := Artifact{BuildKey: strings.Repeat("a", 64), Generation: 3, Status: ArtifactFailed, CleanupPending: true, CleanupAttempts: 49_600}
	repository := &cleanupRepository{artifact: artifact}
	cleaner := &pendingCleanupBuilder{until: time.Now().Add(time.Hour)}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, cleaner, WorkerConfig{Service: ServiceConfig{BaseImage: "sha256:base"}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = worker.cleanupOne(context.Background())
	if repository.blocked != 0 || !repository.deferred || repository.deferredDelay < 59*time.Minute {
		t.Fatalf("pending cleanup: blocked=%d deferred=%t delay=%s", repository.blocked, repository.deferred, repository.deferredDelay)
	}
	if !strings.Contains(repository.deferredReason, "interrupted build outcome remains uncertain") {
		t.Fatalf("persisted cleanup reason is not the real cause: %q", repository.deferredReason)
	}
}
