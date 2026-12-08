package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setFixtureBuilderStart(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "new-running")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data := strings.Replace(string(raw), `"State":{`, `"State":{"StartedAt":"2026-11-27T23:50:00Z",`, 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestOrphanManagedSolveNeedsAuthorityAndConfirmedStop(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		authorize, ambiguous bool
	}{
		{name: "confirmed stop", authorize: true},
		{name: "ambiguous stop", authorize: true, ambiguous: true},
		{name: "no authority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _, root := managedLifecycleFixture(t, "new-running", "always", true)
			setFixtureBuilderStart(t, root)
			setStoppedFixtureStart(t, root)
			prependRecoveryDockerFixture(t, b, `case "$1 $2" in
'container stop') if [ -f "${0%/*}/lose-stop" ]; then
 printf 'stop %s\n' "$5" >> "${0%/*}/operations"
 printf new-stopped > "${0%/*}/state"
 exit 1; fi;;
esac`)
			if tc.ambiguous {
				if err := os.WriteFile(filepath.Join(root, "lose-stop"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			a := interruptedManagedArtifact(currentManagedID)
			ctx := context.WithValue(t.Context(), managedRecoveryAuthorityKey{}, managedRecoveryAuthority(func(context.Context, Artifact) error {
				if !tc.authorize {
					return ErrWorkerOwnership
				}
				return nil
			}))
			started := time.Now()
			if gone := b.managedAttemptStopped(ctx, a); gone != (tc.authorize && !tc.ambiguous) || time.Since(started) > 30*time.Second {
				t.Fatalf("orphan recovery settled=%t, elapsed=%s", gone, time.Since(started))
			}
			calls := managedFixtureOperations(t, root)
			if strings.Contains(calls, "stop "+currentManagedID) != tc.authorize ||
				strings.Contains(calls, "remove ") || strings.Contains(calls, "create ") || strings.Contains(calls, "start ") {
				t.Fatalf("unexpected builder mutations: %s", calls)
			}
			if tc.authorize && !tc.ambiguous {
				m, current, _, err := b.managedContainer(ctx)
				if err != nil || current == nil || current.ID != currentManagedID || current.State.Running || !current.usesState(m) {
					t.Fatalf("stopped container did not preserve the cache volume: %+v %v", current, err)
				}
			}
		})
	}
}

func setStoppedFixtureStart(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "new-stopped")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data := strings.Replace(string(raw), `"State":{`, `"State":{"StartedAt":"2026-11-27T23:50:00Z",`, 1)
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func prependRecoveryDockerFixture(t *testing.T, b BuildxBuilder, commands string) {
	t.Helper()
	fixture, err := os.ReadFile(b.DockerBinary)
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" + commands + "\n" + strings.TrimPrefix(string(fixture), "#!/bin/sh\n")
	if err := os.WriteFile(b.DockerBinary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func interruptedManagedArtifact(builderID string) Artifact {
	id := strings.Repeat("c", 64)
	return Artifact{BuildKey: strings.Repeat("a", 64), BuildInputDigest: strings.Repeat("b", 64), Platform: "linux/amd64",
		Attempt: &MaterializationAttempt{ID: id, Locator: "pandbox-artifact:" + id, EngineID: "lifecycle-engine", BuilderContainerID: builderID, Dispatched: true}}
}

func TestManagedRecoveryRequiresExactAbsence(t *testing.T) {
	for _, test := range []struct {
		name, state, response string
		gone                  bool
	}{
		{"exact ID absent", "new-running", `echo "Error: No such container: $5" >&2; exit 1`, true},
		{"other ID reported absent", "new-running", `echo 'Error: No such container: other' >&2; exit 1`, false},
		{"inspect timeout", "new-running", `echo 'Error: context deadline exceeded' >&2; exit 1`, false},
		{"saved builder still exists", "absent", `echo "$5"; exit 0`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			b, _, root := managedLifecycleFixture(t, test.state, "always", true)
			setFixtureBuilderStart(t, root)
			prependRecoveryDockerFixture(t, b, `case "$1 $2 $5" in
"container inspect `+previousManagedID+`") `+test.response+`;;
esac`)
			if gone := b.managedAttemptStopped(t.Context(), interruptedManagedArtifact(previousManagedID)); gone != test.gone {
				t.Fatalf("managed attempt stopped = %t, want %t", gone, test.gone)
			}
			if calls := managedFixtureOperations(t, root); strings.Contains(calls, "stop ") || strings.Contains(calls, "remove ") {
				t.Fatalf("absence check mutated a builder: %s", calls)
			}
		})
	}
}

func TestRetiredManagedAttemptKeepsLateAliasUntilCleanupIsDue(t *testing.T) {
	b, _, root := managedLifecycleFixture(t, "new-stopped", "always", true)
	b.OwnerScope = "installation"
	a := interruptedManagedArtifact(previousManagedID)
	a.Status, a.CleanupPending, a.CleanupFailure = ArtifactFailed, true, ManagedSolveStopped
	a.Attempt.Finished = true
	due := time.Now().Add(time.Hour)
	a.CleanupNextAttemptAt = &due
	alias := managedOutputAlias(a.Attempt)
	image := "sha256:" + strings.Repeat("e", 64)
	path := filepath.Join(root, "late-alias")
	if err := os.WriteFile(path, []byte(image), 0600); err != nil {
		t.Fatal(err)
	}
	imageJSON := `{"Id":"` + image + `","Os":"linux","Architecture":"amd64","Config":{"Labels":{` +
		`"io.pandbox.artifact-owner":"` + b.OwnerScope + `","io.pandbox.artifact-attempt":"` + a.Attempt.ID +
		`","io.pandbox.artifact-build-key":"` + a.BuildKey + `","io.pandbox.artifact-input":"` + a.BuildInputDigest + `"}}}`
	prependRecoveryDockerFixture(t, b, `case "$1 $2" in
'ps -aq') exit 0;;
'image inspect')
 if [ "$5" != '`+alias+`' ] || [ ! -f "${0%/*}/late-alias" ]; then echo 'Error: no such image' >&2; exit 1; fi
 if [ "$4" = '{{.Id}}' ]; then cat "${0%/*}/late-alias"; else echo '`+imageJSON+`'; fi
 exit 0;;
'image rm')
 test "$3" = '`+alias+`' || exit 80
 if [ -f "${0%/*}/cleanup-refused" ]; then echo 'fixture cleanup refused' >&2; exit 1; fi
 rm "${0%/*}/late-alias"; exit 0;;
esac`)
	var pending *CleanupPendingError
	if err := b.CleanupArtifactResources(t.Context(), a); !errors.As(err, &pending) || !pending.Until.Equal(due) {
		t.Fatalf("cleanup must leave the late alias until its deadline: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("late alias did not survive the quiet interval: %v", err)
	}
	due = time.Now().Add(-time.Second)
	denied := filepath.Join(root, "cleanup-refused")
	if err := os.WriteFile(denied, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := b.CleanupArtifactResources(t.Context(), a); err == nil {
		t.Fatal("failed removal was acknowledged")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != image {
		t.Fatalf("late alias did not survive a failed removal: %s %v", data, err)
	}
	if err := os.Remove(denied); err != nil {
		t.Fatal(err)
	}
	if err := b.CleanupArtifactResources(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("due alias was not removed: %v", err)
	}
}
