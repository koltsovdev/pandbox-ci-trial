//go:build integration

package mongodb

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	gelf "gopkg.in/Graylog2/go-gelf.v2/gelf"
)

func TestToolUnitWorkerCoalescesProfilesOnDocker(t *testing.T) {
	baseRef := os.Getenv("PANDBOX_TEST_TOOL_UNIT_BASE")
	if baseRef == "" {
		t.Skip("requires the exact Tools job sandbox base")
	}
	if runtime.GOARCH != "amd64" {
		t.Fatal("the admitted package fixture is linux/amd64")
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Minute)
	defer stop()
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
	const payloadTolerance = 1 << 20
	var bumpPayload int64
	for _, count := range []int{6, 50} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			docker := toolUnitFixtureDocker(t)
			store, _, uri := catalogIntegrationStore(t)
			installation, err := store.InstallationID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			filter := "label=io.pandbox.installation-id=" + installation
			t.Cleanup(func() {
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
			})
			seedOfflineRollbackCatalogs(t, ctx, store)
			config := tools.ServiceConfig{Platform: "linux/amd64", BaseImage: base,
				CatalogSources: tools.CatalogSourcesForEndpoints(rollbackCatalogEndpoint, rollbackCatalogEndpoint)}
			miseBinary := filepath.Join(t.TempDir(), "mise-fixture")
			if err := os.WriteFile(miseBinary, fmt.Appendf(nil, "#!/bin/sh\nexport npm_config_registry=%s AUBE_FETCH_RETRIES=0 MISE_HTTP_RETRIES=0\nexec /usr/local/bin/mise \"$@\"\n", mirror.origin), 0o700); err != nil {
				t.Fatal(err)
			}
			builder := tools.BuildxBuilder{OwnerScope: installation, EngineID: engine, ImageLabels: labels}.WithToolUnitFixtureSource(container, mirror.origin)
			assertLegacyDrain := func() {}
			assertLegacyAliasCleanup := func(*tools.Worker) {}
			if count == 6 {
				assertLegacyDrain, assertLegacyAliasCleanup = startLegacySolve(t, ctx, store, &builder, os.Getenv("PANDBOX_ROLLBACK_WORKER"), os.Getenv("PANDBOX_ROLLBACK_SHA"))
			}
			newWorker := func(repository *Store) *tools.Worker {
				worker, err := tools.NewWorker(repository, nil, builder, tools.WorkerConfig{Service: config, UnitVolumes: true,
					PollEvery: 400 * time.Millisecond, RefreshEvery: time.Hour, BuildTimeout: time.Minute,
					Mise: tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: miseBinary}}})
				if err != nil {
					t.Fatal(err)
				}
				return worker
			}
			setLatestUnitCatalog(t, store, ctx, config, mirror.componentRelease("0.156.1"))
			for i := range count {
				at := time.Now().UTC()
				profile := environment.Profile{ID: fmt.Sprintf("profile-%d", i), Name: fmt.Sprintf("Profile %d", i), OwnerID: "unit-fixture-owner", Revision: 1, CreatedAt: at,
					UpdatedAt: at, Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectLatest}}}, Services: []environment.ServiceChoice{}}}
				if i == 0 && count == 6 {
					profile.PreparationRequestedAt = at
				}
				if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
					t.Fatal(err)
				}
			}
			runWorker := func(repository *Store) func() {
				runCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				worker := newWorker(repository)
				go func() { defer close(done); _ = worker.Run(runCtx) }()
				finish := sync.OnceFunc(func() { cancel(); <-done })
				t.Cleanup(finish)
				return finish
			}
			createdContainers := watchToolUnitContainerCreates(t, ctx, docker, filter)
			finish := runWorker(store)
			original := awaitToolUnitProfiles(t, store, ctx, count, "0.156.1")
			assertLegacyDrain()
			if original.Generation != 2 {
				t.Fatalf("old unit needed more than one input claim and one build claim: %d", original.Generation)
			}
			volumes := strings.Fields(docker(ctx, "volume", "ls", "-q", "--filter", filter))
			if len(volumes) != 1 || volumes[0] != original.Published.Volume {
				t.Fatalf("old unit produced unexpected volumes: %v", volumes)
			}
			wrapperBefore, nativeBefore := mirror.count("0.157.0")
			bump := time.Now()
			reverifications := 0
			if count == 6 {
				mirror.metadataUnavailable.Store(true)
				defer mirror.metadataUnavailable.Store(false)
			}
			setLatestUnitCatalog(t, store, ctx, config, mirror.componentRelease("0.157.0"))
			if count == 6 {
				verifierNetworks := func() string {
					return docker(ctx, "container", "ls", "--filter", filter, "--filter", "name=-verify-", "--format", "{{.Networks}}")
				}
				finish = exerciseToolUnitSourceOutage(t, ctx, store, mirror, original, finish, runWorker, verifierNetworks)
				reverifications = 1
				bump = time.Now()
			}
			updated := awaitToolUnitProfiles(t, store, ctx, count, "0.157.0")
			if (count == 50 && updated.Generation != 2) || updated.Published.Volume == original.Published.Volume || !verifiedAllCodexUnitProbes(updated) {
				t.Fatalf("bumped unit does not have a single new generation verified by all five probes: generation %d, evidence %+v", updated.Generation, updated.Codex)
			}
			elapsed := time.Since(bump)
			finish()
			if count == 6 {
				assertLegacyAliasCleanup(newWorker(store))
				assertPublishedToolLaunch(t, ctx, base, labels, *original.Published, original.Published.Volume, "0.156.1")
				assertPublishedToolLaunch(t, ctx, base, labels, *original.Published, updated.Published.Volume, "")
			}
			bumpBytes, payload := assertPublishedToolLaunch(t, ctx, base, labels, *updated.Published, updated.Published.Volume, "0.157.0")
			// The profile count must leave the installed payload within 1 MiB
			// across independent installs. Exact counts come from requests and events.
			t.Logf("PANDBOX_TOOL_UNIT_PAYLOAD profiles=%d payload_bytes=%d", count, payload)
			if delta := payload - bumpPayload; bumpPayload != 0 && (delta < -payloadTolerance || delta > payloadTolerance) {
				t.Fatalf("bump volume payload differs by more than %d bytes: %d versus %d bytes", payloadTolerance, bumpPayload, payload)
			}
			bumpPayload = payload
			// Prove a fresh Worker sees the same completed units after reconnect.
			reopened := openToolWorkerStore(t, uri)
			defer reopened.Close(context.Background())
			if reloaded := awaitToolUnitProfiles(t, reopened, ctx, count, "0.157.0"); reloaded.Published.Volume != updated.Published.Volume {
				t.Fatal("published unit changed on reconnect")
			}
			wrapperAfter, nativeAfter := mirror.count("0.157.0")
			creates := createdContainers()
			finalVolumes := strings.Fields(docker(ctx, "volume", "ls", "-q", "--filter", filter))
			images := docker(ctx, "image", "ls", "-q", "--filter", filter)
			installs, verifies := strings.Count(creates, "-install-"), strings.Count(creates, "-verify-")
			if wrapperAfter-wrapperBefore != 1 || nativeAfter-nativeBefore != 1 || installs != 2 || verifies != 2+reverifications ||
				len(finalVolumes) != 2 || images != "" {
				t.Fatalf("expected a single physical install and verification per version: wrapper=%d native=%d installers=%d verifiers=%d volumes=%v images=%s", wrapperAfter-wrapperBefore, nativeAfter-nativeBefore, installs, verifies, finalVolumes, images)
			}
			t.Logf("PANDBOX_TOOL_UNIT_WORKER profiles=%d bump_wrapper_downloads=%d bump_native_downloads=%d installs_per_version=%d verifies_per_version=%d offline_reverifications=%d profile_images=0 bump_volumes=1 codex_probes_verified=5 bump_bytes=%d bump_payload_bytes=%d bump_ms=%d",
				count, wrapperAfter-wrapperBefore, nativeAfter-nativeBefore, installs/2, (verifies-reverifications)/2, reverifications, bumpBytes, payload, elapsed.Milliseconds())
			if count == 6 {
				t.Run("broken-executable-refused", func(t *testing.T) {
					setLatestUnitCatalog(t, store, ctx, config, mirror.componentRelease("0.158.0"))
					now := time.Now().UTC()
					broken := environment.Profile{ID: "broken-verification", Name: "Broken verification", OwnerID: "broken-owner",
						Revision: 1, CreatedAt: now, UpdatedAt: now, Definition: environment.Definition{Tools: []environment.ToolChoice{
							{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "0.158.0"}},
						}}}
					if err := store.CreateEnvironmentProfile(ctx, broken); err != nil {
						t.Fatal(err)
					}
					stop := runWorker(store)
					defer stop()
					assertBrokenToolUnitRejected(t, store, ctx, broken)
					assertBrokenToolVersionReplacedByEdit(t, store, ctx, config, broken, updated)
				})
			} else {
				assertToolUnitRetirementRemovesOwnedVolume(t, store, newWorker(store), docker, filter, original, updated)
				if got := docker(ctx, "container", "ls", "--all", "--filter", "name=^/buildx_buildkit_default$", "--format", "{{.ID}}"); got != "" {
					t.Fatalf("unexpected default BuildKit container on the Tools Engine: %s", got)
				}
				t.Log("PANDBOX_TOOL_UNIT_WORKER default_buildkit_containers=0")
				// This requeues the installed unit on a deliberately broken base.
				// Run it after the proven work, with no follower sharing its slot or deadline.
				t.Run("observer-permission-diagnostic", func(t *testing.T) {
					probe, stop := context.WithTimeout(t.Context(), 40*time.Second)
					defer stop()
					assertToolUnitProbePermissionDiagnostic(t, probe, store, newWorker(store), toolUnitFixtureDocker(t), labels, updated)
				})
			}
		})
	}
}

// All fifty profiles now refer to the bumped unit. Age the old row and let a
// fresh Worker discover it and clean up its actual Engine volume.
func assertToolUnitRetirementRemovesOwnedVolume(t *testing.T, store *Store, worker *tools.Worker,
	docker func(context.Context, ...string) string, filter string, old, current tools.ToolUnitJob) {
	t.Helper()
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
	if err := worker.MaintainArtifacts(ctx); err != nil {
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

func assertToolUnitProbePermissionDiagnostic(t *testing.T, ctx context.Context, store *Store, worker *tools.Worker,
	docker func(context.Context, ...string) string, labels map[string]string, job tools.ToolUnitJob) {
	t.Helper()
	const denied = "/opt/pandbox/runtime/codex-artifact-observer-probe-main.mjs"
	type imageConfig struct {
		Entrypoint, Cmd []string
		User            string
	}
	inspect := func(image string) imageConfig {
		var config imageConfig
		if err := json.Unmarshal([]byte(docker(ctx, "image", "inspect", "--format", "{{json .Config}}", image)), &config); err != nil {
			t.Fatalf("inspect observer fault image configuration: %v", err)
		}
		return config
	}
	cleanup := func(kind, id string) {
		clean, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		args := []string{kind, "rm"}
		if kind == "container" {
			args = append(args, "-fv")
		}
		if out, err := exec.CommandContext(clean, "docker", append(args, id)...).CombinedOutput(); err != nil {
			t.Logf("observer fault %s cleanup: %v: %s", kind, err, out)
		}
	}
	base := job.Verification.Base.ImageID
	baseConfig := inspect(base)
	if len(baseConfig.Entrypoint) != 0 || baseConfig.User != "sandbox" || len(baseConfig.Cmd) == 0 {
		t.Fatalf("unexpected sandbox base configuration: %+v", baseConfig)
	}
	cmd, err := json.Marshal(baseConfig.Cmd)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"create", "--pull=never", "--network", "none", "--user", "0:0"}
	for key, value := range labels {
		args = append(args, "--label", key+"="+value)
	}
	container := docker(ctx, append(args, base, "/bin/chmod", "000", denied)...)
	defer cleanup("container", container)
	docker(ctx, "start", "--attach", container)
	if got := docker(ctx, "container", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", container); got != "exited 0" {
		t.Fatalf("observer file mode change did not finish: %s", got)
	}
	fault := job.Verification.Base
	fault.ImageID = docker(ctx, "commit", "--change", "USER "+baseConfig.User, "--change", "CMD "+string(cmd), container)
	if err := fault.Validate(); err != nil || fault.ImageID == base {
		t.Fatalf("commit did not return exactly one new local image ID: %q", fault.ImageID)
	}
	defer cleanup("image", fault.ImageID)
	if config := inspect(fault.ImageID); config.User != baseConfig.User || !slices.Equal(config.Cmd, baseConfig.Cmd) || !slices.Equal(config.Entrypoint, baseConfig.Entrypoint) {
		t.Fatalf("observer fault changed the image's launch configuration: got %+v want %+v", config, baseConfig)
	}
	job.Verification.Base = fault
	if err := store.EnsureToolUnit(ctx, job, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	receiver, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{
		Address: receiver.LocalAddr().String(), Environment: "ci", Component: "tool_worker",
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	old := slog.Default()
	slog.SetDefault(logger)
	defer slog.SetDefault(old)
	var failure *tools.ClassifiedError
	if err := worker.BuildOne(ctx); !errors.As(err, &failure) || failure.Code != "unit_codex_probe_incomplete" {
		t.Fatalf("the real read-only unit verifier did not classify the denied observer: %v", err)
	}
	rows, err := store.ListToolUnits(ctx, []string{job.Key})
	current := rows[job.Key]
	if err != nil || current.Published == nil || !current.Published.SameToolGeneration(*job.Published) || current.Published.Verification != job.Published.Verification ||
		current.Status != tools.ArtifactQueued || current.Stage != "retry_wait" || current.LastFailure == nil || current.LastFailure.Code != "unit_codex_probe_incomplete" {
		t.Fatalf("expected the old verification and a classified retry, got %+v err=%v", current.LastFailure, err)
	}
	deadline := time.Now().Add(4 * time.Second)
	if phaseEnd, ok := ctx.Deadline(); ok && phaseEnd.Before(deadline) {
		deadline = phaseEnd
	}
	if err := receiver.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	for {
		var packet [gelf.ChunkSize + 1]byte
		n, _, err := receiver.ReadFrom(packet[:])
		if err != nil {
			t.Fatalf("read unit verifier GELF receipt: %v", err)
		}
		if bytes.HasPrefix(packet[:n], []byte{0x1e, 0x0f}) {
			continue // Only the single-datagram observer receipt can satisfy this check.
		}
		reader, err := gzip.NewReader(bytes.NewReader(packet[:n]))
		if err != nil {
			t.Fatal(err)
		}
		var event map[string]any
		err = json.NewDecoder(reader).Decode(&event)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		if event["_event"] != "capability_probe_completed" || event["_artifact_key"] != job.Key || event["_probe_role"] != "observer" {
			continue
		}
		if n > gelf.ChunkSize || event["_component"] != "tool_worker" || event["_error_code"] != "EACCES" || event["_syscall"] != "open" ||
			event["_euid"] != float64(1000) || event["_path"] != denied || event["_image_id"] != fault.ImageID ||
			event["_probe_stage"] != "tool-unit" || event["_capability_status"] != "probe_error" {
			t.Fatalf("unit verifier lost its classified permission evidence: %+v", event)
		}
		t.Logf("PANDBOX_GELF_UNIT_PROBE_RECEIPT role=observer syscall=open code=EACCES uid=1000 prior_verification=preserved wire_bytes=%d max_datagram=%d", n, gelf.ChunkSize)
		return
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
func assertBrokenToolVersionReplacedByEdit(t *testing.T, store *Store, ctx context.Context, config tools.ServiceConfig, broken environment.Profile, good tools.ToolUnitJob) {
	t.Helper()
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

func assertPublishedToolLaunch(t *testing.T, ctx context.Context, base string, labels map[string]string, unit artifact.ToolUnit, volume, version string) (int64, int64) {
	t.Helper()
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
  const du = spawnSync('/usr/bin/du', ['-s', '-B1', process.argv[2]], { encoding: 'utf8' });
  if (du.status !== 0) throw new Error('could not measure the mounted unit');
  const files = spawnSync('/usr/bin/find', [process.argv[2], '-type', 'f', '-printf', '%s\n'], { encoding: 'utf8' });
  if (files.status !== 0) throw new Error('could not measure the mounted unit payload');
  const payload = files.stdout.trim().split('\n').reduce((total, size) => total + Number(size), 0);
  console.log(child.stdout.trim());
  console.log(du.stdout.split('\t')[0] + ' ' + payload);
} catch (error) {
  if (!(error instanceof ToolMountRejected)) throw error;
  process.exitCode = error.exitCode;
}`
	args := append([]string{"run", "--rm", "--network=none", "--read-only", "--pull=never", "--user=0:0",
		"--tmpfs", "/run/pandbox:rw,nosuid,nodev,mode=0755", "--mount", "type=volume,source=" + volume + ",target=" + unit.Root() + ",readonly,volume-nocopy",
		"--entrypoint=/usr/local/bin/node"}, dockerRetentionLabels("--label", labels)...)
	command := exec.CommandContext(ctx, "docker", append(args, base, "--input-type=module", "-e", script, string(encoded), unit.Root())...)
	output, err := command.CombinedOutput()
	if version == "" {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 80 || len(output) != 0 {
			t.Fatalf("production initializer did not refuse the substituted generation before the user command: %v %s", err, output)
		}
		return 0, 0
	}
	observedVersion, measurements, _ := strings.Cut(strings.TrimSpace(string(output)), "\n")
	allocation, apparent, _ := strings.Cut(measurements, " ")
	bytes, allocationErr := strconv.ParseInt(allocation, 10, 64)
	payload, payloadErr := strconv.ParseInt(apparent, 10, 64)
	if err != nil || observedVersion != "codex-cli "+version || allocationErr != nil || payloadErr != nil || bytes <= 0 || payload <= 0 {
		t.Fatalf("production initializer did not launch the exact unit as UID 1000: %v %s", err, output)
	}
	return bytes, payload
}

func exerciseToolUnitSourceOutage(t *testing.T, ctx context.Context, store *Store, mirror *unitNPMMirror, original tools.ToolUnitJob, stopWorker func(), runWorker func(*Store) func(), verifierNetworks func() string) func() {
	t.Helper()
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

	stopWorker()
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
	worker := runWorker(store)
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
	var offline bool
	for deadline := at.Add(35 * time.Second); time.Now().Before(deadline) && ctx.Err() == nil; {
		if networks := verifierNetworks(); networks != "" {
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
				parked.NextAttempt == nil || !parked.NextAttempt.Equal(*pending.NextAttempt) || mirror.metadataFaults.Load() != faults {
				t.Fatalf("replacement retried the paused source before it was due: %+v, %v", parked, err)
			}
			mirror.metadataUnavailable.Store(false)
			expireUnitFixtureWait(t, ctx, store, pending)
			t.Logf("PANDBOX_TOOL_UNIT_OUTAGE short=2s reached=15m failed_http_requests=%d replacement_kept_due=true last_ready_preserved=true independent_profile_published=true offline_reverification_preserved_volume=true", faults)
			return worker
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the independent and pinned profiles could not publish while npm waited")
	return worker
}

func expireUnitFixtureWait(t *testing.T, ctx context.Context, store *Store, pending tools.ToolUnitJob) {
	t.Helper()
	result, err := store.toolUnits().UpdateOne(ctx, bson.M{"_id": pending.Key, "generation": pending.Generation, "next_attempt_at": pending.NextAttempt},
		bson.M{"$set": bson.M{"next_attempt_at": time.Now().UTC()}})
	if err != nil || result.MatchedCount != 1 {
		t.Fatalf("advance the exact source deadline: %v", err)
	}
}

func setLatestUnitCatalog(t *testing.T, store *Store, ctx context.Context, config tools.ServiceConfig, release tools.ComponentRelease) {
	t.Helper()
	key := config.ComponentKey("tools", "codex")
	records := []tools.ComponentRelease{release}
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
	for _, version := range []string{"0.156.1", "0.157.0"} {
		release := tools.ComponentRelease{Version: version, Backend: "npm:@openai/codex", SourceIdentity: "fixture:" + version}
		setLatestUnitCatalog(t, store, ctx, config, release)
		catalog := readCatalog(t, store, ctx, config.ComponentKey("tools", "codex"))
		got, _, err := tools.ResolveComponentSelector(catalog, environment.Selector{Kind: environment.SelectLatest}, time.Now())
		if err != nil || got != release {
			t.Fatalf("Latest=%+v, want %+v: %v", got, release, err)
		}
	}
}

func awaitToolUnitProfiles(t *testing.T, store *Store, ctx context.Context, count int, version string) tools.ToolUnitJob {
	t.Helper()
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
