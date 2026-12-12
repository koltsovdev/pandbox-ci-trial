package tools

import (
	"context"

	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
)

func localTestImage(image string) artifact.LocalImage {
	return artifact.LocalImage{EngineID: "test-engine", ImageID: image, Platform: "linux/amd64"}
}

// Adds only the Engine/local-export contract to existing command fixtures. Their
// original process cancellation, probes and error branches still execute.
func localDockerFixtureScript(script string) string {
	return `#!/bin/sh
if [ "$1" = info ] || [ "$1 $2" = "image inspect" ]; then if [ -n "${PANDBOX_TEST_TRACE:-}" ]; then printf '%s\n' "$*" >> "$PANDBOX_TEST_TRACE"; fi; fi
if [ "$1 $2" = "buildx inspect" ]; then printf "Driver: docker\n"; exit 0; fi
if [ "$1" = info ]; then printf '%s\n' '{"ID":"test-engine","OSType":"linux","Architecture":"x86_64","NCPU":1}'; exit 0; fi
if [ "$1 $2" = 'image inspect' ]; then
 for arg in "$@"; do last="$arg"; done
 case "$last" in
 pandbox-build-base:*|pandbox-build-prerequisite:*) printf 'No such image\n' >&2; exit 1;;
 sha256:*) printf '{"Id":"%s","Os":"linux","Architecture":"amd64"}\n' "$last";;
 *) cat "$(dirname "$0")/local-image-fixture.json";;
 esac
 exit 0
fi
fixture_capture(){
 fixture_metadata=''; fixture_owner=''; fixture_attempt=''; fixture_key=''; fixture_input=''
 while [ "$#" -gt 0 ]; do
  case "$1" in
   --metadata-file) shift; fixture_metadata="$1";;
   --label) shift; case "$1" in
    io.pandbox.artifact-owner=*) fixture_owner="${1#*=}";;
    io.pandbox.artifact-attempt=*) fixture_attempt="${1#*=}";;
    io.pandbox.artifact-build-key=*) fixture_key="${1#*=}";;
    io.pandbox.artifact-input=*) fixture_input="${1#*=}";;
   esac;;
  esac
  shift
 done
 fixture_id="${PANDBOX_TEST_DIGEST:-sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd}"
 printf '{"Id":"%s","Os":"linux","Architecture":"amd64","Config":{"Labels":{"io.pandbox.artifact-owner":"%s","io.pandbox.artifact-attempt":"%s","io.pandbox.artifact-build-key":"%s","io.pandbox.artifact-input":"%s"}}}\n' "$fixture_id" "$fixture_owner" "$fixture_attempt" "$fixture_key" "$fixture_input" > "$(dirname "$0")/local-image-fixture.json"
 trap 'if [ -n "$fixture_metadata" ]; then printf "{\"containerimage.config.digest\":\"%s\",\"containerimage.digest\":\"sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee\"}\n" "$fixture_id" > "$fixture_metadata"; fi' EXIT
}
if [ "$1 $2" = 'buildx build' ]; then fixture_capture "$@"; fi
` + strings.TrimPrefix(script, "#!/bin/sh\n")
}

type verificationRecoveryRepository struct {
	workerRepositoryStub
	claims, reads, finishes      int
	attempts                     int64
	blocking                     string
	readDeadline, finishDeadline bool
	savedFailure                 *Failure
}

func (r *verificationRecoveryRepository) ArtifactVerificationCandidate(ctx context.Context) (Artifact, bool, error) {
	r.reads++
	_, r.readDeadline = ctx.Deadline()
	if r.blocking == "read" {
		<-ctx.Done()
		return Artifact{}, false, ctx.Err()
	}
	attempts := r.attempts
	if attempts == 0 {
		attempts = 1
	}
	return Artifact{BuildKey: "verify", Status: ArtifactReady, VerificationAttempts: attempts}, true, nil
}
func (r *verificationRecoveryRepository) FinishArtifactVerification(ctx context.Context, a Artifact, f *Failure) (bool, error) {
	r.finishes++
	_, r.finishDeadline = ctx.Deadline()
	r.savedFailure = f
	if r.blocking == "finish" {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return true, nil
}
func (r *verificationRecoveryRepository) ClaimArtifact(context.Context, string, time.Duration) (Artifact, bool, error) {
	r.claims++
	return Artifact{}, false, nil
}

type verificationRecoveryBuilder struct {
	builderStub
	blocking bool
	calls    int
	deadline bool
}

func (b *verificationRecoveryBuilder) VerifyArtifact(ctx context.Context, _ Artifact) error {
	b.calls++
	_, b.deadline = ctx.Deadline()
	if b.blocking {
		<-ctx.Done()
		return ctx.Err()
	}
	return &ClassifiedError{Class: FailureInfrastructure, Code: "engine_unavailable", Message: "Temporary Engine outage"}
}
func TestLocalVerificationStaysOffBuildSlotAndBoundsEveryBoundary(t *testing.T) {
	for _, phase := range []string{"read", "inspect", "finish", "retry"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &verificationRecoveryRepository{blocking: phase}
				b := &verificationRecoveryBuilder{blocking: phase == "inspect"}
				w, err := NewWorker(r, []ReleaseProvider{providerStub{}}, b, WorkerConfig{Service: ServiceConfig{BaseImage: "base"}, BuildTimeout: time.Second})
				if err != nil {
					t.Fatal(err)
				}
				err = w.VerifyLegacyArtifacts(t.Context())
				if err == nil {
					t.Fatal("outage reported success")
				}
				if !r.readDeadline {
					t.Fatal("Mongo read has no deadline")
				}
				if phase != "read" && (!b.deadline || !r.finishDeadline) {
					t.Fatal("Docker or Mongo completion has no deadline")
				}
				if phase == "inspect" && (r.savedFailure == nil || r.savedFailure.Class != FailureInfrastructure || !errors.Is(err, context.DeadlineExceeded)) {
					t.Fatalf("timeout became missing-image proof: %v %+v", err, r.savedFailure)
				}
				for range 3 {
					_ = w.VerifyLegacyArtifacts(t.Context())
				}
				if r.claims != 0 || r.reads != 4 {
					t.Fatalf("verification took a build claim or skipped a read: reads=%d claims=%d", r.reads, r.claims)
				}
			})
		})
	}
}

func TestLocalVerificationExhaustedReservationDoesNotDispatchDocker(t *testing.T) {
	r := &verificationRecoveryRepository{attempts: ArtifactMaxAttempts + 1}
	b := &verificationRecoveryBuilder{}
	w, err := NewWorker(r, []ReleaseProvider{providerStub{}}, b, WorkerConfig{Service: ServiceConfig{BaseImage: "base"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.VerifyLegacyArtifacts(t.Context()); err == nil {
		t.Fatal("exhausted verification reported success")
	}
	if b.calls != 0 || r.finishes != 1 || r.savedFailure == nil || r.savedFailure.Class != FailureInfrastructure || r.savedFailure.Code != "artifact_verification_retry_exhausted" {
		t.Fatalf("crashed last reservation dispatched again: calls=%d failure=%+v", b.calls, r.savedFailure)
	}
}

func TestPublishedImageAbsenceRequiresExactReadbacks(t *testing.T) {
	local := localTestImage("sha256:" + strings.Repeat("a", 64))
	attemptID := strings.Repeat("1", 64)
	attempt := &MaterializationAttempt{ID: attemptID, Locator: "pandbox-artifact:" + attemptID,
		EngineID: local.EngineID, Candidate: &local}
	for _, tc := range []struct {
		name, lookup, aliases, engine string
		missing                       bool
	}{
		{name: "exact ID and locator absent", missing: true},
		{name: "unrelated not found", lookup: "socket not found"},
		{name: "another image reported missing", lookup: "Error: No such image: sha256:" + strings.Repeat("b", 64)},
		{name: "not found inside transport output", lookup: "transport unavailable\nError: No such image: " + local.ImageID},
		{name: "exact ID with interrupted exit", lookup: "interrupted"},
		{name: "owned locator still names the image", aliases: "present"},
		{name: "locator read is unknown", aliases: "unknown"},
		{name: "Engine mismatch", engine: "wrong"},
		{name: "Engine platform mismatch", engine: "platform"},
		{name: "Engine changes across the negative lookup", engine: "swap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, "docker")
			t.Setenv("FROZEN_IMAGE", local.ImageID)
			t.Setenv("FROZEN_LOOKUP", tc.lookup)
			t.Setenv("FROZEN_ALIASES", tc.aliases)
			t.Setenv("FROZEN_ENGINE", tc.engine)
			sh := `#!/bin/sh
if [ "$1" = info ]; then
  engine=test-engine
  arch=x86_64
  case "$FROZEN_ENGINE" in
    wrong) engine=wrong-engine;;
    platform) arch=aarch64;;
    swap) if [ -f "$0.seen" ]; then engine=wrong-engine; else touch "$0.seen"; fi;;
  esac
  printf '{"ID":"%s","OSType":"linux","Architecture":"%s","NCPU":1}\n' "$engine" "$arch"
  exit 0
fi
if [ "$1 $2" != "image inspect" ]; then exit 91; fi
if [ "$5" = "$FROZEN_IMAGE" ]; then
  case "$FROZEN_LOOKUP" in
    interrupted) printf 'Error: No such image: %s\n' "$5" >&2; exit 124;;
    "") printf 'Error response from daemon: No such image: %s\n' "$5" >&2;;
    *) printf '%s\n' "$FROZEN_LOOKUP" >&2;;
  esac
  exit 1
fi
case "$FROZEN_ALIASES" in
  present) printf '{"Id":"%s","Os":"linux","Architecture":"amd64"}\n' "$FROZEN_IMAGE"; exit 0;;
  unknown) printf 'transport not found\n' >&2;;
  *) printf 'Error: No such image: %s\n' "$5" >&2;;
esac
exit 1
`
			if err := os.WriteFile(binary, []byte(sh), 0700); err != nil {
				t.Fatal(err)
			}
			b := BuildxBuilder{DockerBinary: binary, EngineID: local.EngineID}
			a := Artifact{Status: ArtifactReady, Image: local.ImageID, Platform: local.Platform, LocalImage: local, Attempt: attempt}
			if err := b.VerifyArtifact(t.Context(), a); err == nil || artifactImageMissing(err) != tc.missing {
				t.Fatalf("missing=%t, want %t, error=%v", artifactImageMissing(err), tc.missing, err)
			}
		})
	}
}
