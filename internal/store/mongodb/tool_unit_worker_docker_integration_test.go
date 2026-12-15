//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	coldProfiles     = 6
	upgradedProfiles = 50
)

type unitWorkerFixture struct {
	ctx        context.Context
	store      *Store
	uri        string
	docker     func(context.Context, ...string) string
	filter     string
	mirror     *unitNPMMirror
	builder    tools.BuildxBuilder
	config     tools.WorkerConfig
	stopWorker func()
}

func TestToolUnitWorkerCoalescesProfilesOnDocker(t *testing.T) {
	baseRef := os.Getenv("PANDBOX_TEST_TOOL_UNIT_BASE")
	if baseRef == "" {
		t.Skip("requires the exact Tools job sandbox base")
	}
	if runtime.GOARCH != "amd64" {
		t.Fatal("the admitted package fixture is linux/amd64")
	}
	f := newUnitWorkerFixture(t, baseRef)
	drained, cleanupAlias := startLegacySolve(t, f.ctx, f.store, &f.builder, os.Getenv("PANDBOX_ROLLBACK_WORKER"), os.Getenv("PANDBOX_ROLLBACK_SHA"))
	creates := watchToolUnitContainerCreates(t, f.ctx, f.docker, f.filter)
	original := f.coldStartAndJoin(t, drained)
	updated, elapsed := f.upgradeThroughOutage(t, original)
	f.assertPhysicalWork(t, creates(), elapsed)

	// Keep the replacement Worker running. A third instance could compete
	// with the previous instance's still-live heartbeat.
	t.Run("broken-executable-refused", func(t *testing.T) {
		f.assertRefusalAndEdit(t, updated)
	})
	f.stopWorker()
	cleanupAlias(f.newWorker(t))
	f.assertLaunchAndReconnect(t, original, updated)
	f.assertRetirement(t, original, updated)
	if got := f.docker(f.ctx, "container", "ls", "--all", "--filter", "name=^/buildx_buildkit_default$", "--format", "{{.ID}}"); got != "" {
		t.Fatalf("unexpected default BuildKit container on the Tools Engine: %s", got)
	}
	t.Log("PANDBOX_TOOL_UNIT_WORKER default_buildkit_containers=0")
}

func newUnitWorkerFixture(t *testing.T, baseRef string) *unitWorkerFixture {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(stop)
	owner := os.Getenv("CI_JOB_ID")
	labels := ciToolImageLabels()
	if owner == "" || labels["io.pandbox.resource.owner"] != owner || labels["io.pandbox.resource.managed"] != "true" {
		t.Fatal("unit Worker needs the exact Tools job ownership")
	}
	labels["io.pandbox.fixture"] = "tool-unit-worker"
	base, err := tools.ResolveLocalImage(ctx, "docker", baseRef)
	if err != nil {
		t.Fatal(err)
	}
	docker := toolUnitFixtureDocker(t)
	engine := docker(ctx, "info", "--format", "{{.ID}}")
	container := docker(ctx, "container", "inspect", "--format", "{{.Id}}", os.Getenv("HOSTNAME"))
	if inspected := docker(ctx, "container", "inspect", "--format", `{{index .Config.Labels "io.pandbox.resource.owner"}}`, container); inspected != owner {
		t.Fatal("the npm fixture's network namespace belongs to another job")
	}
	mirror := newUnitNPMMirror(t, ctx)
	store, _, uri := catalogIntegrationStore(t)
	installation, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	filter := "label=io.pandbox.installation-id=" + installation
	f := &unitWorkerFixture{ctx: ctx, store: store, uri: uri, docker: docker, filter: filter, mirror: mirror}
	t.Cleanup(func() { f.cleanup(t) })
	seedOfflineRollbackCatalogs(t, ctx, store)
	config := tools.ServiceConfig{Platform: "linux/amd64", BaseImage: base,
		CatalogSources: tools.CatalogSourcesForEndpoints(rollbackCatalogEndpoint, rollbackCatalogEndpoint)}
	miseBinary := filepath.Join(t.TempDir(), "mise-fixture")
	if err := os.WriteFile(miseBinary, fmt.Appendf(nil, "#!/bin/sh\nexport npm_config_registry=%s AUBE_FETCH_RETRIES=0 MISE_HTTP_RETRIES=0\nexec /usr/local/bin/mise \"$@\"\n", mirror.origin), 0o700); err != nil {
		t.Fatal(err)
	}
	f.builder = tools.BuildxBuilder{OwnerScope: installation, EngineID: engine, ImageLabels: labels}.WithToolUnitFixtureSource(container, mirror.origin)
	f.config = tools.WorkerConfig{Service: config, UnitVolumes: true,
		PollEvery: 400 * time.Millisecond, RefreshEvery: time.Hour, BuildTimeout: time.Minute,
		Mise: tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: miseBinary}}}
	return f
}

func (f *unitWorkerFixture) cleanup(t *testing.T) {
	t.Helper()
	docker, filter := f.docker, f.filter
	clean, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, id := range strings.Fields(docker(clean, "container", "ls", "-aq", "--filter", filter)) {
		docker(clean, "container", "rm", "-fv", id)
	}
	for _, name := range strings.Fields(docker(clean, "volume", "ls", "-q", "--filter", filter)) {
		docker(clean, "volume", "rm", name)
	}
	if got := docker(clean, "volume", "ls", "-q", "--filter", filter); got != "" {
		t.Errorf("fixture volumes remained: %s", got)
	}
}

func (f *unitWorkerFixture) newWorker(t *testing.T) *tools.Worker {
	t.Helper()
	worker, err := tools.NewWorker(f.store, nil, f.builder, f.config)
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func (f *unitWorkerFixture) startWorker(t *testing.T) {
	t.Helper()
	worker := f.newWorker(t)
	runCtx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = worker.Run(runCtx) }()
	f.stopWorker = sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(f.stopWorker)
}

func (f *unitWorkerFixture) addProfiles(t *testing.T, first, end int) {
	t.Helper()
	for i := first; i < end; i++ {
		at := time.Now().UTC()
		profile := environment.Profile{ID: fmt.Sprintf("profile-%d", i), Name: fmt.Sprintf("Profile %d", i), OwnerID: "unit-fixture-owner", Revision: 1, CreatedAt: at,
			UpdatedAt: at, Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectLatest}}}, Services: []environment.ServiceChoice{}}}
		if err := f.store.CreateEnvironmentProfile(f.ctx, profile); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *unitWorkerFixture) coldStartAndJoin(t *testing.T, assertLegacyDrain func()) tools.ToolUnitJob {
	t.Helper()
	f.setLatestUnitCatalog(t, f.mirror.componentRelease("0.156.1"))
	f.addProfiles(t, 0, coldProfiles)
	f.startWorker(t)
	original := f.awaitProfiles(t, f.store, coldProfiles, "0.156.1")
	assertLegacyDrain()
	if original.Generation != 2 {
		t.Fatalf("old unit needed more than one input claim and one build claim: %d", original.Generation)
	}
	f.addProfiles(t, coldProfiles, upgradedProfiles)
	joined := f.awaitProfiles(t, f.store, upgradedProfiles, "0.156.1")
	if !joined.Published.SameToolGeneration(*original.Published) {
		t.Fatal("new profiles did not reuse the installed generation")
	}
	volumes := strings.Fields(f.docker(f.ctx, "volume", "ls", "-q", "--filter", f.filter))
	if len(volumes) != 1 || volumes[0] != original.Published.Volume {
		t.Fatalf("old unit produced unexpected volumes: %v", volumes)
	}
	return original
}

func (f *unitWorkerFixture) upgradeThroughOutage(t *testing.T, original tools.ToolUnitJob) (tools.ToolUnitJob, time.Duration) {
	t.Helper()
	mirror := f.mirror
	// The broken release is only for the exact pin below. Latest must stay
	// on the good version while the owner edits the refused profile.
	mirror.metadataUnavailable.Store(true)
	f.setLatestUnitCatalog(t, mirror.componentRelease("0.157.0"), mirror.componentRelease("0.158.0"))
	pending := f.awaitSourceBackoff(t, original)
	f.stopWorker()
	f.restartWithPinnedUnit(t, original, pending)
	bump := time.Now()
	updated := f.awaitProfiles(t, f.store, upgradedProfiles, "0.157.0")
	if updated.Published.Volume == original.Published.Volume || !verifiedAllCodexUnitProbes(updated) {
		t.Fatalf("bumped unit lacks a distinct volume or all five verified probes: %+v", updated.Codex)
	}
	return updated, time.Since(bump)
}

func (f *unitWorkerFixture) assertPhysicalWork(t *testing.T, creates string, elapsed time.Duration) {
	t.Helper()
	docker, ctx, filter := f.docker, f.ctx, f.filter
	installs, verifies := strings.Count(creates, "-install-"), strings.Count(creates, "-verify-")
	finalVolumes := strings.Fields(docker(ctx, "volume", "ls", "-q", "--filter", filter))
	images := docker(ctx, "image", "ls", "-q", "--filter", filter)
	// Each version installs and verifies once. The outage also forces one
	// offline re-verification of the old unit under the new policy.
	if installs != 2 || verifies != 3 || len(finalVolumes) != 2 || images != "" {
		t.Fatalf("unexpected physical work: installers=%d verifiers=%d volumes=%v images=%s", installs, verifies, finalVolumes, images)
	}
	for _, version := range []string{"0.156.1", "0.157.0"} {
		if wrapper, native := f.mirror.count(version); wrapper != 1 || native != 1 {
			t.Fatalf("Codex %s downloads: wrapper=%d native=%d", version, wrapper, native)
		}
	}
	t.Logf("PANDBOX_TOOL_UNIT_WORKER initial_profiles=%d upgraded_profiles=%d installs=%d verifies=%d downloads_per_package=1 codex_probes_verified=5 bump_ms=%d", coldProfiles, upgradedProfiles, installs, verifies, elapsed.Milliseconds())
}

func (f *unitWorkerFixture) assertRefusalAndEdit(t *testing.T, updated tools.ToolUnitJob) {
	t.Helper()
	store, ctx := f.store, f.ctx
	now := time.Now().UTC()
	broken := environment.Profile{ID: "broken-verification", Name: "Broken verification", OwnerID: "broken-owner",
		Revision: 1, CreatedAt: now, UpdatedAt: now, Definition: environment.Definition{Tools: []environment.ToolChoice{
			{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.158.0"}},
		}}}
	if err := store.CreateEnvironmentProfile(ctx, broken); err != nil {
		t.Fatal(err)
	}
	assertBrokenToolUnitRejected(t, store, ctx, broken)
	f.assertBrokenToolVersionReplacedByEdit(t, broken, updated)
}

func (f *unitWorkerFixture) assertLaunchAndReconnect(t *testing.T, original, updated tools.ToolUnitJob) {
	t.Helper()
	f.assertPublishedToolLaunch(t, *original.Published, original.Published.Volume, "0.156.1")
	f.assertPublishedToolLaunch(t, *original.Published, updated.Published.Volume, "")
	f.assertPublishedToolLaunch(t, *updated.Published, updated.Published.Volume, "0.157.0")
	reopened := openToolWorkerStore(t, f.uri)
	defer reopened.Close(context.Background())
	if reloaded := f.awaitProfiles(t, reopened, upgradedProfiles, "0.157.0"); reloaded.Published.Volume != updated.Published.Volume {
		t.Fatal("published unit changed on reconnect")
	}
	// The outage pinned the old volume for independent re-verification.
	if err := f.store.ArchiveEnvironmentProfileCAS(f.ctx, "separate-owner", "verify-installed-unit", 1, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

// All fifty profiles now refer to the bumped unit. Age the old row and let a
// fresh Worker discover it and clean up its actual Engine volume.
func (f *unitWorkerFixture) assertRetirement(t *testing.T, old, current tools.ToolUnitJob) {
	t.Helper()
	store, docker, filter := f.store, f.docker, f.filter
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	volumes := func() []string {
		return strings.Fields(docker(ctx, "volume", "ls", "-q", "--filter", filter))
	}
	oldVolume, currentVolume := old.Published.Volume, current.Published.Volume
	if before := volumes(); !slices.Contains(before, oldVolume) || !slices.Contains(before, currentVolume) {
		t.Fatalf("expected both owned tool volumes before retention, got %v", before)
	}
	if holders := docker(ctx, "container", "ls", "-aq", "--filter", "volume="+oldVolume); holders != "" {
		t.Fatalf("the old unit volume still has container holders: %s", holders)
	}
	now := time.Now().UTC()
	aged, err := store.toolUnits().UpdateByID(ctx, old.Key, bson.M{"$set": bson.M{"updated_at": now.Add(-time.Hour)}})
	if err != nil || aged.ModifiedCount != 1 {
		t.Fatalf("age the unreferenced unit: %v, %v", aged, err)
	}
	candidates, err := store.ToolUnitRetentionCandidates(ctx, "", now.Add(-10*time.Minute))
	if err != nil || len(candidates) != 1 || candidates[0].Key != old.Key ||
		candidates[0].Published == nil || !candidates[0].Published.SameToolGeneration(*old.Published) {
		t.Fatalf("expected only the old published generation: %+v, err=%v", candidates, err)
	}
	if err := f.newWorker(t).MaintainArtifacts(ctx); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.ListToolUnits(ctx, []string{old.Key, current.Key})
	_, oldPresent := jobs[old.Key]
	serving := jobs[current.Key].Published
	if err != nil || oldPresent || serving == nil || !serving.SameToolGeneration(*current.Published) {
		t.Fatalf("retention did not settle only the old unit: old_present=%t current=%+v err=%v", oldPresent, serving, err)
	}
	if after := volumes(); slices.Contains(after, oldVolume) || !slices.Contains(after, currentVolume) {
		t.Fatalf("retention did not remove only the unreferenced volume, got %v", after)
	}
	t.Logf("PANDBOX_TOOL_UNIT_RETENTION old_volume=removed current_volume=retained observed_take_seq=%d", candidates[0].TakeSeq)
}

// watchToolUnitContainerCreates streams the fixture's container create
// events from now on. The Engine keeps only a short event history, so a
// concurrent fixture on the same Engine can push them out before a later
// --since query. The stream receives them live. Stopping it adds that query
// as well, and events are joined by container ID so a re-created container
// still counts.
func watchToolUnitContainerCreates(t *testing.T, ctx context.Context, docker func(context.Context, ...string) string, filter string) func() string {
	t.Helper()
	since := time.Now().Format(time.RFC3339Nano)
	args := []string{"--filter", "type=container", "--filter", "event=create", "--filter", filter,
		"--format", `{{.Actor.ID}} {{index .Actor.Attributes "name"}}`}
	streamCtx, cancel := context.WithCancel(ctx)
	stream := exec.CommandContext(streamCtx, "docker", append([]string{"events", "--since", since}, args...)...)
	var streamed bytes.Buffer
	stream.Stdout = &streamed
	if err := stream.Start(); err != nil {
		cancel()
		t.Fatalf("Docker event stream did not start: %v", err)
	}
	stop := sync.OnceFunc(func() { cancel(); _ = stream.Wait() })
	t.Cleanup(stop)
	return func() string {
		t.Helper()
		replayed := docker(ctx, append([]string{"events", "--since", since, "--until", time.Now().Format(time.RFC3339Nano)}, args...)...)
		stop()
		names := map[string]string{}
		for _, line := range strings.Split(streamed.String()+"\n"+replayed, "\n") {
			if id, name, ok := strings.Cut(strings.TrimSpace(line), " "); ok && id != "" {
				names[id] = name
			}
		}
		created := make([]string, 0, len(names))
		for _, name := range names {
			created = append(created, name)
		}
		slices.Sort(created)
		return strings.Join(created, "\n")
	}
}

func toolUnitFixtureDocker(t *testing.T) func(context.Context, ...string) string {
	return func(ctx context.Context, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("Docker fixture command failed: %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
}

func assertBrokenToolUnitRejected(t *testing.T, store *Store, ctx context.Context, profile environment.Profile) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		current, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.UnitReady != nil || current.DecideAdmission(time.Now()).State == environment.AdmissionAdmitted {
			t.Fatal("the broken unit was published or admitted")
		}
		if current.UnitDesired != nil {
			rows, err := store.ListToolUnits(ctx, current.UnitDesired.Composition.Keys)
			if err != nil {
				t.Fatal(err)
			}
			for _, unit := range rows {
				if unit.Status != tools.ArtifactFailed {
					continue
				}
				if unit.LastFailure == nil || unit.LastFailure.Code != "unit_probe_incompatible" ||
					unit.LastFailure.Class != tools.FailureCompatibility || unit.Published != nil || unit.Attempt != nil {
					t.Fatalf("expected offline verifier rejection, no publication and confirmed cleanup: %+v", unit.LastFailure)
				}
				t.Log("PANDBOX_BROKEN_UNIT_REFUSED reason=unit_probe_incompatible published=false admitted=false")
				return
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatal("real Worker did not record an offline verifier rejection")
}

// While the Worker runs, the owner reads which tool version failed and why,
// edits the same profile to a good version, and the edited revision is
// admitted with exactly that version, without Retry. The failure is a refusal
// by offline verification; the good version is the unit this stand already
// published, reused, not a fresh install.
func (f *unitWorkerFixture) assertBrokenToolVersionReplacedByEdit(t *testing.T, broken environment.Profile, good tools.ToolUnitJob) {
	t.Helper()
	store, ctx, config := f.store, f.ctx, f.config.Service
	stored, err := store.EnvironmentProfile(ctx, broken.OwnerID, broken.ID)
	if err != nil {
		t.Fatal(err)
	}
	views, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{stored}, config, time.Now().UTC())
	if err != nil || len(views) != 1 || views[0].Preparation == nil {
		t.Fatalf("public projection: %+v, %v", views, err)
	}
	failed := *views[0].Preparation
	const subject = "Codex 0.158.0 — "
	if failed.State != "failed" || failed.ReasonCode != "unit_probe_incompatible" || !strings.HasPrefix(failed.Reason, subject) || len(failed.Reason) == len(subject) {
		t.Fatalf("the profile does not name the refused version with its reason: %+v", failed)
	}
	edited := stored.Definition
	edited.Tools = []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.157.0"}}}
	if edited.Services == nil {
		edited.Services = []environment.ServiceChoice{}
	}
	saved, err := store.UpdateEnvironmentProfileCAS(ctx, broken.OwnerID, broken.ID, stored.Revision, stored.Name, edited, time.Now().UTC())
	if err != nil || saved.ID != broken.ID || saved.Revision != stored.Revision+1 {
		t.Fatalf("edit the same profile: %+v, %v", saved, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		current, err := store.EnvironmentProfileForAdmission(ctx, broken.OwnerID, broken.ID)
		if err != nil {
			t.Fatal(err)
		}
		release := current.PublishedComposition()
		if current.Revision == saved.Revision && release != nil && current.DecideAdmission(time.Now()).State == environment.AdmissionAdmitted {
			if len(release.Tools) != 1 || release.Tools[0].ID != "codex" || release.Tools[0].Version != "0.157.0" ||
				current.RetryRequested || current.RetrySequence != stored.RetrySequence {
				t.Fatalf("admitted, but not exactly the edited version without Retry: tools=%+v retry=%t sequence %d->%d",
					release.Tools, current.RetryRequested, stored.RetrySequence, current.RetrySequence)
			}
			if release.Composition == nil || len(release.Composition.Units) != 1 || release.Composition.Units[0].Volume != good.Published.Volume {
				t.Fatalf("the edited revision does not reuse the published 0.157.0 unit: %+v", release.Composition)
			}
			views, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{current}, config, time.Now().UTC())
			if err != nil || len(views) != 1 || views[0].Preparation == nil || views[0].Preparation.State == "failed" || views[0].Preparation.Reason != "" {
				t.Fatalf("the old failure is still shown: %+v, %v", views, err)
			}
			t.Logf("PANDBOX_TOOL_VERSION_EDIT_RECEIPT profile=%s refused=%q reason_code=%s revision=%d->%d admitted=codex@0.157.0 unit=reused retry=none",
				current.ID, "Codex 0.158.0", failed.ReasonCode, stored.Revision, current.Revision)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the edited revision was not admitted: revision=%d admission=%+v", current.Revision, current.DecideAdmission(time.Now()))
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func (f *unitWorkerFixture) assertPublishedToolLaunch(t *testing.T, unit artifact.ToolUnit, volume, version string) {
	t.Helper()
	ctx, base, labels := f.ctx, f.config.Service.BaseImage, f.builder.ImageLabels
	launch, err := artifact.ComposeToolLaunch([]artifact.ToolUnit{unit})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(launch)
	if err != nil {
		t.Fatal(err)
	}
	const script = `
import { spawnSync } from 'node:child_process';
import { readFile } from 'node:fs/promises';
import { activateToolLaunch, ToolMountRejected } from '/opt/pandbox/runtime/tool-launch.mjs';
try {
  const profilePath = await activateToolLaunch(process.argv[1], '/opt/pandbox/runtime/process-profile.json');
  const profile = JSON.parse(await readFile(profilePath, 'utf8'));
  const child = spawnSync('/usr/bin/setpriv', ['--reuid=1000', '--regid=1000', '--clear-groups', 'codex', '--version'],
    { env: { ...profile.environment, PATH: profile.path }, encoding: 'utf8' });
  if (child.status !== 0) throw new Error('the mounted Codex executable did not start');
  console.log(child.stdout.trim());
} catch (error) {
  if (!(error instanceof ToolMountRejected)) throw error;
  process.exitCode = error.exitCode;
}`
	args := append([]string{"run", "--rm", "--network=none", "--read-only", "--pull=never", "--user=0:0",
		"--tmpfs", "/run/pandbox:rw,nosuid,nodev,mode=0755", "--mount", "type=volume,source=" + volume + ",target=" + unit.Root() + ",readonly,volume-nocopy",
		"--entrypoint=/usr/local/bin/node"}, dockerRetentionLabels("--label", labels)...)
	command := exec.CommandContext(ctx, "docker", append(args, base, "--input-type=module", "-e", script, string(encoded))...)
	output, err := command.CombinedOutput()
	if version == "" {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 80 || len(output) != 0 {
			t.Fatalf("production initializer did not refuse the substituted generation before the user command: %v %s", err, output)
		}
		return
	}
	if err != nil || strings.TrimSpace(string(output)) != "codex-cli "+version {
		t.Fatalf("production initializer did not launch the exact unit as UID 1000: %v %s", err, output)
	}
}

func (f *unitWorkerFixture) awaitSourceBackoff(t *testing.T, original tools.ToolUnitJob) tools.ToolUnitJob {
	t.Helper()
	store, ctx := f.store, f.ctx
	// Let the short retry elapse normally. Advance the later persisted dates
	// after checking them so an addressed job need not wait fifteen minutes.
	var pending tools.ToolUnitJob
	for step, delay := range []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute} {
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) && ctx.Err() == nil {
			profile, err := store.EnvironmentProfile(ctx, "unit-fixture-owner", "profile-0")
			if err != nil {
				t.Fatal(err)
			}
			if ready := profile.PublishedComposition(); ready == nil || len(ready.Composition.Units) != 1 || !ready.Composition.Units[0].SameToolGeneration(*original.Published) {
				t.Fatal("the pending source outage replaced the verified release")
			}
			if target := profile.UnitDesired; target != nil && len(target.Tools) == 1 && target.Tools[0].Version == "0.157.0" {
				rows, err := store.ListToolUnits(ctx, target.Composition.Keys)
				if err != nil {
					t.Fatal(err)
				}
				pending = rows[target.Composition.Keys[0]]
				if pending.Status == tools.ArtifactFailed || pending.Failures == int64(step+1) && pending.NextAttempt != nil {
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		if pending.Status != tools.ArtifactQueued || pending.Failures != int64(step+1) || pending.NextAttempt == nil ||
			pending.LastFailure == nil || pending.LastFailure.Source != "npm" || pending.LastFailure.Code != "unit_source_unavailable" {
			t.Fatalf("real HTTP 503 did not produce source retry %d: status=%s failures=%d failure=%+v", step+1, pending.Status, pending.Failures, pending.LastFailure)
		}
		remaining := pending.NextAttempt.Sub(pending.LastFailure.OccurredAt)
		if remaining < delay || remaining > delay+delay/10 {
			t.Fatalf("source retry %d has duration %s, want %s plus jitter", step+1, remaining, delay)
		}
		if step > 0 && delay < 15*time.Minute {
			expireUnitFixtureWait(t, ctx, store, pending)
		}
	}
	return pending
}

func (f *unitWorkerFixture) restartWithPinnedUnit(t *testing.T, original, pending tools.ToolUnitJob) {
	t.Helper()
	store, ctx, mirror := f.store, f.ctx, f.mirror
	// Simulate a verifier policy upgrade for one pinned, already installed
	// unit. The published receipt and policy agree before the new Worker runs.
	oldPolicy := original.Verification
	oldPolicy.Policy = "fixture-previous-policy"
	result, err := store.toolUnits().UpdateOne(ctx, bson.M{"_id": original.Key, "generation": original.Generation,
		"status": tools.ArtifactReady, "published.verification": original.Published.Verification},
		bson.M{"$set": bson.M{"verification": oldPolicy, "published.verification": oldPolicy.Key(original.Published.InstallKey)}})
	if err != nil || result.MatchedCount != 1 {
		t.Fatalf("record the previous policy for the exact installed generation: %v", err)
	}
	at := time.Now().UTC()
	if err := store.CreateEnvironmentProfile(ctx, environment.Profile{ID: "verify-installed-unit", Name: "Pinned installed tool",
		OwnerID: "separate-owner", Revision: 1, CreatedAt: at, UpdatedAt: at, Definition: environment.Definition{
			Tools:    []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: original.Input.Version}}},
			Services: []environment.ServiceChoice{},
		}}); err != nil {
		t.Fatal(err)
	}
	// The stopped Worker's heartbeat is stale. Preserve the real tool lease
	// and retry deadline while transferring the supervisor to a new identity.
	if _, err := store.database.Collection(ToolWorkerStateCollection).UpdateByID(ctx, tools.WorkerStateID,
		bson.M{"$set": bson.M{"heartbeat_at": time.Now().Add(-time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	faults := mirror.metadataFaults.Load()
	f.startWorker(t)
	wait, err := store.ToolUnitSourceWait(ctx, "npm", time.Now().UTC())
	if err != nil || wait == nil || !wait.Equal(*pending.NextAttempt) || faults < 6 {
		t.Fatalf("source deadline changed across restart: %+v %v faults=%d", wait, err, faults)
	}
	// A source-free profile also prepares while the pinned unit is verified.
	if err := store.CreateEnvironmentProfile(ctx, environment.Profile{ID: "other-source-free-profile", Name: "No tools",
		OwnerID: "separate-owner", Revision: 1, CreatedAt: at, UpdatedAt: at,
		Definition: environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{}}}); err != nil {
		t.Fatal(err)
	}
	f.awaitOfflineVerification(t, original, pending, at.Add(35*time.Second))
	if mirror.metadataFaults.Load() != faults {
		t.Fatal("replacement retried the paused source before it was due")
	}
	mirror.metadataUnavailable.Store(false)
	expireUnitFixtureWait(t, ctx, store, pending)
	t.Logf("PANDBOX_TOOL_UNIT_OUTAGE short=2s reached=15m failed_http_requests=%d replacement_kept_due=true last_ready_preserved=true independent_profile_published=true offline_reverification_preserved_volume=true", faults)
}

func (f *unitWorkerFixture) awaitOfflineVerification(t *testing.T, original, pending tools.ToolUnitJob, deadline time.Time) {
	t.Helper()
	store, ctx := f.store, f.ctx
	var offline bool
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if networks := f.docker(ctx, "container", "ls", "--filter", f.filter, "--filter", "name=-verify-", "--format", "{{.Networks}}"); networks != "" {
			if networks != "none" {
				t.Fatalf("the verifier container could reach the network: %q", networks)
			}
			offline = true
		}
		other, err := store.EnvironmentProfile(ctx, "separate-owner", "other-source-free-profile")
		if err != nil {
			t.Fatal(err)
		}
		rechecked, err := store.EnvironmentProfile(ctx, "separate-owner", "verify-installed-unit")
		if err != nil {
			t.Fatal(err)
		}
		if ready := rechecked.PublishedComposition(); other.PublishedComposition() != nil && ready != nil {
			units := ready.Composition.Units
			if !offline || len(units) != 1 || !units[0].SameToolGeneration(*original.Published) || units[0].Verification != original.Published.Verification {
				t.Fatalf("the installed unit was not verified offline with the current policy: offline=%t units=%+v", offline, units)
			}
			rows, err := store.ListToolUnits(ctx, []string{pending.Key})
			parked := rows[pending.Key]
			if err != nil || parked.Generation != pending.Generation || parked.Status != tools.ArtifactQueued ||
				parked.NextAttempt == nil || !parked.NextAttempt.Equal(*pending.NextAttempt) {
				t.Fatalf("replacement retried the paused source before it was due: %+v, %v", parked, err)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the independent and pinned profiles could not publish while npm waited")
}

func expireUnitFixtureWait(t *testing.T, ctx context.Context, store *Store, pending tools.ToolUnitJob) {
	t.Helper()
	result, err := store.toolUnits().UpdateOne(ctx, bson.M{"_id": pending.Key, "generation": pending.Generation, "next_attempt_at": pending.NextAttempt},
		bson.M{"$set": bson.M{"next_attempt_at": time.Now().UTC()}})
	if err != nil || result.MatchedCount != 1 {
		t.Fatalf("advance the exact source deadline: %v", err)
	}
}

func (f *unitWorkerFixture) setLatestUnitCatalog(t *testing.T, release tools.ComponentRelease, pinned ...tools.ComponentRelease) {
	t.Helper()
	store, ctx, config := f.store, f.ctx, f.config.Service
	key := config.ComponentKey("tools", "codex")
	records := append([]tools.ComponentRelease{release}, pinned...)
	if previous, err := store.ReadComponentCatalog(ctx, key); err == nil {
		records = append(records, previous.Releases...)
	}
	now := time.Now().UTC()
	value := tools.ComponentCatalog{ID: key.StorageID(), Key: key, Releases: records, Complete: true, PublishedAt: &now,
		Latest:  &tools.ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)},
		Refresh: tools.CatalogRefresh{Phase: tools.CatalogIdle, Continuation: tools.CatalogContinuation{Visited: []string{}, Releases: []tools.ComponentRelease{}}}}
	if _, err := store.database.Collection(ToolCatalogsCollection).ReplaceOne(ctx, bson.M{"_id": key.StorageID()}, value, options.Replace().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
}

func TestToolUnitFixturePublishesBothCatalogPins(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	seedOfflineRollbackCatalogs(t, ctx, store)
	config := tools.ServiceConfig{Platform: "linux/amd64", CatalogSources: tools.CatalogSourcesForEndpoints(rollbackCatalogEndpoint, rollbackCatalogEndpoint)}
	f := unitWorkerFixture{store: store, ctx: ctx, config: tools.WorkerConfig{Service: config}}
	for _, version := range []string{"0.156.1", "0.157.0"} {
		release := tools.ComponentRelease{Version: version, Backend: "npm:@openai/codex", SourceIdentity: "fixture:" + version}
		f.setLatestUnitCatalog(t, release)
		catalog := readCatalog(t, store, ctx, config.ComponentKey("tools", "codex"))
		got, _, err := tools.ResolveComponentSelector(catalog, environment.Selector{Kind: environment.SelectLatest}, time.Now())
		if err != nil || got != release {
			t.Fatalf("Latest=%+v, want %+v: %v", got, release, err)
		}
	}
}

func (f *unitWorkerFixture) awaitProfiles(t *testing.T, store *Store, count int, version string) tools.ToolUnitJob {
	t.Helper()
	ctx := f.ctx
	deadline := time.Now().Add(55 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		rows, err := store.ListEnvironmentProfiles(ctx, "unit-fixture-owner")
		if err != nil {
			t.Fatal(err)
		}
		key, done := "", 0
		for _, profile := range rows {
			if target := profile.UnitDesired; profile.ID == "profile-0" && target != nil && target.Composition != nil &&
				len(target.Tools) == 1 && target.Tools[0].Version == version {
				jobs, err := store.ListToolUnits(ctx, target.Composition.Keys)
				if err != nil {
					t.Fatal(err)
				}
				for _, job := range jobs {
					if job.Status == tools.ArtifactFailed {
						t.Fatalf("tool unit failed before publication: version=%s generation=%d failure=%+v", version, job.Generation, job.LastFailure)
					}
				}
			}
			ready := profile.PublishedComposition()
			if ready == nil || len(ready.Tools) != 1 || ready.Tools[0].Version != version {
				continue
			}
			target := ready.Composition.Keys[0]
			if key != "" && key != target {
				t.Fatal("profiles prepared the same Codex version as different units")
			}
			key = target
			done++
		}
		if done == count {
			jobs, err := store.ListToolUnits(ctx, []string{key})
			if err != nil || jobs[key].ReadyUnit() == nil {
				t.Fatalf("published profiles do not point to a verified unit: %v", err)
			}
			return jobs[key]
		}
		time.Sleep(200 * time.Millisecond)
	}
	if row, err := store.EnvironmentProfile(ctx, "unit-fixture-owner", "profile-0"); err == nil && row.UnitDesired != nil && row.UnitDesired.Composition != nil {
		if units, err := store.ListToolUnits(ctx, row.UnitDesired.Composition.Keys); err == nil {
			for _, unit := range units {
				t.Logf("tool=%s version=%s status=%s stage=%s generation=%d next=%v last_failure=%+v",
					unit.Input.Tool, unit.Input.Version, unit.Status, unit.Stage, unit.Generation, unit.NextAttempt, unit.LastFailure)
			}
		}
	}
	t.Fatalf("%d profiles did not publish Codex %s on the Worker", count, version)
	return tools.ToolUnitJob{}
}

func verifiedAllCodexUnitProbes(row tools.ToolUnitJob) bool {
	report := row.Codex
	return row.ProbeProfile == tools.CodexProbeProfileV3 && report != nil && report.ManagedExec.Status == tools.CapabilityVerified &&
		report.PlainTUI.Status == tools.CapabilityVerified && report.AppServer.Status == tools.CapabilityVerified &&
		report.AuthOwner.Status == tools.CapabilityVerified && report.Observer.Status == tools.CapabilityVerified
}
