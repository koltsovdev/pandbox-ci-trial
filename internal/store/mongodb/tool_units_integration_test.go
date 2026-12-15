//go:build integration

package mongodb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

func TestWorkerCompletesReconcileForTheShippedDefault(t *testing.T) {
	for _, scenario := range []string{"current", "stale verifier", "expired publication"} {
		t.Run(scenario, func(t *testing.T) { checkShippedDefaultReconcile(t, scenario) })
	}
}

func checkShippedDefaultReconcile(t *testing.T, scenario string) {
	t.Helper()
	store, ctx, _ := catalogIntegrationStore(t)
	profile, err := store.EnvironmentProfile(ctx, "", environment.DefaultProfileID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(profile.Definition.Tools, environment.DefaultDefinition().Tools) {
		t.Fatalf("expected the shipped Default, got %+v", profile.Definition.Tools)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	base := artifact.LocalImage{EngineID: "fixture", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, fmt.Appendf(nil, `#!/bin/sh
case "$*" in
  'info --format {{json .}}') echo '{"ID":"fixture","OSType":"linux","Architecture":"amd64","NCPU":1,"CgroupVersion":"2"}' ;;
  'image inspect --format {{json .}} %s') echo '{"Id":"%s","Os":"linux","Architecture":"amd64"}' ;;
  'image inspect --format {{json .Config.Labels}} %s') echo '{"io.pandbox.tool-unit.abi":"fixture-abi","io.pandbox.runtime.contract":"fixture-runtime"}' ;;
  *) exit 1 ;;
esac
`, base.ImageID, base.ImageID, base.ImageID), 0o700); err != nil {
		t.Fatal(err)
	}
	builder := tools.BuildxBuilder{DockerBinary: docker, EngineID: base.EngineID}
	verification, err := builder.ToolUnitFixtureVerification(ctx, base.ImageID)
	if err != nil {
		t.Fatal(err)
	}
	if scenario == "stale verifier" {
		verification.Policy = "previous-policy"
	}
	composition := environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(), Verification: verification}
	release := environment.Resolution{Composition: &composition, Platform: base.Platform, LocalImage: base, WorkspaceImage: base.ImageID,
		ResolvedAt: now, ValidUntil: now.Add(time.Hour)}
	if scenario == "expired publication" {
		release.ResolvedAt, release.ValidUntil = now.Add(-time.Hour), now.Add(-time.Minute)
	}
	for _, choice := range profile.Definition.Tools {
		input := artifact.ToolInputs{Tool: choice.ID, Version: "1.0.0", Backend: "fixture:" + choice.ID, Platform: base.Platform}
		key, digest := input.QueueKey(), strings.Repeat("c", 64)
		install := input.InstalledKey(digest)
		unit := artifact.ToolUnit{QueueKey: key, InstallKey: install, AttemptID: "fixture-" + choice.ID,
			EngineID: base.EngineID, Volume: "pandbox-reconcile-" + choice.ID, ManifestSHA256: strings.Repeat("b", 64),
			Verification: verification.Key(install), Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{choice.ID}}}
		job := tools.ToolUnitJob{Key: key, Input: input, Verification: verification, FrozenDigest: digest, Published: &unit,
			Status: tools.ArtifactReady, Stage: "verified", CreatedAt: now, UpdatedAt: now}
		if _, err := store.toolUnits().InsertOne(ctx, job); err != nil {
			t.Fatal(err)
		}
		composition.Keys = append(composition.Keys, key)
		composition.Units = append(composition.Units, unit)
		release.Tools = append(release.Tools, environment.Tool{ID: choice.ID, Version: input.Version})
	}
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
	if err != nil {
		t.Fatal(err)
	}
	target := release
	pending := composition
	pending.Units = nil
	target.Composition = &pending
	applied, err := store.SetToolCompositionDesired(ctx, profile, target, release.ResolvedAt)
	if err != nil || !applied {
		t.Fatalf("write shipped Default's target: applied=%t err=%v", applied, err)
	}
	optional := environment.Profile{ID: "unresolved-optional", OwnerID: "fixture-owner", Name: "Unresolved", Revision: 1,
		Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "node", Selector: environment.Selector{Kind: environment.SelectLatest}}}},
		CreatedAt:  now, UpdatedAt: now}
	if err := store.CreateEnvironmentProfile(ctx, optional); err != nil {
		t.Fatal(err)
	}
	revision, err := store.RequestToolsReconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	applied, err = store.PublishToolComposition(ctx, profile, release, release.ResolvedAt)
	if err != nil || !applied {
		t.Fatalf("publish verified Default: applied=%t err=%v", applied, err)
	}
	if scenario == "expired publication" {
		profile, err = store.EnvironmentProfile(ctx, "", profile.ID)
		if err != nil {
			t.Fatal(err)
		}
		target.ResolvedAt, target.ValidUntil = now, now.Add(time.Hour)
		applied, err = store.SetToolCompositionDesired(ctx, profile, target, now)
		if err != nil || !applied {
			t.Fatalf("refresh the same Default target: applied=%t err=%v", applied, err)
		}
	}
	worker, err := tools.NewWorker(store, nil, builder,
		tools.WorkerConfig{Service: tools.ServiceConfig{BaseImage: base.ImageID, Platform: base.Platform},
			UnitVolumes: true, PollEvery: 50 * time.Millisecond, Mise: tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: "false"}}})
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = worker.Run(workerCtx) }()
	finish := sync.OnceFunc(func() { stop(); <-done })
	defer finish()
	deadline := time.Now().Add(5 * time.Second)
	var firstHeartbeat time.Time
	for {
		state, err := store.WorkerState(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if state.CompletedRevision >= revision {
			if scenario != "current" {
				t.Fatalf("%s completed reconcile revision %d", scenario, revision)
			}
			if len(state.TargetBuildKeys) != 0 {
				t.Fatalf("unit keys escaped the Default profile into the legacy worker row: %v", state.TargetBuildKeys)
			}
			break
		}
		if firstHeartbeat.IsZero() && !state.HeartbeatAt.Before(now) {
			firstHeartbeat = time.Now()
		}
		if scenario != "current" && !firstHeartbeat.IsZero() && time.Since(firstHeartbeat) >= time.Second {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("published Default did not complete reconcile revision %d (completed %d)", revision, state.CompletedRevision)
		}
		time.Sleep(25 * time.Millisecond)
	}
	finish()
	if _, err := store.RequestToolsReconcile(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := store.WorkerState(ctx)
	if err != nil || len(state.Targets) != len(environment.DefaultDefinition().Tools) || len(state.TargetBuildKeys) != 0 {
		t.Fatalf("expected one projected target per Default tool and no legacy image keys, got %+v, err=%v", state, err)
	}
}

func TestReadyMountedCodexUsesPublishedGenerationAndVerdict(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	definition := environment.DefaultDefinition()
	input := artifact.ToolInputs{Tool: "codex", Version: "0.157.0", Backend: "npm:@openai/codex", Platform: "linux/amd64"}
	key := input.QueueKey()
	base := artifact.LocalImage{EngineID: "fixture", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: input.Platform}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime-v1", Policy: "verifier-v1"}
	lock := strings.Repeat("c", 64)
	installKey := input.InstalledKey(lock)
	installed := artifact.ToolUnit{QueueKey: key, InstallKey: installKey, AttemptID: "previous-installation", EngineID: base.EngineID,
		Volume: "pandbox-fixture-codex", ManifestSHA256: strings.Repeat("b", 64), Verification: verification.Key(installKey),
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"codex"}}}
	job := tools.ToolUnitJob{Key: key, Input: input, Verification: verification, FrozenDigest: lock, Published: &installed,
		Status: tools.ArtifactReady, Stage: "verified", CreatedAt: now, UpdatedAt: now}
	saveJob := func() {
		t.Helper()
		if _, err := store.toolUnits().ReplaceOne(ctx, bson.M{"_id": key}, job, options.Replace().SetUpsert(true)); err != nil {
			t.Fatal(err)
		}
	}
	updateProfile := func(fields bson.M) {
		t.Helper()
		result, err := store.profileCollection().UpdateByID(ctx, environment.DefaultProfileID, bson.M{"$set": fields})
		if err != nil || result.MatchedCount != 1 {
			t.Fatalf("update Default fixture: %v", err)
		}
	}
	release := func(verification artifact.ToolUnitVerification, units ...artifact.ToolUnit) environment.Resolution {
		t.Helper()
		base := verification.Base
		result := environment.Resolution{LocalImage: base, Platform: base.Platform, WorkspaceImage: base.ImageID,
			Tools: []environment.Tool{{ID: "codex", Version: input.Version}},
			Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(),
				Verification: verification, Keys: []string{key}, Units: units}}
		var err error
		if result.WorkspaceBuildKey, result.EnvironmentFingerprint, err = result.Identity(); err != nil {
			t.Fatal(err)
		}
		return result
	}
	assertSelection := func(wantBase artifact.LocalImage, want *artifact.ToolUnit) {
		t.Helper()
		gotBase, got, err := store.ReadyMountedCodex(ctx)
		if err != nil || gotBase != wantBase || (got == nil) != (want == nil) {
			t.Fatalf("Codex selection: base=%+v unit=%+v error=%v", gotBase, got, err)
		}
		if want != nil && (!want.SameToolGeneration(*got) || want.Verification != got.Verification || want.CodexAuthOwner != got.CodexAuthOwner) {
			t.Fatalf("Codex selection changed its frozen identity or verdict: got %+v, want %+v", got, want)
		}
	}

	assertSelection(artifact.LocalImage{}, nil)
	saveJob()
	updateProfile(bson.M{"unit_desired": release(verification)})
	assertSelection(artifact.LocalImage{}, nil)
	updateProfile(bson.M{"unit_ready": release(verification, installed)})
	assertSelection(base, &installed)

	job.Verification.Base.ImageID = "sha256:" + strings.Repeat("d", 64)
	job.Verification.Policy = "verifier-v2"
	rechecked := installed
	rechecked.Verification = job.Verification.Key(installKey)
	rechecked.CodexAuthOwner = true
	job.Published = &rechecked
	saveJob()
	updateProfile(bson.M{"unit_desired": release(job.Verification)})
	assertSelection(base, &installed)

	rechecked.AttemptID, rechecked.Volume = "replacement-installation", "pandbox-fixture-codex-replacement"
	saveJob()
	assertSelection(artifact.LocalImage{}, nil)
	updateProfile(bson.M{"unit_ready": release(job.Verification, rechecked)})
	assertSelection(job.Verification.Base, &rechecked)
}

func TestToolUnitSourceWaitSurvivesWorkerReconnect(t *testing.T) {
	store, ctx, uri := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	newJob := func(name, source string) tools.ToolUnitJob {
		inputs := artifact.ToolInputs{Tool: name, Version: "1.0.0", Backend: "npm:" + name, Platform: "linux/amd64", BaseABI: "fixture-abi", Recipe: "fixture-recipe"}
		return tools.ToolUnitJob{Key: inputs.QueueKey(), Input: inputs, Source: source,
			Verification: artifact.ToolUnitVerification{Base: artifact.LocalImage{EngineID: "fixture", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: inputs.Platform}, Runtime: "fixture-runtime", Policy: "fixture-probe"}}
	}
	outage, sibling, unrelated := newJob("affected", "npm"), newJob("same-source", "npm"), newJob("unrelated", "GitHub releases")
	demand := make(map[string]environment.PreparationOrder, 3)
	for i, job := range []tools.ToolUnitJob{outage, sibling, unrelated} {
		at := now.Add(time.Duration(i) * time.Millisecond)
		if err := store.EnsureToolUnit(ctx, job, at); err != nil {
			t.Fatal(err)
		}
		demand[job.Key] = environment.PreparationOrder{ID: job.Key, RequestedAt: at}
	}
	claim := func(store *Store, worker, want string, at time.Time) tools.ToolUnitJob {
		t.Helper()
		job, ok, err := store.ClaimToolUnit(ctx, demand, tools.UnitFreeze, worker, at, time.Minute)
		if err != nil || !ok || job.Key != want {
			t.Fatalf("claim for %s selected %s, want %s: %t, %v", worker, job.Key, want, ok, err)
		}
		return job
	}
	failed := claim(store, "first-worker", outage.Key, now)
	failure := tools.Failure{Class: tools.FailureInfrastructure, Code: "unit_source_unavailable", Source: outage.Source, Message: "The tool source is unavailable.", RetryAfter: 80 * time.Minute}
	if ok, err := store.FailToolUnit(ctx, failed, failure, true, now); err != nil || !ok {
		t.Fatalf("persist source wait: %t, %v", ok, err)
	}
	restarted, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close(context.Background())
	during := now.Add(time.Minute)
	waits, err := restarted.toolUnitSourceWaits(ctx, []string{outage.Source, unrelated.Source}, during)
	if err != nil || !waits[outage.Source].Due.Equal(now.Add(time.Hour)) || !waits[unrelated.Source].Due.IsZero() {
		t.Fatalf("source wait was not scoped and capped after reconnect: %+v, %v", waits, err)
	}
	rows, err := restarted.ListToolUnits(ctx, []string{outage.Key, sibling.Key, unrelated.Key})
	if err != nil {
		t.Fatal(err)
	}
	profile := environment.Profile{ID: "sibling", Revision: 1, UnitDesired: &environment.Resolution{EnvironmentFingerprint: "sibling-target",
		Composition: &environment.ToolComposition{Keys: []string{sibling.Key}, Verification: sibling.Verification}}}
	status := tools.ProjectToolComposition(profile, rows, waits, tools.WorkerState{HeartbeatAt: during}, tools.ServiceConfig{}, during).Preparation
	if status.State != "retry_wait" || status.Source != outage.Source || status.NextAttemptAt == nil || !status.NextAttemptAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("the dependent profile hid its shared source wait: %+v", status)
	}
	other := claim(restarted, "second-worker", unrelated.Key, during)
	if _, exists, err := restarted.ClaimToolUnit(ctx, demand, tools.UnitFreeze, "second-worker", during, time.Minute); err != nil || exists {
		t.Fatalf("a paused sibling escaped the source wait: %t, %v", exists, err)
	}
	if ok, err := restarted.SaveToolUnitInput(ctx, other, []byte(`{}`), strings.Repeat("a", 64), during); err != nil || !ok {
		t.Fatalf("independent work did not proceed: %t, %v", ok, err)
	}
	resumed := claim(restarted, "second-worker", outage.Key, now.Add(time.Hour))
	if resumed.Generation != failed.Generation+1 || resumed.Failures != failed.Failures+1 || resumed.Key != failed.Key {
		t.Fatalf("retry replaced the unit or lost its accumulated failure: %+v", resumed)
	}
	if ok, err := restarted.SaveToolUnitInput(ctx, resumed, []byte(`{}`), strings.Repeat("a", 64), now.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("resumed source could not freeze the same unit: %t, %v", ok, err)
	}
	claim(restarted, "second-worker", sibling.Key, now.Add(time.Hour))
}

func TestInterruptedToolUnitKeepsTheOnlySlotUntilDiscarded(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	const oldWorker, replacement = "old-unit-worker", "replacement-unit-worker"
	input := artifact.ToolInputs{Tool: "codex", Backend: "npm:@openai/codex", Version: "0.157.0", Platform: "linux/amd64", Recipe: "fixture-recipe", BaseABI: "fixture-abi"}
	want := tools.ToolUnitJob{Key: input.QueueKey(), Input: input, Source: "npm"}
	if err := store.EnsureToolUnit(ctx, want, now); err != nil {
		t.Fatal(err)
	}
	demand := map[string]environment.PreparationOrder{want.Key: {ID: want.Key, RequestedAt: now}}
	freeze, ok, err := store.ClaimToolUnit(ctx, demand, tools.UnitFreeze, oldWorker, now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim frozen input: %t %v", ok, err)
	}
	if ok, err := store.SaveToolUnitInput(ctx, freeze, []byte(`{}`), strings.Repeat("a", 64), now); err != nil || !ok {
		t.Fatalf("persist frozen input: %t %v", ok, err)
	}
	if err := store.TouchWorkerHeartbeat(ctx, oldWorker, strings.Repeat("a", 64), now); err != nil {
		t.Fatal(err)
	}
	slot, ok, err := store.AcquirePreparationSlot(ctx, oldWorker, time.Minute)
	if err != nil || !ok {
		t.Fatalf("reserve preparation slot: %t %v", ok, err)
	}
	build, ok, err := store.ClaimToolUnit(ctx, demand, tools.UnitBuild, oldWorker, now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim unit build: %t %v", ok, err)
	}
	slot.Kind, slot.Stage, slot.BuildKey, slot.Generation = "unit", tools.UnitBuild, build.Key, build.Generation
	if err := store.UpdatePreparationSlot(ctx, slot); err != nil {
		t.Fatal(err)
	}
	attempt := tools.ToolUnitAttempt{ID: strings.Repeat("d", 64), EngineID: "fixture", InstallKey: input.InstalledKey(build.FrozenDigest), Volume: "pandbox-fixture-old-attempt"}
	if ok, err := store.SaveToolUnitAttempt(ctx, build, attempt, now); err != nil || !ok {
		t.Fatalf("record physical attempt: %t %v", ok, err)
	}
	if _, acquired, err := store.AcquirePreparationSlot(ctx, "other", time.Minute); err != nil || acquired {
		t.Fatalf("another Worker took an active slot: %t %v", acquired, err)
	}
	if err := store.TouchWorkerHeartbeat(ctx, oldWorker, strings.Repeat("a", 64), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchWorkerHeartbeat(ctx, replacement, strings.Repeat("b", 64), now); err != nil {
		t.Fatal(err)
	}
	recovery, acquired, err := store.AcquirePreparationSlot(ctx, replacement, time.Minute)
	if err != nil || !acquired || !recovery.Recovery || recovery.Kind != "unit" || recovery.BuildKey != want.Key ||
		!time.Now().Before(slot.LeaseUntil) || !time.Now().Before(*build.LeaseUntil) {
		t.Fatalf("the replacement did not pick up the exact live installer: %+v %t %v", recovery, acquired, err)
	}
	recovered, ok, err := store.ClaimInterruptedToolUnit(ctx, recovery, replacement, now, time.Minute)
	if err != nil || !ok || recovered.Generation != build.Generation+1 || recovered.Attempt == nil || *recovered.Attempt != attempt {
		t.Fatalf("claim for interrupted attempt did not retain its identity: %+v, %t, %v", recovered, ok, err)
	}
	if persisted, err := store.SaveToolUnitAttempt(ctx, build, attempt, now); err != nil || persisted {
		t.Fatalf("previous generation could change the recovered attempt: %t %v", persisted, err)
	}
	recovery.Generation = recovered.Generation
	if err := store.UpdatePreparationSlot(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleasePreparationSlot(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	if _, acquired, err := store.AcquirePreparationSlot(ctx, "unrelated", time.Minute); err != nil || acquired {
		t.Fatalf("slot escaped while physical cleanup was unknown: %t %v", acquired, err)
	}
	if ok, err := store.FailToolUnit(ctx, recovered, tools.Failure{Class: tools.FailureInfrastructure, Code: "unit_attempt_interrupted"}, true, now); err != nil || !ok {
		t.Fatalf("persist the completed discard: %t %v", ok, err)
	}
	if err := store.ReleasePreparationSlot(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	if next, acquired, err := store.AcquirePreparationSlot(ctx, "unrelated", time.Minute); err != nil || !acquired || next.Recovery {
		t.Fatalf("follower did not acquire an ordinary slot after cleanup: %+v %t %v", next, acquired, err)
	}
}

func TestToolUnitDemandOrdersForegroundAndRetryBeforeBackground(t *testing.T) {
	store, ctx := mongoStoreWithCollections(t, ToolUnitsCollection)
	now := time.Now().UTC().Truncate(time.Millisecond)
	profiles := make(map[string]environment.Profile)
	keys := make(map[string]string)
	for index, id := range []string{"active", "older-background", "newer-background", "new-pick", "retry"} {
		created := now.Add(time.Duration(index) * time.Millisecond)
		input := artifact.ToolInputs{Tool: id, Version: "1", Backend: "npm:" + id, Platform: "linux/amd64", BaseABI: "abi", Recipe: "recipe"}
		key := input.QueueKey()
		if err := store.EnsureToolUnit(ctx, tools.ToolUnitJob{Key: key, Input: input}, created); err != nil {
			t.Fatal(err)
		}
		freeze, ok, err := store.ClaimToolUnit(ctx, map[string]environment.PreparationOrder{key: {ID: key}}, tools.UnitFreeze, "worker", created, time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim installer inputs: %t, %v", ok, err)
		}
		if ok, err := store.SaveToolUnitInput(ctx, freeze, []byte(`{}`), strings.Repeat("a", 64), created); err != nil || !ok {
			t.Fatalf("freeze installer inputs: %t, %v", ok, err)
		}
		definition := environment.Definition{Tools: []environment.ToolChoice{{ID: id, Selector: environment.Selector{Kind: environment.SelectLatest}}}}
		target := &environment.Resolution{EnvironmentFingerprint: id, ResolvedAt: created,
			Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Keys: []string{key}}}
		profiles[id] = environment.Profile{ID: id, Definition: definition, Ready: &environment.Resolution{}, UnitDesired: target, CreatedAt: created}
		keys[id] = key
	}
	selected := func(ids ...string) map[string]environment.PreparationOrder {
		var batch []environment.Profile
		for _, id := range ids {
			batch = append(batch, profiles[id])
		}
		return tools.ToolUnitDemand(batch)
	}
	claim := func(want string, demand map[string]environment.PreparationOrder) tools.ToolUnitJob {
		t.Helper()
		job, ok, err := store.ClaimToolUnit(ctx, demand, tools.UnitBuild, "worker", now.Add(time.Second), time.Minute)
		if err != nil || !ok || job.Key != keys[want] {
			t.Fatalf("selected %s instead of %s: %v", job.Key, want, err)
		}
		return job
	}
	finish := func(job tools.ToolUnitJob) {
		t.Helper()
		if ok, err := store.FailToolUnit(ctx, job, tools.Failure{Class: tools.FailureConfiguration, Code: "fixture_finished"}, true, now.Add(2*time.Second)); err != nil || !ok {
			t.Fatalf("finish exact claim: %t, %v", ok, err)
		}
	}
	active := claim("active", selected("active", "older-background", "newer-background"))
	pick := profiles["new-pick"]
	pick.PreparationRequestedAt = now.Add(5 * time.Millisecond)
	profiles[pick.ID] = pick
	retry := profiles["retry"]
	retry.PreparationRetryAt = now.Add(6 * time.Millisecond)
	retry.RetryFingerprint = retry.UnitDesired.EnvironmentFingerprint
	profiles[retry.ID] = retry
	current, err := store.ListToolUnits(ctx, []string{active.Key})
	if err != nil || current[active.Key].Status != tools.ArtifactBuilding || current[active.Key].Claimant != active.Claimant || current[active.Key].Generation != active.Generation {
		t.Fatalf("foreground demand displaced an existing claim: %+v, %v", current, err)
	}
	finish(active)
	demand := selected("active", "older-background", "newer-background", "new-pick", "retry")
	for _, id := range []string{"new-pick", "retry", "older-background", "newer-background"} {
		finish(claim(id, demand))
	}
}

func TestToolUnitVerificationRefreshKeepsInstalledGeneration(t *testing.T) {
	t.Run("new base", func(t *testing.T) { checkToolUnitVerificationRefresh(t, true, false) })
	t.Run("failed first verification", func(t *testing.T) { checkToolUnitVerificationRefresh(t, false, true) })
	t.Run("failed reverification during source outage", func(t *testing.T) { checkToolUnitVerificationRefresh(t, true, true) })
}

func checkToolUnitVerificationRefresh(t *testing.T, published, fails bool) {
	store, ctx := mongoStoreWithCollections(t, ToolUnitsCollection)
	now := time.Now().UTC().Truncate(time.Millisecond)
	inputs := artifact.ToolInputs{Tool: "go", Version: "1.19.13", Backend: "core:go", Platform: "linux/amd64", BaseABI: "bookworm", Recipe: "mise"}
	base := artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: inputs.Platform}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime", Policy: "policy"}
	key := inputs.QueueKey()
	job := tools.ToolUnitJob{Key: key, Input: inputs, Verification: verification, Source: "fixture"}
	if err := store.EnsureToolUnit(ctx, job, now); err != nil {
		t.Fatal(err)
	}
	demand := map[string]environment.PreparationOrder{key: {ID: key}}
	claim := func(phase string) tools.ToolUnitJob {
		t.Helper()
		claimed, ok, err := store.ClaimToolUnit(ctx, demand, phase, "worker", now, time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim %s: %t, %v", phase, ok, err)
		}
		return claimed
	}
	if ok, err := store.SaveToolUnitInput(ctx, claim(tools.UnitFreeze), []byte(`{}`), strings.Repeat("a", 64), now); err != nil || !ok {
		t.Fatalf("freeze inputs: %t, %v", ok, err)
	}
	build := claim(tools.UnitBuild)
	attempt := tools.ToolUnitAttempt{ID: "installed-attempt", EngineID: base.EngineID, InstallKey: inputs.InstalledKey(build.FrozenDigest), Volume: "pandbox-tool-unit"}
	installed := artifact.ToolUnit{QueueKey: key, InstallKey: attempt.InstallKey, EngineID: base.EngineID, AttemptID: attempt.ID, Volume: attempt.Volume,
		ManifestSHA256: strings.Repeat("d", 64), Verification: verification.Key(attempt.InstallKey),
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"go"}}}
	complete := func(job tools.ToolUnitJob, attempt tools.ToolUnitAttempt, unit artifact.ToolUnit) {
		t.Helper()
		if ok, err := store.SaveToolUnitAttempt(ctx, job, attempt, now); err != nil || !ok {
			t.Fatalf("save physical attempt: %t, %v", ok, err)
		}
		job.Attempt = &attempt
		if ok, err := store.CompleteToolUnit(ctx, job, tools.ToolUnitResult{Unit: unit}, now); err != nil || !ok {
			t.Fatalf("publish verification: %t, %v", ok, err)
		}
	}
	recheck, nextAttempt := build, attempt
	ensure := func() {
		t.Helper()
		if err := store.EnsureToolUnit(ctx, job, now); err != nil {
			t.Fatal(err)
		}
	}
	if published {
		complete(build, attempt, installed)
		job.Verification.Base.ImageID = "sha256:" + strings.Repeat("b", 64)
		ensure()
		recheck = claim(tools.UnitBuild)
		nextAttempt = tools.ToolUnitAttempt{ID: "verification-attempt", EngineID: base.EngineID, InstallKey: attempt.InstallKey}
	}
	if fails {
		if ok, err := store.SaveToolUnitAttempt(ctx, recheck, nextAttempt, now); err != nil || !ok {
			t.Fatalf("save unsuccessful verifier attempt: %t, %v", ok, err)
		}
		failure := tools.Failure{Class: tools.FailureConfiguration, Code: "unit_incompatible"}
		if ok, err := store.FailToolUnit(ctx, recheck, failure, true, now); err != nil || !ok {
			t.Fatalf("record offline verification failure: %t, %v", ok, err)
		}
		ensure()
		if _, ok, err := store.ClaimToolUnit(ctx, demand, tools.UnitBuild, "worker", now, time.Minute); err != nil || ok {
			t.Fatalf("the same verifier requeued a terminal failure: %t, %v", ok, err)
		}
		job.Verification.Policy = "updated-policy"
		ensure()
		if published {
			recordSiblingSourceWait(t, ctx, store, job, now)
		}
		recheck = claim(tools.UnitBuild)
		if recheck.LastFailure != nil || recheck.Verification != job.Verification {
			t.Fatalf("new verifier inherited the old terminal failure: %+v", recheck)
		}
		nextAttempt.ID = "recovered-verification-attempt"
	}
	if recheck.FrozenDigest != build.FrozenDigest {
		t.Fatal("the verifier refresh discarded the frozen inputs")
	}
	if published {
		if recheck.Stage != tools.UnitVerify || recheck.Published == nil || !recheck.Published.SameToolGeneration(installed) {
			t.Fatalf("the verifier refresh discarded the original installation: %+v", recheck)
		}
	} else if recheck.Stage != tools.UnitBuild || recheck.Published != nil {
		t.Fatalf("the first installation did not return to the build step: %+v", recheck)
	}
	newReceipt := installed
	if !published {
		nextAttempt.Volume = "pandbox-new-tool-unit"
		newReceipt.AttemptID, newReceipt.Volume = nextAttempt.ID, nextAttempt.Volume
	}
	newReceipt.Verification = job.Verification.Key(nextAttempt.InstallKey)
	complete(recheck, nextAttempt, newReceipt)
	rows, err := store.ListToolUnits(ctx, []string{key})
	if ready := rows[key].ReadyUnit(); err != nil || ready == nil || !ready.SameToolGeneration(newReceipt) || ready.Verification != newReceipt.Verification {
		t.Fatalf("new verifier did not publish the exact expected receipt: %+v, %v", ready, err)
	}
}

func recordSiblingSourceWait(t *testing.T, ctx context.Context, store *Store, job tools.ToolUnitJob, now time.Time) {
	t.Helper()
	sibling := job
	sibling.Input.Version = "1.20.0"
	sibling.Key = sibling.Input.QueueKey()
	if err := store.EnsureToolUnit(ctx, sibling, now); err != nil {
		t.Fatal(err)
	}
	demand := map[string]environment.PreparationOrder{sibling.Key: {ID: sibling.Key}}
	claimed, ok, err := store.ClaimToolUnit(ctx, demand, tools.UnitFreeze, "worker", now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim source sibling: %t, %v", ok, err)
	}
	failure := tools.Failure{Class: tools.FailureInfrastructure, Code: "unit_source_unavailable", Source: sibling.Source, RetryAfter: time.Minute}
	if ok, err := store.FailToolUnit(ctx, claimed, failure, true, now); err != nil || !ok {
		t.Fatalf("park source sibling: %t, %v", ok, err)
	}
	rows, err := store.ListToolUnits(ctx, []string{job.Key, sibling.Key})
	wait, waitErr := store.ToolUnitSourceWait(ctx, sibling.Source, now)
	if waitErr != nil || err != nil || wait == nil || rows[sibling.Key].NextAttempt == nil || !wait.Equal(*rows[sibling.Key].NextAttempt) {
		t.Fatalf("read the sibling source wait: %v, %v, %v", wait, err, waitErr)
	}
	profile := environment.Profile{ID: "recheck", Revision: 1, UnitDesired: &environment.Resolution{
		Composition: &environment.ToolComposition{Keys: []string{job.Key}, Verification: job.Verification}}}
	status := tools.ProjectToolComposition(profile, rows, map[string]tools.UpstreamWait{sibling.Source: {Source: sibling.Source, Due: *wait}},
		tools.WorkerState{HeartbeatAt: now}, tools.ServiceConfig{}, now).Preparation
	if status.State != "queued" || status.Source != "" || status.NextAttemptAt != nil {
		t.Fatalf("the offline verification inherited a source wait: %+v", status)
	}
}
