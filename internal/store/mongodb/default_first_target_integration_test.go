//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/koltsovdev/pandbox/internal/tools/defaultpinstest"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// firstTargetRepository counts what Default's preparation asks of the store
// and keeps every frozen input it saves: a failed build discards the row's.
type firstTargetRepository struct {
	*Store
	passes          atomic.Int64
	defaultCatalogs atomic.Int64
	mu              sync.Mutex
	frozen          map[string][]byte
}

func (r *firstTargetRepository) SaveToolUnitInput(ctx context.Context, job tools.ToolUnitJob, input []byte, digest string, now time.Time) (bool, error) {
	applied, err := r.Store.SaveToolUnitInput(ctx, job, input, digest, now)
	if applied && err == nil {
		r.mu.Lock()
		if r.frozen == nil {
			r.frozen = map[string][]byte{}
		}
		r.frozen[job.Key] = input
		r.mu.Unlock()
	}
	return applied, err
}

func (r *firstTargetRepository) forgetFrozen() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = nil
}

// frozenFromBundle reports whether every key was frozen with exactly its
// shipped selection's bytes.
func (r *firstTargetRepository) frozenFromBundle(t *testing.T, pins tools.DefaultPins, rows map[string]tools.ToolUnitJob) bool {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, row := range rows {
		selection, ok := pins.ForInputs(row.Input)
		expected, err := json.Marshal(selection.Frozen)
		if !ok || err != nil || string(r.frozen[key]) != string(expected) {
			return false
		}
	}
	return len(rows) == len(environment.DefaultDefinition().Tools)
}

func (r *firstTargetRepository) ListDesiredEnvironmentProfiles(ctx context.Context) ([]environment.Profile, error) {
	r.passes.Add(1)
	return r.Store.ListDesiredEnvironmentProfiles(ctx)
}

func (r *firstTargetRepository) RequestComponentCatalog(ctx context.Context, key tools.ComponentCatalogKey, request tools.CatalogRequest, now time.Time) (tools.ComponentCatalog, error) {
	for _, choice := range environment.DefaultDefinition().Tools {
		if key.Kind == "tools" && key.ID == choice.ID {
			r.defaultCatalogs.Add(1)
		}
	}
	return r.Store.RequestComponentCatalog(ctx, key, request, now)
}

// countingMise refuses live discovery and counts unexpected lock requests.
type countingMise struct {
	locks atomic.Int64
}

func (*countingMise) Registry(context.Context) ([]tools.MiseRegistryEntry, error) {
	return nil, errors.New("no registry in this test")
}

func (*countingMise) Versions(context.Context, tools.MiseRegistryEntry) (tools.MiseVersionSnapshot, error) {
	return tools.MiseVersionSnapshot{}, errors.New("no versions in this test")
}

func (m *countingMise) FreezeInput(context.Context, []environment.Tool, string) (tools.MiseFrozenInput, error) {
	m.locks.Add(1)
	return tools.MiseFrozenInput{}, errors.New("no live lock in this test")
}

// fixtureUnitBuilder inspects one base image of platform and builds nothing.
func fixtureUnitBuilder(t *testing.T, platform string) (artifact.LocalImage, tools.BuildxBuilder) {
	t.Helper()
	arch := strings.TrimPrefix(platform, "linux/")
	base := artifact.LocalImage{EngineID: "fixture", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: platform}
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, fmt.Appendf(nil, `#!/bin/sh
case "$*" in
  'info --format {{json .}}') echo '{"ID":"fixture","OSType":"linux","Architecture":"%s","NCPU":1,"CgroupVersion":"2"}' ;;
  'image inspect --format {{json .}} %s') echo '{"Id":"%s","Os":"linux","Architecture":"%s"}' ;;
  'image inspect --format {{json .Config.Labels}} %s') echo '{"io.pandbox.tool-unit.abi":"fixture-abi","io.pandbox.runtime.contract":"fixture-runtime"}' ;;
  *) exit 1 ;;
esac
`, arch, base.ImageID, base.ImageID, arch, base.ImageID), 0o700); err != nil {
		t.Fatal(err)
	}
	return base, tools.BuildxBuilder{DockerBinary: docker, EngineID: base.EngineID}
}

// workerEvents captures the Worker's log for the rest of the test.
type workerEvents struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (e *workerEvents) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.buf.Write(p)
}

func (e *workerEvents) count(event string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return bytes.Count(e.buf.Bytes(), []byte("event="+event+" "))
}

func captureWorkerEvents(t *testing.T) *workerEvents {
	t.Helper()
	events := &workerEvents{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(events, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return events
}

// countedPins counts the Worker's visits to a pins loader.
func countedPins(pins func() (tools.DefaultPins, error)) (func() (tools.DefaultPins, error), *atomic.Int64) {
	visits := &atomic.Int64{}
	return func() (tools.DefaultPins, error) { visits.Add(1); return pins() }, visits
}

// firstTargetFixture drives real Worker passes over one store for Default.
type firstTargetFixture struct {
	t          *testing.T
	ctx        context.Context
	store      *Store
	repository *firstTargetRepository
	mise       *countingMise
	base       artifact.LocalImage
	builder    tools.BuildxBuilder
	files      fstest.MapFS
}

func newFirstTargetFixture(t *testing.T) *firstTargetFixture {
	t.Helper()
	return newFirstTargetFixtureOn(t, "linux/amd64")
}

func newFirstTargetFixtureOn(t *testing.T, platform string) *firstTargetFixture {
	t.Helper()
	store, ctx, _ := catalogIntegrationStore(t)
	base, builder := fixtureUnitBuilder(t, platform)
	files, err := defaultpinstest.Files(tools.WorkspaceInstallerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	return &firstTargetFixture{t: t, ctx: ctx, store: store, repository: &firstTargetRepository{Store: store}, mise: &countingMise{},
		base: base, builder: builder, files: files}
}

func (f *firstTargetFixture) pins() (tools.DefaultPins, error) { return tools.LoadDefaultPins(f.files) }

// run lets a Worker with these pins work until the condition holds.
func (f *firstTargetFixture) run(pins func() (tools.DefaultPins, error), until func() bool) {
	f.t.Helper()
	worker, err := tools.NewWorker(f.repository, nil, f.builder, tools.WorkerConfig{
		Service:     tools.ServiceConfig{BaseImage: f.base.ImageID, Platform: f.base.Platform, DefaultPins: pins},
		UnitVolumes: true, PollEvery: 50 * time.Millisecond, Mise: f.mise})
	if err != nil {
		f.t.Fatal(err)
	}
	workerCtx, stop := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = worker.Run(workerCtx) }()
	// A stopped Worker's heartbeat ages, so the next one takes ownership.
	finish := sync.OnceFunc(func() {
		stop()
		<-done
		if _, err := f.store.database.Collection(ToolWorkerStateCollection).UpdateOne(f.ctx, bson.M{"_id": tools.WorkerStateID},
			bson.M{"$set": bson.M{"heartbeat_at": time.Unix(0, 0)}}); err != nil {
			f.t.Error(err)
		}
	})
	defer finish()
	for deadline := time.Now().Add(20 * time.Second); !until(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatal("the Worker did not reach the expected state")
		}
	}
}

func (f *firstTargetFixture) project(profile environment.Profile, pins func() (tools.DefaultPins, error)) environment.Profile {
	f.t.Helper()
	view, err := f.store.ProjectEnvironmentProfiles(f.ctx, []environment.Profile{profile}, tools.ServiceConfig{DefaultPins: pins}, time.Now())
	if err != nil || len(view) != 1 {
		f.t.Fatalf("projection: %+v %v", view, err)
	}
	return view[0]
}

func (f *firstTargetFixture) stored() environment.Profile {
	f.t.Helper()
	profile, err := f.store.EnvironmentProfile(f.ctx, "", environment.DefaultProfileID)
	if err != nil {
		f.t.Fatal(err)
	}
	return profile
}

// A broken bundle fails Default visibly and writes nothing; the same data
// then prepares from valid bytes with no Retry and no version lookup.
func TestBrokenDefaultPinsFailVisiblyThenTheFirstTargetProceeds(t *testing.T) {
	f := newFirstTargetFixture(t)
	store, ctx, base, repository, mise := f.store, f.ctx, f.base, f.repository, f.mise
	broken := fstest.MapFS{}
	for name, file := range f.files {
		broken[name] = file
	}
	other := defaultpinstest.Selections[3]
	other.Version = "1.79.0"
	broken["linux-arm64/gitlab-cli/mise.lock"] = &fstest.MapFile{Data: defaultpinstest.LockFiles(other, "linux/arm64")["mise.lock"]}
	brokenPins := func() (tools.DefaultPins, error) { return tools.LoadDefaultPins(broken) }
	validPins := f.pins
	const reason = "This Pandbox build cannot prepare Default: the lock files of the GitLab CLI pin for linux/arm64 (defaultpins/linux-arm64/gitlab-cli) do not belong to it: mise.lock holds another tool or version. Install another Pandbox release."
	run, project, stored := f.run, f.project, f.stored

	// Real Worker passes with the broken bundle: the profile loop has reached
	// Default and skipped it, and the Worker kept reading the pins after that.
	// The zero below counts Default's own catalog requests. countingMise has
	// no registry; in production a successful registry refresh also asks for
	// the codex, gitlab-cli and github-cli catalogs, and Default needs none of
	// that lookup to succeed.
	events := captureWorkerEvents(t)
	workerPins, visits := countedPins(brokenPins)
	run(workerPins, func() bool {
		return events.count("default_pins_invalid") == 1 && visits.Load() >= 12
	})
	before := stored()
	units, err := store.toolUnits().CountDocuments(ctx, bson.M{})
	if err != nil || before.UnitDesired != nil || before.UnitReady != nil || units != 0 || mise.locks.Load() != 0 || repository.defaultCatalogs.Load() != 0 {
		t.Fatalf("a broken bundle wrote or looked up: target=%v units=%d locks=%d Default catalog requests=%d err=%v",
			before.UnitDesired != nil, units, mise.locks.Load(), repository.defaultCatalogs.Load(), err)
	}
	failed := project(before, brokenPins)
	p, admission := failed.Preparation, failed.Admission
	if failed.Status != "failed" || failed.Failure != reason || p == nil || p.State != "failed" || p.ReasonCode != tools.DefaultPinsInvalid ||
		p.Reason != reason || p.CanRetry || admission == nil || admission.ReasonCode != tools.DefaultPinsInvalid {
		t.Fatalf("broken bundle projection = status %q failure %q preparation %+v admission %+v", failed.Status, failed.Failure, p, admission)
	}
	sessions, err := session.NewService(store, profileAdmissionRuntime{}, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetEnvironmentProfiles(store, func(ctx context.Context, rows []environment.Profile, now time.Time) ([]environment.Profile, error) {
		return store.ProjectEnvironmentProfiles(ctx, rows, tools.ServiceConfig{DefaultPins: brokenPins}, now)
	})
	_, createErr := sessions.Create(ctx, session.CreateRequest{OwnerID: "fixture-owner", ProfileID: before.ID, ProfileRevision: before.Revision, IdempotencyKey: "broken-default-pins"})
	_, readErr := store.SessionByIdempotencyKey(ctx, "broken-default-pins")
	var preparation *session.EnvironmentPreparationError
	if !errors.As(createErr, &preparation) || preparation.Profile.Status != "failed" || preparation.Profile.Failure != reason ||
		createErr.Error() != "environment profile preparation failed: "+reason || !errors.Is(readErr, session.ErrNotFound) {
		t.Fatalf("Create = %v (%+v), intent read %v", createErr, preparation, readErr)
	}

	// A stored release is outside the rule even when this view drops it.
	unusable := before
	unusable.UnitReady = &environment.Resolution{Platform: base.Platform, LocalImage: base, Composition: &environment.ToolComposition{
		Definition: before.Definition.PublicationDefinition(), Keys: []string{"missing-unit"}}}
	if view := project(unusable, brokenPins); view.Preparation != nil && view.Preparation.ReasonCode == tools.DefaultPinsInvalid {
		t.Fatalf("an installation with a stored release was shown as a broken first install: %+v", view.Preparation)
	}

	// Valid bytes against the same data: the untouched first target proceeds.
	pins, err := validPins()
	if err != nil {
		t.Fatal(err)
	}
	run(validPins, func() bool {
		profile := stored()
		if profile.UnitDesired == nil || !pins.ShippedTarget(*profile.UnitDesired) {
			return false
		}
		rows, err := store.ListToolUnits(ctx, profile.UnitDesired.Composition.Keys)
		return err == nil && repository.frozenFromBundle(t, pins, rows)
	})
	after := stored()
	if mise.locks.Load() != 0 || repository.defaultCatalogs.Load() != 0 || after.RetryRequested || after.UnitReady != nil {
		t.Fatalf("the first target needed a lookup or a Retry: locks=%d Default catalog requests=%d retry=%v",
			mise.locks.Load(), repository.defaultCatalogs.Load(), after.RetryRequested)
	}
	if view := project(after, validPins); view.Preparation == nil || view.Preparation.ReasonCode == tools.DefaultPinsInvalid || view.Status == "failed" {
		t.Fatalf("valid bytes still project the broken bundle: %q %+v", view.Status, view.Preparation)
	}
	// The queue names the profile that waits for each of its units.
	queue, err := store.PreparationStatus(ctx)
	if err != nil || queue.Queue == nil || len(queue.Queue.Items) == 0 {
		t.Fatalf("no queue of the first target: %+v, %v", queue, err)
	}
	for _, item := range queue.Queue.Items {
		if !slices.Equal(item.ProfileIDs, []string{after.ID}) {
			t.Fatalf("%s %s waits for %q", item.Component, item.State, item.ProfileIDs)
		}
	}
}

// A stored shipped target whose units are not frozen yet is not locked live
// on a build whose pins are broken; valid bytes later freeze it without a
// Retry.
func TestStoredShippedTargetIsNotLockedLiveOnABrokenBuild(t *testing.T) {
	f := newFirstTargetFixture(t)
	var keys []string
	f.run(f.pins, func() bool {
		target := f.stored().UnitDesired
		if target == nil {
			return false
		}
		units, err := f.store.toolUnits().CountDocuments(f.ctx, bson.M{"_id": bson.M{"$in": target.Composition.Keys}})
		keys = target.Composition.Keys
		return err == nil && units == int64(len(environment.DefaultDefinition().Tools))
	})
	// The state a stop before the freeze leaves: the target and its queued rows.
	if _, err := f.store.toolUnits().UpdateMany(f.ctx, bson.M{"_id": bson.M{"$in": keys}}, bson.M{
		"$set":   bson.M{"status": tools.ArtifactQueued, "stage": tools.UnitFreeze},
		"$unset": bson.M{"frozen": "", "frozen_digest": "", "attempt": "", "claimant": "", "lease_until": "", "next_attempt_at": "", "last_failure": ""}}); err != nil {
		t.Fatal(err)
	}
	rows := func() map[string]tools.ToolUnitJob {
		t.Helper()
		units, err := f.store.ListToolUnits(f.ctx, keys)
		if err != nil || len(units) != len(environment.DefaultDefinition().Tools) {
			t.Fatalf("read units: %d %v", len(units), err)
		}
		return units
	}
	f.repository.forgetFrozen()
	before, target, locks := rows(), f.stored().UnitDesired, f.mise.locks.Load()

	broken := fstest.MapFS{}
	for name, file := range f.files {
		broken[name] = file
	}
	delete(broken, "linux-amd64/codex/mise.lock")
	events := captureWorkerEvents(t)
	workerPins, visits := countedPins(func() (tools.DefaultPins, error) { return tools.LoadDefaultPins(broken) })
	f.run(workerPins, func() bool { return events.count("default_pins_invalid") == 1 && visits.Load() >= 12 })
	for key, row := range rows() {
		if row.Generation != before[key].Generation || len(row.Frozen) != 0 || row.Status != tools.ArtifactQueued {
			t.Fatalf("%s changed on a broken build: generation %d -> %d, frozen %d bytes, status %s",
				row.Input.Tool, before[key].Generation, row.Generation, len(row.Frozen), row.Status)
		}
	}
	if f.mise.locks.Load() != locks || f.stored().UnitDesired.EnvironmentFingerprint != target.EnvironmentFingerprint {
		t.Fatalf("a broken build locked live or replaced the target: locks %d -> %d", locks, f.mise.locks.Load())
	}
	if p := f.project(f.stored(), workerPins).Preparation; p == nil || p.ReasonCode != tools.DefaultPinsInvalid || p.CanRetry {
		t.Fatalf("the stored shipped target hid the broken build: %+v", p)
	}

	pins, err := f.pins()
	if err != nil {
		t.Fatal(err)
	}
	f.run(f.pins, func() bool { return f.repository.frozenFromBundle(t, pins, rows()) })
	if after := f.stored(); f.mise.locks.Load() != locks || after.RetryRequested || after.UnitDesired.EnvironmentFingerprint != target.EnvironmentFingerprint {
		t.Fatalf("valid bytes needed a live lock or a Retry: locks %d -> %d, retry %v", locks, f.mise.locks.Load(), after.RetryRequested)
	}
}

// The bundle shipped in this build prepares the first target on both
// platforms: every unit is frozen from its bytes and no mise lock runs.
func TestShippedBundleFreezesTheFirstTargetOnBothPlatforms(t *testing.T) {
	pins, err := tools.ShippedDefaultPins()
	if err != nil {
		t.Fatal(err)
	}
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		t.Run(platform, func(t *testing.T) {
			f := newFirstTargetFixtureOn(t, platform)
			f.run(nil, func() bool {
				target := f.stored().UnitDesired
				if target == nil || !pins.ShippedTarget(*target) || target.Platform != platform {
					return false
				}
				rows, err := f.store.ListToolUnits(f.ctx, target.Composition.Keys)
				return err == nil && f.repository.frozenFromBundle(t, pins, rows)
			})
			if f.mise.locks.Load() != 0 || f.repository.defaultCatalogs.Load() != 0 {
				t.Fatalf("the shipped bundle needed a lookup: locks %d, Default catalog requests %d", f.mise.locks.Load(), f.repository.defaultCatalogs.Load())
			}
		})
	}
}
