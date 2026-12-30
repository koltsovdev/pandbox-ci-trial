//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

const rollbackCatalogEndpoint = "https://127.0.0.1:1/fixture"
const rollbackNodeVersion = "22.23.3"

// Keep the earlier workspace base, Engine and database across all three
// phases so this exercises preparation state compatibility. Installer and
// base-image replacement have their own physical fixtures.
func TestProfileRollbackWithPreviousExecutables(t *testing.T) {
	previousSHA := os.Getenv("PANDBOX_ROLLBACK_SHA")
	if previousSHA == "" {
		t.Skip("previous production images supplied by the Tools job")
	}
	const phaseBudget = 190 * time.Second
	ctx, stopSetup := context.WithTimeout(t.Context(), phaseBudget)
	defer stopSetup()
	job, network, candidateSHA := os.Getenv("CI_JOB_ID"), os.Getenv("OSS_NETWORK"), os.Getenv("CI_COMMIT_SHA")
	labels := ciToolImageLabels()
	if job == "" || network != "pandbox-ci-"+job || candidateSHA == "" || candidateSHA == previousSHA || labels["io.pandbox.resource.owner"] != job || labels["io.pandbox.resource.managed"] != "true" {
		t.Fatal("profile rollback requires distinct producer revisions and the exact Tools owner")
	}
	uri, db := isolatedIntegrationURI(t, os.Getenv("MONGO_TEST_URI"))
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, db) })
	fixture := profileRollbackFixture{t: t, ctx: ctx, uri: uri, network: network, labels: labels,
		name: "pandbox-profile-rollback-" + db[len(db)-12:],
		http: &http.Client{Timeout: 3 * time.Second}}
	fixture.labels["io.pandbox.test.profile-rollback"] = fixture.name
	fixture.parent = fixture.docker("container", "inspect", "--format", "{{.HostConfig.CgroupParent}}", os.Getenv("HOSTNAME"))
	fixture.engine = fixture.docker("info", "--format", "{{.ID}}")
	fixture.base = fixture.imageID(os.Getenv("PANDBOX_ROLLBACK_BASE"))
	fixture.unitBase = fixture.imageID("pandbox-sandbox-base-ci:" + job)
	previous := fixture.executables(previousSHA, os.Getenv("PANDBOX_ROLLBACK_MANAGER"), os.Getenv("PANDBOX_ROLLBACK_WORKER"))
	candidate := fixture.executables(candidateSHA, os.Getenv("PANDBOX_OSS_CI_IMAGE"), "pandbox-tool-worker-ci:"+job)
	fixture.ipc = fixture.volume("ipc")
	fixture.buildx = fixture.volume("buildx")

	// The earlier executable creates the actual initial schema before the
	// test client connects. Use a scoped fixture token for the ordinary API.
	fixture.run("", previous.manager, []string{"-e", "PANDBOX_MONGO_URI=" + uri}, "auth", "bootstrap", "--username", "rollback-owner", "--output", "json")
	store, err := Connect(ctx, uri)
	if err != nil {
		t.Fatalf("open rollback fixture store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, fixture.token, err = service.CreateServiceToken(ctx, "rollback proof", []string{"sessions:read", "sessions:write"}); err != nil {
		t.Fatal(err)
	}
	catalogs := seedOfflineRollbackCatalogs(t, ctx, store)
	catalogs = append(catalogs, fixture.seedNode(store), fixture.seedMongoService(store))

	manager, worker := fixture.start("previous", previous, nil)
	started := time.Now()
	phase := "previous"
	stage := func(label string) {
		t.Logf("rollback phase=%s checkpoint=%s elapsed=%s", phase, label, time.Since(started).Round(time.Millisecond))
	}
	await := func(id, prior string) string {
		return fixture.waitReleaseAfter(id, prior, func(status int, admission *environment.Admission) {
			stage("publication_not_observed")
			fixture.logCandidateFailure(store, worker, id, status, admission)
		})
	}
	oldWorker := fixture.waitWorker(store, "")
	unchanged, oldRelease, edited, oldEdited := fixture.previousSubjects(store, worker)
	stopped := fixture.createSandbox(store, unchanged, oldRelease, true)
	fixture.docker("exec", "--user", "1000:1000", stopped.ContainerID, "/bin/sh", "-ceu", "printf kept > /workspace/repo/rollback-proof")
	t.Logf("previous release published with executable revision %s", previousSHA)
	stage("cold_predecessor_setup_complete")
	// The tool-bearing predecessor performs a cold image build during setup.
	// Give the actual upgrade and rollback their own fixed proof window.
	stopSetup()
	rolloutCtx, stopRollout := context.WithTimeout(t.Context(), phaseBudget)
	defer stopRollout()
	fixture.ctx = rolloutCtx
	started = time.Now()
	fixture.stop(worker)
	fixture.stop(manager)
	fixture.expireStoppedHeartbeat(store, oldWorker)
	phase = "candidate"
	candidateWorker := fixture.name + "-candidate-worker"
	logCandidateStates := sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(fixture.ctx), 8*time.Second)
		defer cancel()
		fixture.logCandidateContainerStates(ctx, candidateWorker)
	})
	defer func() {
		if phase == "candidate" && t.Failed() {
			logCandidateStates()
		}
	}()
	fixture.run("", candidate.worker, []string{"--entrypoint", "/bin/sh", "-v", fixture.ipc + ":/var/lib/pandbox/ipc"}, "-ceu", "touch /var/lib/pandbox/ipc/deploy-hold")
	manager, worker = fixture.start("candidate", candidate, nil)
	candidateWorker = worker
	fixture.createSandbox(store, unchanged, oldRelease, false)
	t.Logf("PANDBOX_PROFILE_UPGRADE_LEGACY_READY predecessor=%s contract=%s revision_only=true", previousSHA, environment.LegacyWorkspaceBuildContract)
	stamp := fixture.docker("exec", worker, "node", "-e", `
const released = new Date();
require("node:fs").unlinkSync("/var/lib/pandbox/ipc/deploy-hold");
console.log(released.toISOString());`)
	holdReleased, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		t.Fatalf("read candidate hold release time: %v", err)
	}
	t.Logf("PANDBOX_PROFILE_CANDIDATE_HOLD_RELEASED at=%s", stamp)
	newWorker := fixture.waitWorker(store, oldWorker)
	// Default's sources remain parked in this fixture. Carry an interrupted
	// reconcile from the candidate into the restored Manager's own writer.
	interruptedReconcile, err := store.RequestToolsReconcile(fixture.ctx)
	if err != nil {
		t.Fatal(err)
	}
	unitRelease := await(unchanged, oldRelease)
	fixture.candidateTiming(store, worker, unchanged, holdReleased)
	beforeEdit := await(edited, oldEdited)
	fixture.createSandbox(store, unchanged, unitRelease, false)
	t.Log("real sandbox admission succeeded on legacy Ready during rollout and on the published composition afterwards")
	fixture.editForMongo(edited)
	editedUnit := await(edited, beforeEdit)
	fixture.createSandbox(store, edited, editedUnit, false)
	stage("edited_sandbox_admitted")
	newOnly := fixture.create("Created under named volume Worker")
	newRelease := await(newOnly, "")
	retained := fixture.createSandbox(store, newOnly, newRelease, true)
	if retained.Environment == nil || retained.Environment.Composition == nil || retained.Environment.LocalImage.ImageID != "" {
		t.Fatal("candidate session did not store a composition-only image binding")
	}
	fixture.stop(worker)
	fixture.stop(manager)
	if t.Failed() {
		logCandidateStates()
	}
	restored := fixture.restoreProfiles(store, edited, oldEdited, newOnly)
	fixture.expireStoppedHeartbeat(store, newWorker)
	fixture.docker("container", "stop", "--time", "0", stopped.ContainerID)
	if f := fixture.docker("container", "inspect", "--format", "{{.State.Running}}", stopped.ContainerID); f != "false" {
		t.Fatal("legacy sandbox was not stopped before restoring the Manager")
	}

	phase = "restored"
	var outcomes <-chan restoredProfileOutcome
	var restoreStarted time.Time
	manager, worker = fixture.start("restored", previous, func() {
		fixture.restoreCheck("edited_waiting", false, func(check profileRollbackFixture) { check.checkEditedWaiting(edited) })
		t.Run("predecessor_reconcile", func(t *testing.T) {
			check := fixture
			check.t = t
			state, err := store.WorkerState(check.ctx)
			if err != nil || state.RequestedRevision != interruptedReconcile || state.CompletedRevision >= interruptedReconcile || len(state.TargetBuildKeys) != 0 {
				t.Fatalf("candidate left requested=%d completed=%d legacy_keys=%d err=%v",
					state.RequestedRevision, state.CompletedRevision, len(state.TargetBuildKeys), err)
			}
			check.docker("exec", check.name+"-restored-manager", "/app/pandbox", "tools", "reconcile")
			state, err = store.WorkerState(check.ctx)
			if err != nil || state.RequestedRevision != interruptedReconcile+1 || len(state.TargetBuildKeys) != 0 {
				t.Fatalf("predecessor left requested=%d completed=%d legacy_keys=%d err=%v",
					state.RequestedRevision, state.CompletedRevision, len(state.TargetBuildKeys), err)
			}
			t.Logf("PANDBOX_PROFILE_ROLLBACK_RECONCILE interrupted=%d predecessor_requested=%d legacy_keys=%d", interruptedReconcile, state.RequestedRevision, len(state.TargetBuildKeys))
		})
		restoreStarted = time.Now()
		outcomes = fixture.observeRestoredProfiles(store, restored)
	})
	fixture.checkRestoredSandboxes(store, outcomes, restoreStarted, stopped, retained, unchanged, oldRelease, newWorker)
	fixture.restoreCheck("worker_stop", false, func(check profileRollbackFixture) { check.stop(worker) })
	fixture.restoreCheck("manager_stop", false, func(check profileRollbackFixture) { check.stop(manager) })
	fixture.restoreCheck("catalogs", false, func(check profileRollbackFixture) { check.verifyCatalogs(store, catalogs) })
	if t.Failed() {
		return
	}
	t.Log("PANDBOX_PROFILE_ROLLBACK_LEGACY preserved=unchanged_ready restarted=same_container_saved_file")
	stage("restored_sandboxes_admitted")
	t.Log("PANDBOX_PROFILE_ROLLBACK unchanged=legacy_ready edited=reprepared new_only=reprepared retained_composition=running stopped_legacy=restarted")
}

func (f profileRollbackFixture) restoreCheck(name string, parallel bool, check func(profileRollbackFixture)) {
	f.t.Helper()
	f.t.Run(name, func(t *testing.T) {
		if parallel {
			t.Parallel()
		}
		defer func() {
			outcome := "pass"
			if t.Failed() {
				outcome = "fail"
			}
			t.Logf("PANDBOX_PROFILE_RESTORE_CHECK item=%s outcome=%s", name, outcome)
		}()
		f.t = t
		check(f)
	})
}

func (f profileRollbackFixture) checkRestoredSandboxes(store *Store, outcomes <-chan restoredProfileOutcome, started time.Time,
	stopped, retained session.Record, unchanged, oldRelease, previousWorker string) {
	f.t.Helper()
	roles := map[string]chan restoredProfileOutcome{"edited": make(chan restoredProfileOutcome, 1), "new_only": make(chan restoredProfileOutcome, 1)}
	go func() {
		for outcome := range outcomes {
			roles[outcome.subject.role] <- outcome
		}
		for _, role := range roles {
			close(role)
		}
	}()
	f.t.Run("restored", func(t *testing.T) {
		f.t = t
		f.restoreCheck("worker_ready", true, func(check profileRollbackFixture) { check.waitWorker(store, previousWorker) })
		f.restoreCheck("legacy_restart", true, func(check profileRollbackFixture) { check.verifyLegacyRestart(store, stopped) })
		f.restoreCheck("unchanged", true, func(check profileRollbackFixture) { check.createSandbox(store, unchanged, oldRelease, false) })
		f.restoreCheck("retained_composition", true, func(check profileRollbackFixture) { check.verifyRetainedComposition(store, retained) })
		for _, role := range []string{"edited", "new_only"} {
			f.restoreCheck(role, true, func(check profileRollbackFixture) {
				outcome, ok := <-roles[role]
				if !ok {
					check.t.Fatalf("missing observation for restored %s profile", role)
				}
				check.verifyRestoredProfile(store, outcome, started)
			})
		}
	})
}

func (f profileRollbackFixture) verifyCatalogs(store *Store, catalogs []tools.ComponentCatalog) {
	f.t.Helper()
	for _, seed := range catalogs {
		if current := readCatalog(f.t, store, f.ctx, seed.Key); !reflect.DeepEqual(current, seed) {
			f.t.Fatalf("rollback attempted a live lookup for %s", seed.Key.ID)
		}
	}
	f.t.Log("PANDBOX_PROFILE_ROLLBACK_CATALOGS pinned=true")
}

// The candidate refreshes published catalogs on Worker startup. Park all
// fixture sources, including exact Node and Mongo versions, so rollback must
// use persisted releases. verifyCatalogs still compares the entire record.
func offlineRollbackRefresh(key tools.ComponentCatalogKey, now time.Time) tools.CatalogRefresh {
	due := now.Add(time.Hour)
	return tools.CatalogRefresh{Phase: tools.CatalogRetryWait, Generation: 1, Fence: 1, Attempts: 1, Failures: 1,
		StartedAt: now, ServedAt: now, Deadline: due.Add(tools.CatalogRequestBudget),
		NextAttemptAt: &due, RetryAvailableAt: &due,
		Failure: &tools.CatalogFailure{Provider: key.Source, Code: "source_unavailable", Stage: "discovery",
			Retryable: true, RetryAfter: time.Hour, Message: "Fixture catalog offline.", OccurredAt: now},
		Continuation: tools.CatalogContinuation{Visited: []string{}, Releases: []tools.ComponentRelease{}}}
}

func seedOfflineRollbackCatalogs(t *testing.T, ctx context.Context, store *Store) []tools.ComponentCatalog {
	t.Helper()
	// Park Default's unrelated inputs. The callers separately seed the exact
	// selected releases needed by the fixture.
	config := tools.ServiceConfig{Platform: "linux/amd64",
		CatalogSources: tools.CatalogSourcesForEndpoints(rollbackCatalogEndpoint, rollbackCatalogEndpoint)}
	now := time.Now().UTC().Truncate(time.Millisecond)
	var catalogs []tools.ComponentCatalog
	for _, choice := range environment.DefaultDefinition().Tools {
		key := config.ComponentKey("tools", choice.ID)
		pending := tools.ComponentCatalog{ID: key.StorageID(), Key: key, Releases: []tools.ComponentRelease{},
			Refresh: offlineRollbackRefresh(key, now)}
		catalogs = append(catalogs, pending)
	}
	if _, err := store.database.Collection(ToolCatalogsCollection).InsertMany(ctx, catalogs); err != nil {
		t.Fatalf("seed offline rollback catalogs: %v", err)
	}
	return catalogs
}

type profileRollbackExecutables struct{ manager, worker string }

type profileRollbackFixture struct {
	t                                                 *testing.T
	ctx                                               context.Context
	name, uri, network, parent, engine                string
	base, unitBase, ipc, buildx, token, managerOrigin string
	labels                                            map[string]string
	http                                              *http.Client
}

func (f profileRollbackFixture) docker(args ...string) string {
	f.t.Helper()
	output, err := exec.CommandContext(f.ctx, "docker", args...).Output()
	if err != nil {
		// Docker arguments and child output may contain bootstrap credentials.
		f.t.Fatalf("rollback fixture Docker %s failed: %v", args[0], err)
	}
	return strings.TrimSpace(string(output))
}

func (f profileRollbackFixture) imageID(ref string) string {
	f.t.Helper()
	if ref == "" {
		f.t.Fatal("missing rollback image input")
	}
	return f.docker("image", "inspect", "--format", "{{.Id}}", ref)
}

func (f profileRollbackFixture) executables(revision, managerRef, workerRef string) profileRollbackExecutables {
	f.t.Helper()
	images := profileRollbackExecutables{f.imageID(managerRef), f.imageID(workerRef)}
	for _, image := range []string{images.manager, images.worker} {
		var info struct{ Revision string }
		if err := json.Unmarshal([]byte(f.run("", image, nil, "version", "--output=json")), &info); err != nil || info.Revision != revision {
			f.t.Fatalf("unexpected executable revision %q, want %q", info.Revision, revision)
		}
	}
	return images
}

func (f profileRollbackFixture) volume(role string) string {
	name := f.name + "-" + role
	args := append([]string{"volume", "create"}, dockerRetentionLabels("--label", f.labels)...)
	f.docker(append(args, name)...)
	f.t.Cleanup(func() { f.remove("volume", name) })
	return name
}

func (f profileRollbackFixture) run(name, image string, options []string, command ...string) string {
	f.t.Helper()
	args := []string{"run", "--pull=never", "--init", "--network", f.network, "--cpus=1", "--memory=512m", "--pids-limit=128"}
	if f.parent != "" {
		args = append(args, "--cgroup-parent", f.parent)
	}
	args = append(args, dockerRetentionLabels("--label", f.labels)...)
	if name == "" {
		args = append(args, "--rm")
	} else {
		args = append(args, "-d", "--name", name)
	}
	args = append(append(args, options...), image)
	return f.docker(append(args, command...)...)
}

func (f *profileRollbackFixture) start(phase string, images profileRollbackExecutables, beforeWorker func()) (string, string) {
	f.t.Helper()
	const socket = "/var/lib/pandbox/ipc/probe/confirmation.sock"
	labels, err := json.Marshal(f.labels)
	if err != nil {
		f.t.Fatal(err)
	}
	dockerSocket, err := os.Stat("/var/run/docker.sock")
	if err != nil {
		f.t.Fatal(err)
	}
	dockerGroup := strconv.FormatUint(uint64(dockerSocket.Sys().(*syscall.Stat_t).Gid), 10)
	base := f.base
	if phase == "candidate" {
		base = f.unitBase
	}
	common := []string{"-e", "PANDBOX_MONGO_URI=" + f.uri,
		"-e", "PANDBOX_ENGINE_ID=" + f.engine, "-e", "PANDBOX_TOOL_PLATFORM=linux/amd64",
		"-e", "PANDBOX_SANDBOX_BASE_IMAGE=" + base, "-e", "PANDBOX_DEPLOYMENT_OWNER=" + f.name,
		"-e", "PANDBOX_CODEX_CATALOG_URL=" + rollbackCatalogEndpoint, "-e", "PANDBOX_GITLAB_CLI_CATALOG_URL=" + rollbackCatalogEndpoint,
		"-e", "PANDBOX_ENVIRONMENT_PROBE_SOCKET=" + socket,
		"-e", "PANDBOX_RESOURCE_LABELS=" + string(labels), "-v", f.ipc + ":/var/lib/pandbox/ipc",
		"-v", "/var/run/docker.sock:/var/run/docker.sock"}
	managerName := f.name + "-" + phase + "-manager"
	manager := f.run(managerName, images.manager, append(common, "--group-add", dockerGroup,
		"-e", "PANDBOX_ENCRYPTION_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="))
	f.watchContainer(manager, images.manager)
	f.managerOrigin = "http://" + managerName + ":8080"
	f.wait(phase+" Manager HTTP", func() bool {
		return f.request(http.MethodGet, "/v1/environment-profiles", "", nil) == http.StatusOK
	})
	if beforeWorker != nil {
		beforeWorker()
	}
	workerOptions := append(common, "-e", "BUILDX_CONFIG=/var/lib/pandbox/buildx", "-v", f.buildx+":/var/lib/pandbox/buildx")
	if phase == "candidate" {
		workerOptions = append(workerOptions, "-e", "PANDBOX_TOOL_WORKER_HEARTBEAT_FILE=/var/lib/pandbox/ipc/worker-heartbeat")
	}
	worker := f.run(f.name+"-"+phase+"-worker", images.worker, workerOptions)
	f.watchContainer(worker, images.worker)
	return manager, worker
}

func (f profileRollbackFixture) watchContainer(id, image string) {
	f.t.Helper()
	f.t.Cleanup(func() { f.remove("container", id) })
	if actual := f.docker("container", "inspect", "--format", "{{.Image}} {{.State.Running}}", id); actual != image+" true" {
		f.t.Fatal("the started process does not use the pinned image")
	}
}

func (f profileRollbackFixture) stop(id string) {
	f.t.Helper()
	f.docker("container", "stop", "--time", "10", id)
	if f.docker("container", "inspect", "--format", "{{.State.Running}} {{.State.ExitCode}}", id) != "false 0" {
		f.t.Fatal("rollback requires the exact process to stop cleanly")
	}
}

func (f profileRollbackFixture) remove(kind, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := []string{kind, "rm"}
	if kind == "container" {
		args = append(args, "-f")
	}
	if err := exec.CommandContext(ctx, "docker", append(args, id)...).Run(); err != nil {
		f.t.Errorf("rollback fixture %s cleanup failed: %v", kind, err)
	}
}

func (f profileRollbackFixture) wait(what string, ready func() bool) {
	f.t.Helper()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-f.ctx.Done():
			f.t.Fatalf("rollback timeout waiting for %s", what)
		case <-ticker.C:
		}
	}
}

func (f profileRollbackFixture) waitWorker(store *Store, previous string) string {
	f.t.Helper()
	var owner string
	f.wait("new Worker heartbeat", func() bool {
		state, err := store.WorkerState(f.ctx)
		owner = state.InstanceID
		return err == nil && owner != previous && owner != "" && owner != "pending" && state.Status != "unavailable"
	})
	return owner
}

func (f profileRollbackFixture) expireStoppedHeartbeat(store *Store, previous string) {
	f.t.Helper()
	// Both processes have exited cleanly. Advance only this stopped Worker's
	// heartbeat expiry so the fixture need not spend the real lease on each cut.
	// Keep preparation slots, generations and all profile state untouched.
	result, err := store.database.Collection(ToolWorkerStateCollection).UpdateOne(f.ctx,
		bson.M{"_id": tools.WorkerStateID, "instance_id": previous},
		bson.M{"$set": bson.M{"heartbeat_at": time.Unix(0, 0)}})
	if err != nil || result.MatchedCount != 1 {
		f.t.Fatalf("expire the stopped Worker heartbeat: %v", err)
	}
}

func (f profileRollbackFixture) request(method, path, body string, profile *environment.Profile) int {
	if profile == nil {
		return f.requestJSON(method, path, body, "", nil)
	}
	var result struct{ Profile environment.Profile }
	status := f.requestJSON(method, path, body, "", &result)
	if status >= 200 && status < 300 {
		*profile = result.Profile
	}
	return status
}

func (f profileRollbackFixture) requestJSON(method, path, body, key string, result any) int {
	f.t.Helper()
	response, err := f.requestResponse(method, path, body, key)
	if err != nil {
		return 0
	}
	defer response.Body.Close()
	sandboxCreate := method == http.MethodPost && path == "/v1/sessions"
	if result != nil && (response.StatusCode >= 200 && response.StatusCode < 300 || sandboxCreate && response.StatusCode == http.StatusConflict) {
		if err := json.NewDecoder(response.Body).Decode(result); err != nil {
			f.t.Fatalf("decode rollback response for %s: %v", method, err)
		}
	}
	return response.StatusCode
}

func (f profileRollbackFixture) requestResponse(method, path, body, key string) (*http.Response, error) {
	f.t.Helper()
	request, err := http.NewRequestWithContext(f.ctx, method, f.managerOrigin+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+f.token)
	request.Header.Set("Content-Type", "application/json")
	if key != "" {
		request.Header.Set("Idempotency-Key", key)
	}
	client := *f.http
	sandboxCreate := method == http.MethodPost && path == "/v1/sessions"
	if sandboxCreate || method == http.MethodDelete {
		// Sandbox Create and Delete can wait five seconds before returning 202.
		// Each request also respects the current phase deadline.
		client.Timeout = 8 * time.Second
	}
	started := time.Now()
	response, err := client.Do(request)
	if err != nil && sandboxCreate {
		f.t.Logf("sandbox create transport failed: elapsed=%s deadline=%t fixture_context_done=%t error_type=%T",
			time.Since(started).Round(time.Millisecond), errors.Is(err, context.DeadlineExceeded), f.ctx.Err() != nil, err)
	}
	return response, err
}

type rollbackAPIError struct {
	Code string `json:"code"`
}

type rollbackDeleteReply struct {
	Error      rollbackAPIError    `json:"error"`
	CloseCheck session.CloseReport `json:"close_check"`
}

func (f profileRollbackFixture) deleteSandbox(id string, force bool) (int, rollbackDeleteReply, error) {
	f.t.Helper()
	var reply rollbackDeleteReply
	path := "/v1/sessions/" + id
	if force {
		path += "?force=true"
	}
	response, err := f.requestResponse(http.MethodDelete, path, "", "")
	if err != nil {
		f.t.Logf("PANDBOX_PROFILE_ROLLBACK_DELETE id=%s force=%t http=0 error_type=%T", id, force, err)
		return 0, reply, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		err = json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&reply)
	}
	f.t.Logf("PANDBOX_PROFILE_ROLLBACK_DELETE id=%s force=%t http=%d code=%q", id, force, response.StatusCode, reply.Error.Code)
	return response.StatusCode, reply, err
}

func (f profileRollbackFixture) cleanupSandbox(store *Store, id string) {
	f.t.Helper()
	status, reply, err := f.deleteSandbox(id, true)
	if err != nil || (status != http.StatusAccepted && status != http.StatusNoContent) {
		f.t.Errorf("clean up fixture sandbox %s: HTTP %d code=%q error_type=%T", id, status, reply.Error.Code, err)
		return
	}
	if status == http.StatusNoContent {
		return
	}
	// HTTP 202 acknowledges the delete intent. Prove completion before the
	// fixture stops the Manager, still within the shared rollout deadline.
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		r, err := store.SessionByID(f.ctx, id)
		if err == nil && r.Status == session.StateDeleted {
			f.t.Logf("PANDBOX_PROFILE_ROLLBACK_DELETE_CONFIRMED id=%s", id)
			return
		}
		select {
		case <-f.ctx.Done():
			f.t.Errorf("accepted cleanup of fixture sandbox %s did not finish: state=%s error_type=%T", id, r.Status, err)
			return
		case <-ticker.C:
		}
	}
}

func (f profileRollbackFixture) createSandbox(store *Store, id, release string, retain bool) session.Record {
	f.t.Helper()
	profile, err := store.EnvironmentProfile(f.ctx, auth.OwnerID, id)
	ready := profile.Ready
	if composition := profile.PublishedComposition(); composition != nil && composition.ReleaseID() == release {
		ready = composition
	}
	if err != nil || ready == nil || ready.ReleaseID() != release {
		f.t.Fatalf("read the expected Ready before sandbox creation: %v", err)
	}
	for _, service := range ready.Services {
		if platform := f.docker("image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", service.Image); platform != ready.Platform {
			f.t.Fatalf("Ready exposed %s without its frozen platform image", service.ID)
		}
		f.t.Logf("PANDBOX_PROFILE_SERVICE_READY service=%s local_before_create=true platform=%s", service.ID, ready.Platform)
	}
	body := fmt.Sprintf(`{"profile_id":%q,"profile_revision":%d,"capabilities":[]}`, id, profile.Revision)
	key := id + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	var response struct {
		Session session.Record
		Error   rollbackAPIError `json:"error"`
	}
	status := f.requestJSON(http.MethodPost, "/v1/sessions", body, key, &response)
	f.t.Logf("PANDBOX_PROFILE_ROLLBACK_CREATE profile=%s http=%d code=%q", id, status, response.Error.Code)
	if (status != http.StatusCreated && status != http.StatusAccepted) || response.Session.ID == "" {
		f.t.Fatalf("sandbox create for Ready %q failed: HTTP %d code=%q", release, status, response.Error.Code)
	}
	if !retain {
		defer f.cleanupSandbox(store, response.Session.ID)
	}
	var running session.Record
	f.wait("sandbox provisioned with the serving image", func() bool {
		r, err := store.SessionByID(f.ctx, response.Session.ID)
		if err == nil && (r.Status == session.StateFailed || r.Status == session.StateIncompatible) {
			f.t.Fatalf("sandbox failed while using the Ready release: %s", r.Status)
		}
		if err != nil || !r.IsReadyForWork() || r.ContainerID == "" {
			return false
		}
		if r.Environment == nil || r.Environment.ReleaseID() != release ||
			f.docker("container", "inspect", "--format", "{{.Image}}", r.ContainerID) != ready.LocalImage.ImageID {
			f.t.Fatal("sandbox runtime did not use the admitted Ready image")
		}
		var units []artifact.ToolUnit
		if ready.Composition != nil {
			units = ready.Composition.Units
			if len(units) != 1 {
				f.t.Fatal("the selected Node did not publish exactly one mounted unit")
			}
		}
		f.verifyNode(r.ContainerID, units)
		running = r
		return true
	})
	return running
}

func (f profileRollbackFixture) create(name string) string {
	f.t.Helper()
	var profile environment.Profile
	body := fmt.Sprintf(`{"name":%q,"definition":{"tools":[{"id":"node","selector":{"kind":"exact","version":%q}}],"services":[]}}`, name, rollbackNodeVersion)
	status := f.request(http.MethodPost, "/v1/environment-profiles", body, &profile)
	if status != http.StatusCreated || profile.ID == "" || profile.Admission == nil || profile.Admission.State != environment.AdmissionWaiting {
		f.t.Fatalf("create an unprepared profile through the live Manager: HTTP %d", status)
	}
	return profile.ID
}

func (f profileRollbackFixture) previousSubjects(store *Store, worker string) (unchanged, oldRelease, edited, oldEdited string) {
	f.t.Helper()
	defer func() {
		if f.t.Failed() {
			f.logCandidateFailure(store, worker, "", 0, nil)
		}
	}()
	var ids [3]string
	for i := range ids {
		ids[i] = f.create(fmt.Sprintf("Rollback Node profile %d", i+1))
	}
	var ready []environment.Profile
	var profiles [3]environment.Profile
	f.wait("two predecessor Ready profiles", func() bool {
		ready = ready[:0]
		for i, id := range ids {
			var view environment.Profile
			if status := f.request(http.MethodGet, "/v1/environment-profiles/"+id, "", &view); status != http.StatusOK || view.Admission == nil {
				return false
			}
			profiles[i] = view
			if view.Admission.State == environment.AdmissionRejected {
				f.t.Fatalf("predecessor rejected profile %s: %s", id, view.Admission.ReasonCode)
			}
			if view.Admission.State == environment.AdmissionAdmitted && view.Admission.ReleaseID != "" {
				ready = append(ready, view)
			}
		}
		return len(ready) >= 2
	})
	for _, used := range ready[:2] {
		p, err := store.EnvironmentProfile(f.ctx, auth.OwnerID, used.ID)
		if err != nil || p.Ready == nil || p.UnitReady != nil || p.Ready.ReleaseID() != used.Admission.ReleaseID ||
			p.PublishedDefinition != p.Definition.PublicationDefinition() || p.Ready.BuildContract != environment.LegacyWorkspaceBuildContract {
			f.t.Fatalf("profile %s has no exact predecessor publication: %v", used.ID, err)
		}
	}
	unchanged, edited = ready[0].ID, ready[1].ID
	for _, p := range profiles {
		if p.ID == unchanged || p.ID == edited {
			continue
		}
		body := fmt.Sprintf(`{"expected_revision":%d}`, p.Revision)
		if status := f.request(http.MethodDelete, "/v1/environment-profiles/"+p.ID, body, nil); status != http.StatusNoContent {
			f.t.Fatalf("archive unused predecessor profile: HTTP %d", status)
		}
		f.t.Logf("PANDBOX_PROFILE_PREDECESSOR_SUBJECTS unchanged=%s edited=%s archived=%s", unchanged, edited, p.ID)
	}
	return unchanged, ready[0].Admission.ReleaseID, edited, ready[1].Admission.ReleaseID
}

func (f profileRollbackFixture) candidateTiming(store *Store, worker, id string, released time.Time) {
	f.t.Helper()
	p, err := store.EnvironmentProfile(f.ctx, auth.OwnerID, id)
	if err != nil || p.UnitReady == nil || p.UnitReady.Composition == nil || len(p.UnitReady.Composition.Keys) != 1 {
		f.t.Fatalf("read published candidate timing: %v", err)
	}
	logs, err := exec.CommandContext(f.ctx, "docker", "logs", "--since", released.Format(time.RFC3339Nano), worker).CombinedOutput()
	if err != nil {
		f.t.Fatalf("read candidate claim timing: %v", err)
	}
	key := p.UnitReady.Composition.Keys[0]
	for _, line := range strings.Split(string(logs), "\n") {
		var event struct {
			Time time.Time `json:"time"`
			Name string    `json:"event"`
			Key  string    `json:"artifact_key"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Name != "preparation_claim" || event.Key != key {
			continue
		}
		if event.Time.Before(released) || p.UpdatedAt.Before(event.Time) {
			f.t.Fatalf("candidate claim and publication timestamps are out of order: %v, %v, %v", released, event.Time, p.UpdatedAt)
		}
		f.t.Logf("PANDBOX_PROFILE_CANDIDATE_TIMING id=%s install_claim=%s publication=%s", id,
			event.Time.Sub(released).Round(time.Millisecond), p.UpdatedAt.Sub(released).Round(time.Millisecond))
		return
	}
	f.t.Fatal("missing the candidate Node install claim after releasing the hold")
}

type restoredProfile struct {
	role   string
	before environment.Profile
}

func (f profileRollbackFixture) restoreProfiles(store *Store, edited, oldEdited, newOnly string) []restoredProfile {
	f.t.Helper()
	// Read before either restored process starts, in the pinned Worker's order.
	filter := bson.M{"_id": bson.M{"$in": []string{edited, newOnly}}, "active": true}
	order := bson.D{{Key: "work.updated_at", Value: 1}, {Key: "_id", Value: 1}}
	cursor, err := store.profileCollection().Find(f.ctx, filter, options.Find().SetSort(order))
	if err != nil {
		f.t.Fatalf("read pre-restore profile order: %v", err)
	}
	var profiles []environment.Profile
	if err := cursor.All(f.ctx, &profiles); err != nil || len(profiles) != 2 {
		f.t.Fatalf("read both pre-restore rows: count=%d err=%v", len(profiles), err)
	}
	subjects := make([]restoredProfile, 0, len(profiles))
	for _, p := range profiles {
		role := "new_only"
		if p.ID == edited {
			role = "edited"
			if p.Ready == nil || p.Ready.ReleaseID() != oldEdited || p.PublishedDefinition == p.Definition.PublicationDefinition() {
				f.t.Fatal("edited profile must retain the old Ready with a different definition stamp")
			}
		} else if p.Ready != nil {
			f.t.Fatal("new-only profile already has a legacy Ready")
		}
		subjects = append(subjects, restoredProfile{role: role, before: p})
	}
	f.t.Logf("PANDBOX_PROFILE_ROLLBACK_SORT_ORDER first=%s:%s second=%s:%s",
		subjects[0].role, subjects[0].before.ID, subjects[1].role, subjects[1].before.ID)
	return subjects
}

func (f profileRollbackFixture) checkEditedWaiting(id string) {
	f.t.Helper()
	var profile environment.Profile
	status := f.request(http.MethodGet, "/v1/environment-profiles/"+id, "", &profile)
	if status != http.StatusOK || profile.Admission == nil || profile.Admission.State != environment.AdmissionWaiting || profile.Admission.ReleaseID != "" {
		f.t.Fatalf("restored Manager did not wait for the edited profile: HTTP %d admission=%+v", status, profile.Admission)
	}
	body := fmt.Sprintf(`{"profile_id":%q,"profile_revision":%d,"capabilities":[]}`, id, profile.Revision)
	var refusal struct {
		Error rollbackAPIError `json:"error"`
	}
	status = f.requestJSON(http.MethodPost, "/v1/sessions", body, "edited-before-legacy-publication", &refusal)
	if status != http.StatusConflict || refusal.Error.Code != "environment_preparing" {
		f.t.Fatalf("restored Create did not wait for legacy publication: HTTP %d code=%q", status, refusal.Error.Code)
	}
	f.t.Logf("PANDBOX_PROFILE_ROLLBACK_EDIT_WAIT id=%s admission=waiting create=409 code=%s", id, refusal.Error.Code)
}

type restoredProfileOutcome struct {
	subject restoredProfile
	after   environment.Profile
	readErr error
	claimed bool
	pool    preparationPool
	poolErr error
	at      time.Time
}

func (o restoredProfileOutcome) newRelease() bool {
	return o.after.Ready != nil && (o.subject.before.Ready == nil || o.after.Ready.ReleaseID() != o.subject.before.Ready.ReleaseID())
}

func (f profileRollbackFixture) observeRestoredProfiles(store *Store, subjects []restoredProfile) <-chan restoredProfileOutcome {
	results := make(chan restoredProfileOutcome, len(subjects))
	go func() {
		defer close(results)
		deadline, _ := f.ctx.Deadline()
		// Leave time within the phase for the final readout and clean stops.
		finalRead := deadline.Add(-10 * time.Second)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		pending := make([]restoredProfileOutcome, len(subjects))
		for i, subject := range subjects {
			pending[i].subject = subject
		}
		for len(pending) != 0 {
			final := !time.Now().Before(finalRead)
			var finished []restoredProfileOutcome
			waiting := pending[:0]
			for _, outcome := range pending {
				before := outcome.subject.before
				after, err := store.EnvironmentProfile(f.ctx, auth.OwnerID, before.ID)
				outcome.after, outcome.readErr, outcome.at = after, err, time.Now()
				if work := after.Work; work != nil && (before.Work == nil || work.Fence != before.Work.Fence || work.Claimant != before.Work.Claimant && work.Claimant != "") {
					outcome.claimed = true
				}
				if !final && err == nil && !outcome.newRelease() {
					waiting = append(waiting, outcome)
					continue
				}
				if final && err == nil && !outcome.newRelease() {
					outcome.pool, outcome.poolErr = store.readPreparationPool(f.ctx)
				}
				finished = append(finished, outcome)
			}
			// Two releases can become Ready between polls. Exercise the one whose
			// publication was persisted first before the other.
			if len(finished) == 2 && finished[0].newRelease() && finished[1].newRelease() && finished[1].after.UpdatedAt.Before(finished[0].after.UpdatedAt) {
				finished[0], finished[1] = finished[1], finished[0]
			}
			for _, outcome := range finished {
				results <- outcome
			}
			pending = waiting
			if len(pending) > 0 {
				<-ticker.C
			}
		}
	}()
	return results
}

func (f profileRollbackFixture) verifyRestoredProfile(store *Store, outcome restoredProfileOutcome, started time.Time) {
	f.t.Helper()
	before, after, role := outcome.subject.before, outcome.after, outcome.subject.role
	if outcome.readErr != nil {
		f.t.Fatalf("read restored %s profile: %v", role, outcome.readErr)
	}
	var view environment.Profile
	status := f.request(http.MethodGet, "/v1/environment-profiles/"+before.ID, "", &view)
	if status != http.StatusOK || view.Admission == nil || view.Admission.State == environment.AdmissionRejected {
		f.t.Fatalf("restored %s profile admission failed: HTTP %d admission=%+v", role, status, view.Admission)
	}
	if !outcome.newRelease() {
		if !outcome.claimed && reflect.DeepEqual(before, after) && view.Admission.State == environment.AdmissionWaiting && view.Admission.ReleaseID == "" {
			if outcome.poolErr != nil {
				f.t.Fatalf("read preparation pool for unchanged restored %s profile: %v", role, outcome.poolErr)
			}
			pool, err := json.Marshal(outcome.pool.Slots)
			if err != nil {
				f.t.Fatal(err)
			}
			f.t.Logf("PANDBOX_PROFILE_ROLLBACK_LEGACY_UNCLAIMED role=%s id=%s elapsed=%s pool_revision=%d effective=%d slots=%s",
				role, before.ID, outcome.at.Sub(started).Round(time.Millisecond), outcome.pool.Revision, outcome.pool.Effective, pool)
			f.t.Fatal("untouched legacy profile did not complete the rollback proof")
		}
		f.t.Fatalf("restored %s profile did not publish: claimed=%t revision=%d state_revision=%d work=%+v admission=%+v", role,
			outcome.claimed, after.Revision, after.StateRevision, after.Work, view.Admission)
	}
	ready := after.Ready
	if view.Admission.State != environment.AdmissionAdmitted || view.Admission.ReleaseID != ready.ReleaseID() ||
		ready.BuildContract != environment.LegacyWorkspaceBuildContract || ready.Composition != nil ||
		after.PublishedDefinition != before.Definition.PublicationDefinition() || after.PublishedDefinition != after.Definition.PublicationDefinition() {
		f.t.Fatalf("restored %s profile returned the wrong publication: admission=%+v", role, view.Admission)
	}
	requireMongo := role == "edited"
	running := f.createSandbox(store, before.ID, ready.ReleaseID(), requireMongo)
	if requireMongo {
		defer f.cleanupSandbox(store, running.ID)
		services, steps := running.Environment.Services, running.Lifecycle.Provision.Spec.ServiceSteps
		if len(services) != 1 || services[0].ID != "mongo" || services[0].Version != "7.0" || services[0].MongoMode != "standalone" ||
			len(steps) != 1 || steps[0].ID != "mongo" || !steps[0].Ready || steps[0].ContainerID == "" {
			f.t.Fatal("restored edited sandbox lacks the expected ready Mongo sidecar")
		}
		want := f.imageID(services[0].Image) + " true"
		if got := f.docker("container", "inspect", "--format", "{{.Image}} {{.State.Running}}", steps[0].ContainerID); got != want {
			f.t.Fatal("restored Mongo sidecar does not run its frozen image")
		}
		f.docker("exec", steps[0].ContainerID, "mongosh", "--quiet", "--eval", "quit(db.adminCommand({ping:1}).ok === 1 ? 0 : 1)")
	} else if len(running.Environment.Services) != 0 {
		f.t.Fatal("restored new-only sandbox started an unexpected service")
	}
	f.t.Logf("PANDBOX_PROFILE_ROLLBACK_ROLE role=%s id=%s claim_observed=%t published=true sandbox=ready mongo_verified=%t", role, before.ID, outcome.claimed, requireMongo)
}

func (f profileRollbackFixture) seedNode(store *Store) tools.ComponentCatalog {
	f.t.Helper()
	config := tools.ServiceConfig{Platform: "linux/amd64", CatalogSources: tools.CatalogSourcesForEndpoints(rollbackCatalogEndpoint, rollbackCatalogEndpoint)}
	key := config.ComponentKey("tools", "node")
	now := time.Now().UTC().Truncate(time.Millisecond)
	release := tools.ComponentRelease{Backend: "core:node", Version: rollbackNodeVersion, SourceIdentity: "core:node@" + rollbackNodeVersion}
	catalog := tools.ComponentCatalog{ID: key.StorageID(), Key: key, Releases: []tools.ComponentRelease{release}, Complete: true, PublishedAt: &now,
		Latest:  &tools.ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)},
		Refresh: offlineRollbackRefresh(key, now)}
	if _, err := store.database.Collection(ToolCatalogsCollection).InsertOne(f.ctx, catalog); err != nil {
		f.t.Fatalf("seed pinned Node catalog: %v", err)
	}
	return readCatalog(f.t, store, f.ctx, key)
}

func (f profileRollbackFixture) verifyNode(container string, units []artifact.ToolUnit) {
	f.t.Helper()
	output := f.docker("exec", "--user", "1000:1000", container, "/bin/bash", "-lc", "node --version && command -v node")
	version, executable, found := strings.Cut(output, "\n")
	if !found || version != "v"+rollbackNodeVersion || executable == "/usr/local/bin/node" {
		f.t.Fatalf("sandbox did not start the selected Node: %q", output)
	}
	if len(units) == 1 {
		mounts := f.docker("container", "inspect", "--format", `{{range .Mounts}}{{println .Name .Destination .RW}}{{end}}`, container)
		unit := units[0]
		if !strings.HasPrefix(executable, unit.Root()+"/") || !strings.Contains("\n"+mounts+"\n", "\n"+unit.Volume+" "+unit.Root()+" false\n") {
			f.t.Fatal("the selected Node did not run from its exact read-only volume")
		}
	}
}

func (f profileRollbackFixture) verifyLegacyRestart(store *Store, stopped session.Record) {
	f.t.Helper()
	defer f.cleanupSandbox(store, stopped.ID)
	f.wait("the restored Manager restarts the same legacy sandbox", func() bool {
		r, err := store.SessionByID(f.ctx, stopped.ID)
		if err != nil || !r.IsReadyForWork() || !r.RuntimeReachable || r.RuntimeIncarnation == stopped.RuntimeIncarnation {
			return false
		}
		if r.Environment == nil || r.ContainerID != stopped.ContainerID || r.ReleaseID != stopped.ReleaseID || r.Environment.FrozenSandboxImage() != stopped.Environment.FrozenSandboxImage() {
			f.t.Fatal("legacy restart rebound the container, release or local image")
		}
		if got := f.docker("exec", "--user", "1000:1000", r.ContainerID, "/bin/cat", "/workspace/repo/rollback-proof"); got != "kept" {
			f.t.Fatal("legacy restart did not keep the workspace file")
		}
		f.verifyNode(r.ContainerID, nil)
		return true
	})
	status, reply, err := f.deleteSandbox(stopped.ID, false)
	if err != nil || status != http.StatusConflict || reply.Error.Code != "unsaved_work" ||
		!slices.Contains(reply.CloseCheck.UntrackedFiles, "rollback-proof") {
		f.t.Errorf("ordinary delete did not report the saved rollback file: HTTP %d code=%q file_reported=%t error_type=%T", status,
			reply.Error.Code, slices.Contains(reply.CloseCheck.UntrackedFiles, "rollback-proof"), err)
	}
}

func (f profileRollbackFixture) verifyRetainedComposition(store *Store, retained session.Record) {
	f.t.Helper()
	defer f.cleanupSandbox(store, retained.ID)
	const inspect = "{{.Id}} {{.Image}} {{.State.Running}}"
	f.wait("the restored Manager observes the retained composition", func() bool {
		r, err := store.SessionByID(f.ctx, retained.ID)
		if err != nil {
			return false
		}
		if r.Status == session.StateIncompatible || r.Status == session.StateFailed || r.Status == session.StateDeleted {
			// A matching contract should leave this workspace running. Keep the
			// precise predecessor verdict if reconciliation instead rejects it.
			container := f.docker("container", "inspect", "--format", inspect, retained.ContainerID)
			f.t.Fatalf("restored Manager rejected the retained composition: status=%s incompatibility=%+v container=%q",
				r.Status, r.PublicIncompatibility(), container)
		}
		if r.Lifecycle.OwnerGeneration <= retained.Lifecycle.OwnerGeneration || r.Lifecycle.ResourcesRecoveredGeneration != r.Lifecycle.OwnerGeneration {
			return false
		}
		if !r.IsReadyForWork() || !r.RuntimeReachable || r.ContainerID != retained.ContainerID || r.RuntimeIncarnation != retained.RuntimeIncarnation {
			f.t.Fatalf("restored Manager observed a changed retained workspace: status=%s reachable=%t container=%s", r.Status, r.RuntimeReachable, r.ContainerID)
		}
		return true
	})
	var view struct{ Session session.Record }
	status := f.requestJSON(http.MethodGet, "/v1/sessions/"+retained.ID, "", "", &view)
	if status != http.StatusOK || view.Session.Status != session.StateReady {
		f.t.Fatalf("restored Manager did not expose the retained composition as Ready: HTTP %d state=%s", status, view.Session.Status)
	}
	if observed := f.docker("container", "inspect", "--format", inspect, retained.ContainerID); observed != retained.ContainerID+" "+f.unitBase+" true" {
		f.t.Fatalf("rollback changed or stopped the retained composition: %s", observed)
	}
	if uid := f.docker("exec", "--user", "1000:1000", retained.ContainerID, "/usr/bin/id", "-u"); uid != "1000" {
		f.t.Fatal("retained sandbox no longer runs a user process after rollback")
	}
	f.verifyNode(retained.ContainerID, retained.Environment.Composition.Units)
	f.t.Log("PANDBOX_PROFILE_ROLLBACK_RETAINED http=200 state=ready running=true uid=1000 node=verified unit_mount=read_only")
}

func (f profileRollbackFixture) seedMongoService(store *Store) tools.ComponentCatalog {
	f.t.Helper()
	ref, index, valid := strings.Cut(os.Getenv("PANDBOX_ROLLBACK_SERVICE"), "@")
	native := os.Getenv("PANDBOX_ROLLBACK_SERVICE_PLATFORM")
	if !valid || (ref != "mongo" && ref != "docker.io/library/mongo") || len(index) != 71 || len(native) != 71 ||
		!strings.HasPrefix(index, "sha256:") || !strings.HasPrefix(native, "sha256:") || f.imageID("docker.io/library/mongo@"+index) == "" {
		f.t.Fatal("rollback requires the job's pinned native Mongo service")
	}
	config := tools.ServiceConfig{Platform: "linux/amd64"}
	key := config.ComponentKey("services", "mongo")
	now := time.Now().UTC()
	release := tools.ComponentRelease{Version: "7.0", IndexDigest: index, PlatformDigest: native}
	catalog := tools.ComponentCatalog{ID: key.StorageID(), Key: key, Releases: []tools.ComponentRelease{release}, Complete: true, PublishedAt: &now,
		Latest:  &tools.ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)},
		Refresh: offlineRollbackRefresh(key, now)}
	if _, err := store.database.Collection(ToolCatalogsCollection).InsertOne(f.ctx, catalog); err != nil {
		f.t.Fatal(err)
	}
	return readCatalog(f.t, store, f.ctx, key)
}

func (f profileRollbackFixture) editForMongo(id string) {
	f.t.Helper()
	path := "/v1/environment-profiles/" + id
	var current environment.Profile
	if status := f.request(http.MethodGet, path, "", &current); status != http.StatusOK {
		f.t.Fatalf("read the candidate profile: HTTP %d", status)
	}
	body := fmt.Sprintf(`{"name":%q,"expected_revision":%d,"definition":{"tools":[{"id":"node","selector":{"kind":"exact","version":%q}}],"services":[{"id":"mongo","mongo_mode":"standalone","selector":{"kind":"exact","version":"7.0"}}]}}`, current.Name, current.Revision, rollbackNodeVersion)
	var edited environment.Profile
	if status := f.request(http.MethodPut, path, body, &edited); status != http.StatusOK || edited.Candidate == nil ||
		edited.Admission == nil || edited.Admission.ReleaseID != current.Admission.ReleaseID {
		f.t.Fatalf("edit keeps the exact serving release and requests a Mongo candidate: HTTP %d", status)
	}
}

func (f profileRollbackFixture) waitReleaseAfter(id, previous string, onFailure func(int, *environment.Admission)) string {
	f.t.Helper()
	var profile environment.Profile
	var status int
	if onFailure != nil {
		defer func() {
			if f.t.Failed() {
				onFailure(status, profile.Admission)
			}
		}()
	}
	f.wait("published profile "+id, func() bool {
		status = f.request(http.MethodGet, "/v1/environment-profiles/"+id, "", &profile)
		if status == http.StatusOK && profile.Admission != nil && profile.Admission.State == environment.AdmissionRejected {
			f.t.Fatalf("rollback profile rejected: %s", profile.Admission.ReasonCode)
		}
		return status == http.StatusOK && profile.Admission != nil && profile.Admission.State == environment.AdmissionAdmitted && profile.Admission.ReleaseID != "" && profile.Admission.ReleaseID != previous
	})
	return profile.Admission.ReleaseID
}

func (f profileRollbackFixture) logCandidateFailure(store *Store, worker, id string, httpStatus int, admission *environment.Admission) {
	f.t.Helper()
	// The test deadline may have expired. Read before the registered fixture
	// cleanups stop the processes and drop the database.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), 8*time.Second)
	defer cancel()
	f.logRollbackSnapshot("admission", map[string]any{"awaited_profile": id, "last_http_status": httpStatus, "last_successful_admission": admission}, nil)
	var reads sync.WaitGroup
	reads.Go(func() {
		output, err := exec.CommandContext(ctx, "docker", "logs", "--tail", "80", "--timestamps", worker).CombinedOutput()
		tail := string(output)
		for _, secret := range []string{f.token, f.uri} {
			if secret != "" {
				tail = strings.ReplaceAll(tail, secret, "[redacted]")
			}
		}
		const maxTail = 32 << 10
		if len(tail) > maxTail {
			tail = tail[len(tail)-maxTail:]
		}
		f.t.Logf("rollback snapshot Worker logs (error=%v):\n%s", err, tail)
	})
	reads.Go(func() {
		pool, poolErr := store.readPreparationPool(ctx)
		f.logRollbackSnapshot("preparation pool", pool, poolErr)
		profiles, err := store.ListDesiredEnvironmentProfiles(ctx)
		if err != nil {
			f.logRollbackSnapshot("profiles", nil, err)
		}
		for _, profile := range profiles {
			f.logRollbackSnapshot("profile", map[string]any{
				"id": profile.ID, "active": profile.Active, "revision": profile.Revision, "state_revision": profile.StateRevision,
				"status": profile.Status, "failure": profile.Failure, "work": profile.Work, "frozen_input_bytes": len(profile.FrozenInput),
				"desired": profile.Desired, "ready": profile.Ready, "unit_desired": profile.UnitDesired, "unit_ready": profile.UnitReady, "retry_requested": profile.RetryRequested,
				"retry_work_fence": profile.RetryWorkFence,
			}, nil)
		}
		for _, profile := range profiles {
			if profile.ID == id {
				f.logRollbackArtifacts(ctx, store, profile)
				break
			}
		}
		if poolErr == nil {
			f.logRollbackPlannerClaims(ctx, store, pool)
		}
	})
	reads.Wait()
}

func (f profileRollbackFixture) logCandidateContainerStates(ctx context.Context, worker string) {
	f.t.Helper()
	const state = `{{.Id}} {{.Name}} running={{.State.Running}} exit={{.State.ExitCode}} oom_killed={{.State.OOMKilled}} paused={{.State.Paused}} finished_at={{.State.FinishedAt}} memory={{.HostConfig.Memory}}`
	inspect := func(id string) {
		output, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", state, id).Output()
		f.logRollbackSnapshot("container state "+id, strings.TrimSpace(string(output)), err)
	}
	inspect(worker)
	output, err := exec.CommandContext(ctx, "docker", "container", "ls", "--all", "--no-trunc", "--format", "{{.ID}}",
		"--filter", "label=io.pandbox.test.profile-rollback="+f.name).Output()
	if err != nil {
		f.logRollbackSnapshot("fixture container inventory", nil, err)
		return
	}
	ids := strings.Fields(string(output))
	f.t.Logf("rollback snapshot fixture containers count=%d", len(ids))
	for _, id := range ids[:min(16, len(ids))] {
		if id != worker {
			inspect(id)
		}
	}
}

func (f profileRollbackFixture) logRollbackPlannerClaims(ctx context.Context, store *Store, pool preparationPool) {
	f.t.Helper()
	claims, err := store.preparationClaims(ctx, pool.Slots, time.Now().UTC())
	artifacts, profiles := []map[string]any{}, []map[string]any{}
	for _, a := range claims.artifacts[:min(len(claims.artifacts), 10)] {
		artifacts = append(artifacts, map[string]any{
			"key": a.BuildKey, "status": a.Status, "generation": a.Generation, "claimant": a.Claimant,
			"lease_expires_at": a.LeaseExpiresAt, "resumes_without_new_solve": a.Attempt.ResumesWithoutNewSolve(),
		})
	}
	for _, p := range claims.profiles[:min(len(claims.profiles), 10)] {
		profiles = append(profiles, map[string]any{"profile_id": p.ID, "revision": p.Revision, "work": p.Work})
	}
	f.logRollbackSnapshot("preparation planner claims", map[string]any{
		"artifact_count": len(claims.artifacts), "artifacts": artifacts,
		"profile_count": len(claims.profiles), "profiles": profiles,
	}, err)
}

func (f profileRollbackFixture) logRollbackArtifacts(ctx context.Context, store *Store, profile environment.Profile) {
	f.t.Helper()
	for _, row := range []struct {
		role       string
		resolution *environment.Resolution
	}{{"desired", profile.Desired}, {"ready", profile.Ready}} {
		if row.resolution == nil {
			continue
		}
		key := row.resolution.WorkspaceBuildKey
		a, err := store.Artifact(ctx, key)
		f.logRollbackSnapshot(row.role+" artifact "+key, map[string]any{
			"kind": a.Kind, "tool": a.Tool, "status": a.Status, "generation": a.Generation, "stage": a.Stage,
			"next_attempt_at": a.NextAttemptAt, "last_failure": a.LastFailure, "progress": a.Progress,
			"claimant": a.Claimant, "lease_expires_at": a.LeaseExpiresAt, "attempt": a.Attempt,
			"execution_attempts": a.ExecutionAttempts, "frozen_input_bytes": len(a.BuildInput),
			"image": a.LocalImage, "cleanup_pending": a.CleanupPending,
		}, err)
	}
}

func (f profileRollbackFixture) logRollbackSnapshot(label string, value any, readErr error) {
	f.t.Helper()
	if readErr != nil {
		f.t.Logf("rollback snapshot %s unavailable: %T", label, readErr)
		return
	}
	output, err := json.Marshal(value)
	if err != nil {
		f.t.Logf("rollback snapshot %s serialization failed: %T", label, err)
		return
	}
	f.t.Logf("rollback snapshot %s %s", label, output)
}
