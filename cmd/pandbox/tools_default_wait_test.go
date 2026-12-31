package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// The driver's ErrDeadlineWouldBeExceeded wraps context.DeadlineExceeded
// while the caller's context is still live.
var errDriverDeadline = fmt.Errorf("operation would exceed its deadline: %w", context.DeadlineExceeded)

// defaultWaitStore answers the Default wait from fixed values. After
// readsBeforeEnd profile reads (negative: never), the next profile read
// returns endErr, or blocks until its context ends when endErr is nil.
type defaultWaitStore struct {
	mu             sync.Mutex
	revision       int64
	requestErr     error
	profile        environment.Profile
	worker         tools.WorkerState
	readsBeforeEnd int
	endErr         error
	reads          int
	requests       int
	workerReads    int
	closed         bool
}

func (s *defaultWaitStore) WorkerState(ctx context.Context) (tools.WorkerState, error) {
	s.mu.Lock()
	s.workerReads++
	s.mu.Unlock()
	return s.worker, ctx.Err()
}

func (s *defaultWaitStore) RequestToolsReconcile(context.Context) (int64, error) {
	s.requests++
	return s.revision, s.requestErr
}

func (s *defaultWaitStore) RetryArtifact(context.Context, string, int64, string, int) (tools.Artifact, error) {
	return tools.Artifact{}, errors.New("unexpected retry")
}

func (s *defaultWaitStore) Artifact(context.Context, string) (tools.Artifact, error) {
	return tools.Artifact{}, errors.New("unexpected artifact read")
}

func (s *defaultWaitStore) EnvironmentProfile(ctx context.Context, _, _ string) (environment.Profile, error) {
	s.mu.Lock()
	end := s.readsBeforeEnd >= 0 && s.reads >= s.readsBeforeEnd
	s.reads++
	s.mu.Unlock()
	if end {
		if s.endErr != nil {
			return environment.Profile{}, s.endErr
		}
		<-ctx.Done()
		return environment.Profile{}, ctx.Err()
	}
	return environment.Profile{ID: environment.DefaultProfileID}, nil
}

// ProjectEnvironmentProfiles returns the projection the test describes.
func (s *defaultWaitStore) ProjectEnvironmentProfiles(ctx context.Context, _ []environment.Profile, _ tools.ServiceConfig, _ time.Time) ([]environment.Profile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []environment.Profile{s.profile}, nil
}

func (s *defaultWaitStore) Close(context.Context) error {
	s.closed = true
	return nil
}

func publishedDefault(t *testing.T, state string) environment.Profile {
	t.Helper()
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "policy"}
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 2,
		Definition: environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{}}}
	release := environment.Resolution{Platform: base.Platform, LocalImage: base, WorkspaceImage: base.ImageID,
		Composition: &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(), Verification: verification, Keys: []string{}}}
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, _ = release.Identity()
	profile.UnitReady = &release
	if profile.PublishedComposition() == nil {
		t.Fatal("fixture release is not published")
	}
	profile.Preparation = &environment.Preparation{State: state, Stage: state}
	return profile
}

func runReconcile(t *testing.T, store *defaultWaitStore, args ...string) (string, string, time.Duration, error) {
	t.Helper()
	previous := openToolStore
	t.Cleanup(func() { openToolStore = previous })
	openToolStore = func(context.Context, config.Getenv) (toolControlStore, error) { return store, nil }
	var stdout, stderr bytes.Buffer
	if len(args) == 0 || args[0] != "wait" {
		args = append([]string{"reconcile"}, args...)
	}
	var handled bool
	var elapsed time.Duration
	var err error
	// The command waits out its timeout on the clock of the bubble.
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		handled, err = runToolsCommand(context.Background(), args, func(string) string { return "" }, &stdout, &stderr)
		elapsed = time.Since(started)
	})
	if !handled || !store.closed {
		t.Fatalf("handled %v, store closed %v", handled, store.closed)
	}
	return stdout.String(), stderr.String(), elapsed, err
}

func runDefaultWait(t *testing.T, store *defaultWaitStore, timeout string) (string, string, error) {
	t.Helper()
	stdout, stderr, elapsed, err := runReconcile(t, store, "--wait", "--require-ready", "default", "--timeout", timeout)
	if limit, _ := time.ParseDuration(timeout); elapsed > limit {
		t.Fatalf("returned after %s, the timeout is %s", elapsed, timeout)
	}
	return stdout, stderr, err
}

func requireDeadline(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "wait for default profile: ") {
		t.Fatalf("error = %v, want the wait deadline", err)
	}
}

// The case captured in the public cold install (trial run 47982408473).
func TestDefaultWaitSaysWhichLookupItIsWaitingOnInPlainWords(t *testing.T) {
	next := time.Date(2026, 12, 8, 4, 21, 33, 192000000, time.UTC)
	store := &defaultWaitStore{revision: 1, readsBeforeEnd: -1, worker: tools.WorkerState{RequestedRevision: 1},
		profile: environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{
			State: "retry_wait", Stage: "resolving_versions", Source: "mise versions", ReasonCode: "subprocess_failed",
			Reason: "Version discovery failed at mise.ls-remote.", Attempt: 6, NextAttemptAt: &next, Component: "GitHub CLI", Lookup: true}}}
	stdout, stderr, err := runDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	want := "Default is waiting to look up GitHub CLI versions. The lookup failed on attempt 6. Pandbox will retry at 2026-12-08 04:21:33 UTC.\n" +
		"details: retry_wait at resolving_versions; source mise versions; subprocess_failed Version discovery failed at mise.ls-remote.; attempt 6; next attempt 2026-12-08T04:21:33Z; reconcile requested 1, completed 0\n"
	if stdout != "" || stderr != want {
		t.Fatalf("stdout %q\nstderr %q\nwant   %q", stdout, stderr, want)
	}
}

func TestDefaultWaitSaysWhichUnitItIsInstalling(t *testing.T) {
	store := &defaultWaitStore{revision: 1, readsBeforeEnd: -1, worker: tools.WorkerState{RequestedRevision: 1},
		profile: environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{
			State: "running", Stage: "installing", Attempt: 1, Component: "Codex 0.174.0",
			Reason: "see https://user:secret@registry.example/codex"}}}
	_, stderr, err := runDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	want := "Default is installing Codex 0.174.0.\n" +
		"details: running at installing; see https://[redacted]@registry.example/codex; attempt 1; reconcile requested 1, completed 0\n"
	if stderr != want {
		t.Fatalf("stderr %q\nwant   %q", stderr, want)
	}
}

func TestDefaultWaitTellsReadyButUnacknowledgedApart(t *testing.T) {
	profile := publishedDefault(t, "ready")
	store := &defaultWaitStore{revision: 4, readsBeforeEnd: -1, profile: profile, worker: tools.WorkerState{RequestedRevision: 4, CompletedRevision: 3}}
	stdout, stderr, err := runDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	want := "Default is ready, but the builder has not confirmed it yet.\ndetails: release " + profile.UnitReady.ReleaseID()[:12] + "; reconcile requested 4, completed 3\n"
	if stdout != "" || stderr != want {
		t.Fatalf("stdout %q\nstderr %q\nwant   %q", stdout, stderr, want)
	}

	store = &defaultWaitStore{revision: 4, readsBeforeEnd: -1, profile: profile, worker: tools.WorkerState{RequestedRevision: 4, CompletedRevision: 4}}
	stdout, stderr, err = runDefaultWait(t, store, "2500ms")
	if err != nil || stderr != "" || stdout != "Default profile ready at revision 2: "+profile.UnitReady.ReleaseID()+"\n" {
		t.Fatalf("acknowledged: err %v stdout %q stderr %q", err, stdout, stderr)
	}
}

// A read that outlives the deadline still ends the command on time, with the
// last complete observation or, without one, a sentence that says so.
func TestDefaultWaitAnswersWhenAReadExpires(t *testing.T) {
	queued := environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{State: "queued", Stage: "waiting_for_tools", Component: "Claude Code 2.1.337"}}
	store := &defaultWaitStore{revision: 4, readsBeforeEnd: 1, worker: tools.WorkerState{RequestedRevision: 4, CompletedRevision: 3}, profile: queued}
	_, stderr, err := runDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	if want := "Default is waiting to install Claude Code 2.1.337.\ndetails: queued at waiting_for_tools; reconcile requested 4, completed 3\n"; stderr != want {
		t.Fatalf("stderr %q, want %q", stderr, want)
	}

	store = &defaultWaitStore{revision: 4, readsBeforeEnd: 0}
	_, stderr, err = runDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	if want := "Default could not be checked: Pandbox could not read its state in time.\ndetails: no complete observation; reconcile requested 4\n"; stderr != want {
		t.Fatalf("stderr %q, want %q", stderr, want)
	}
}

// The driver can report a deadline while the command's own context is live;
// the last good observation is still the answer, and it comes at once.
func TestDefaultWaitKeepsItsObservationWhenAReadReportsADeadline(t *testing.T) {
	queued := environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{State: "queued", Stage: "waiting_for_tools", Component: "Codex 0.174.0"}}
	store := &defaultWaitStore{revision: 2, readsBeforeEnd: 1, endErr: errDriverDeadline, worker: tools.WorkerState{RequestedRevision: 2}, profile: queued}
	_, stderr, elapsed, err := runReconcile(t, store, "--wait", "--require-ready", "default", "--timeout", "1m")
	requireDeadline(t, err)
	if elapsed > 5*time.Second {
		t.Fatalf("returned after %s", elapsed)
	}
	if want := "Default is waiting to install Codex 0.174.0.\ndetails: queued at waiting_for_tools; reconcile requested 2, completed 0\n"; stderr != want {
		t.Fatalf("stderr %q, want %q", stderr, want)
	}
}

// The request has its own timeout; when that one ends first, the reason is
// still saved. A timed-out update may already have taken effect.
func TestReconcileRequestThatTimesOutAloneIsReported(t *testing.T) {
	store := &defaultWaitStore{revision: 3, requestErr: errDriverDeadline, readsBeforeEnd: -1}
	_, stderr, elapsed, err := runReconcile(t, store, "--wait", "--require-ready", "default", "--timeout", "1m")
	if !errors.Is(err, context.DeadlineExceeded) || elapsed > 5*time.Second {
		t.Fatalf("error %v after %s", err, elapsed)
	}
	if want := "Default could not be checked: Pandbox could not confirm its request in time.\ndetails: the worker's reconcile revision could not be confirmed\n"; stderr != want {
		t.Fatalf("stderr %q, want %q", stderr, want)
	}
}

// --timeout also bounds opening the store, and a connection timeout of its
// own is reported the same way.
func TestDefaultWaitCountsTheStoreOpenInsideItsDeadline(t *testing.T) {
	previous := openToolStore
	t.Cleanup(func() { openToolStore = previous })
	for _, open := range []func(context.Context, config.Getenv) (toolControlStore, error){
		func(ctx context.Context, _ config.Getenv) (toolControlStore, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		func(context.Context, config.Getenv) (toolControlStore, error) { return nil, errDriverDeadline },
	} {
		openToolStore = open
		var stdout, stderr bytes.Buffer
		started := time.Now()
		_, err := runToolsCommand(context.Background(), []string{"reconcile", "--wait", "--require-ready", "default", "--timeout", "2500ms"},
			func(string) string { return "" }, &stdout, &stderr)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 2500*time.Millisecond {
			t.Fatalf("error %v after %s", err, time.Since(started))
		}
		if want := "Default could not be checked: Pandbox could not reach its database in time.\ndetails: the store was not reached\n"; stderr.String() != want {
			t.Fatalf("stderr %q, want %q", stderr.String(), want)
		}
	}
}

// Positive timeouts of two seconds or less stay valid: the close reserve is
// capped at a quarter of the requested duration.
func TestReconcileKeepsShortTimeoutsValid(t *testing.T) {
	store := &defaultWaitStore{revision: 5, readsBeforeEnd: -1}
	stdout, _, _, err := runReconcile(t, store, "--timeout", "1s")
	if err != nil || stdout != "Reconcile revision 5 accepted.\n" {
		t.Fatalf("request: err %v stdout %q", err, stdout)
	}
	profile := publishedDefault(t, "ready")
	store = &defaultWaitStore{revision: 5, readsBeforeEnd: -1, profile: profile, worker: tools.WorkerState{RequestedRevision: 5, CompletedRevision: 5}}
	stdout, _, _, err = runReconcile(t, store, "--wait", "--require-ready", "default", "--timeout", "1s")
	if err != nil || !strings.HasPrefix(stdout, "Default profile ready at revision 2: ") {
		t.Fatalf("wait: err %v stdout %q", err, stdout)
	}
	var out, stderr bytes.Buffer
	if _, err := runToolsCommand(context.Background(), []string{"reconcile", "--timeout", "0s"}, func(string) string { return "" }, &out, &stderr); err == nil {
		t.Fatal("a zero timeout was accepted")
	}
}

func TestDefaultObservationLinesAreBounded(t *testing.T) {
	long := strings.Repeat("é", 400)
	plain, details := defaultObservationLines(&defaultObservation{profile: environment.Profile{Preparation: &environment.Preparation{
		State: "retry_wait", Stage: long, Source: long, Reason: long, Component: long, Lookup: true}}}, 1)
	var out bytes.Buffer
	printDefaultObservation(&out, plain, details)
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "Default is waiting to look up ") || !strings.HasPrefix(lines[1], "details: ") {
		t.Fatalf("lines %q", lines)
	}
	for _, line := range lines {
		if len(line) > defaultObservationLimit+len("details: ") || strings.ContainsRune(line, '�') {
			t.Fatalf("line of %d bytes: %q", len(line), line)
		}
	}
}

func runFreshDefaultWait(t *testing.T, store *defaultWaitStore, timeout string) (string, string, error) {
	t.Helper()
	stdout, stderr, elapsed, err := runReconcile(t, store, "wait", "--require-admitted", "default", "--timeout", timeout)
	if limit, _ := time.ParseDuration(timeout); elapsed > limit {
		t.Fatalf("returned after %s, the timeout is %s", elapsed, timeout)
	}
	if store.requests != 0 || store.workerReads != 0 {
		t.Fatalf("a fresh wait requested %d reconciles and read the Worker's revisions %d times", store.requests, store.workerReads)
	}
	return stdout, stderr, err
}

// A fresh installation requests no reconcile. It is done when Default admits
// sandboxes on a verified unit-backed release, whatever revision the Worker
// has completed, and it names that release without claiming a revision.
func TestFreshDefaultWaitNamesTheAdmittedReleaseWithoutARequest(t *testing.T) {
	profile := publishedDefault(t, "ready")
	store := &defaultWaitStore{revision: 9, readsBeforeEnd: -1, profile: profile, worker: tools.WorkerState{RequestedRevision: 5, CompletedRevision: 0}}
	stdout, stderr, err := runFreshDefaultWait(t, store, "2500ms")
	if err != nil || stderr != "" || stdout != "Default admits sandboxes on release "+profile.UnitReady.ReleaseID()+".\n" {
		t.Fatalf("err %v stdout %q stderr %q", err, stdout, stderr)
	}
}

// The admitted release is checked before a newer candidate's failure: that
// failure ends the strict wait, not the fresh one.
func TestFreshDefaultWaitIsNotFailedByANewerCandidate(t *testing.T) {
	profile := publishedDefault(t, "failed")
	profile.Preparation.Reason = "Codex 0.175.0 could not be installed."
	store := &defaultWaitStore{revision: 3, readsBeforeEnd: -1, profile: profile, worker: tools.WorkerState{RequestedRevision: 3}}
	if stdout, _, err := runFreshDefaultWait(t, store, "2500ms"); err != nil || !strings.HasPrefix(stdout, "Default admits sandboxes on release ") {
		t.Fatalf("fresh wait: %v %q", err, stdout)
	}
	strict := &defaultWaitStore{revision: 3, readsBeforeEnd: -1, profile: profile, worker: tools.WorkerState{RequestedRevision: 3, CompletedRevision: 3}}
	if _, _, err := runDefaultWait(t, strict, "2500ms"); err == nil || err.Error() != "default environment preparation failed: Codex 0.175.0 could not be installed." {
		t.Fatalf("strict wait: %v", err)
	}
}

// Without an admitted unit-backed release the fresh wait keeps waiting: a
// legacy image release does not count, a failure with nothing published ends
// it, and its last observation claims no reconcile revision.
func TestFreshDefaultWaitNeedsAUnitBackedRelease(t *testing.T) {
	legacy := publishedDefault(t, "ready")
	ready := *legacy.UnitReady
	ready.Composition, ready.BuildContract = nil, environment.LegacyWorkspaceBuildContract
	ready.WorkspaceBuildKey, ready.EnvironmentFingerprint, _ = ready.Identity()
	legacy.UnitReady, legacy.Ready, legacy.PublishedDefinition = nil, &ready, legacy.Definition.PublicationDefinition()
	if admission := legacy.DecideAdmission(time.Now()); admission.State != environment.AdmissionAdmitted {
		t.Fatalf("legacy fixture is not admitted: %+v", admission)
	}
	legacy.Preparation = &environment.Preparation{State: "queued", Stage: "waiting_for_tools", Component: "Claude Code 2.1.337"}
	store := &defaultWaitStore{readsBeforeEnd: -1, profile: legacy, worker: tools.WorkerState{CompletedRevision: 7}}
	_, stderr, err := runFreshDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	if want := "Default is waiting to install Claude Code 2.1.337.\ndetails: queued at waiting_for_tools\n"; stderr != want {
		t.Fatalf("stderr %q, want %q", stderr, want)
	}

	failed := environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{State: "failed", Reason: "GitHub CLI 2.106.1 could not be installed."}}
	store = &defaultWaitStore{readsBeforeEnd: -1, profile: failed}
	if _, _, err := runFreshDefaultWait(t, store, "2500ms"); err == nil || err.Error() != "default environment preparation failed: GitHub CLI 2.106.1 could not be installed." {
		t.Fatalf("failed preparation: %v", err)
	}

	store = &defaultWaitStore{readsBeforeEnd: 0}
	_, stderr, err = runFreshDefaultWait(t, store, "2500ms")
	requireDeadline(t, err)
	if want := "Default could not be checked: Pandbox could not read its state in time.\ndetails: no complete observation\n"; stderr != want {
		t.Fatalf("stderr %q, want %q", stderr, want)
	}
}

func TestFreshDefaultWaitAcceptsOnlyDefault(t *testing.T) {
	for _, args := range [][]string{{"wait"}, {"wait", "--require-admitted", "codex"}, {"wait", "--require-admitted", "default", "extra"}, {"wait", "--require-admitted", "default", "--timeout", "0s"}} {
		var stdout, stderr bytes.Buffer
		if handled, err := runToolsCommand(context.Background(), args, func(string) string { return "" }, &stdout, &stderr); !handled || err == nil {
			t.Fatalf("%v: handled %v err %v", args, handled, err)
		}
	}
}

// A terminal failure is one plain line with the projected reason, redacted
// and bounded, for the installer to save; the error stays as it was.
func TestDefaultWaitPrintsATerminalFailureInPlainWords(t *testing.T) {
	failed := environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{State: "failed",
		Reason: "Codex 0.174.0 could not be installed: see https://user:secret@registry.example/codex"}}
	want := "Default preparation failed: Codex 0.174.0 could not be installed: see https://[redacted]@registry.example/codex\n"
	// main prints the returned error as JSON on stderr, so it is redacted too.
	wantErr := "default environment preparation failed: Codex 0.174.0 could not be installed: see https://[redacted]@registry.example/codex"
	strict := &defaultWaitStore{revision: 2, readsBeforeEnd: -1, profile: failed, worker: tools.WorkerState{RequestedRevision: 2}}
	if _, stderr, err := runDefaultWait(t, strict, "2500ms"); err == nil || err.Error() != wantErr || stderr != want || strings.Contains(err.Error()+stderr, "secret") {
		t.Fatalf("strict wait: err %v stderr %q", err, stderr)
	}
	fresh := &defaultWaitStore{readsBeforeEnd: -1, profile: failed}
	if _, stderr, err := runFreshDefaultWait(t, fresh, "2500ms"); err == nil || err.Error() != wantErr || stderr != want || strings.Contains(err.Error()+stderr, "secret") {
		t.Fatalf("fresh wait: err %v stderr %q", err, stderr)
	}
	unexplained := &defaultWaitStore{readsBeforeEnd: -1, profile: environment.Profile{ID: environment.DefaultProfileID, Preparation: &environment.Preparation{State: "failed"}}}
	if _, stderr, _ := runFreshDefaultWait(t, unexplained, "2500ms"); stderr != "Default preparation failed: no reason was recorded.\n" {
		t.Fatalf("no reason: %q", stderr)
	}
}

// Through the real projection, a broken bundle reaches that line with the
// loader's sentence, which names the file and says what to do.
func TestFreshDefaultWaitSaysWhichPinIsBroken(t *testing.T) {
	store := &brokenPinsStore{defaultWaitStore: &defaultWaitStore{readsBeforeEnd: -1}}
	previous := openToolStore
	t.Cleanup(func() { openToolStore = previous })
	openToolStore = func(context.Context, config.Getenv) (toolControlStore, error) { return store, nil }
	var stdout, stderr bytes.Buffer
	_, err := runToolsCommand(context.Background(), []string{"wait", "--require-admitted", "default", "--timeout", "30s"}, func(string) string { return "" }, &stdout, &stderr)
	want := "Default preparation failed: This Pandbox build cannot prepare Default: defaultpins/pins.json cannot be read: open pins.json: file does not exist. Install another Pandbox release.\n"
	if err == nil || stderr.String() != want || store.requests != 0 {
		t.Fatalf("err %v stderr %q requests %d", err, stderr.String(), store.requests)
	}
}
