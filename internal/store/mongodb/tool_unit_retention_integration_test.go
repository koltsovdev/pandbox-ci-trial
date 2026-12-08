//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func readyUnitFixture(at time.Time) tools.ToolUnitJob {
	base := localTestImage("sha256:" + strings.Repeat("a", 64))
	input := artifact.ToolInputs{Platform: base.Platform, Tool: "node", Backend: "core:node", Version: "24.14.0"}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "runtime-v1", Policy: "verifier-v1"}
	lock := strings.Repeat("b", 64)
	key, installKey := input.QueueKey(), input.InstalledKey(lock)
	installed := artifact.ToolUnit{QueueKey: key, InstallKey: installKey, AttemptID: strings.Repeat("c", 64),
		EngineID: base.EngineID, Volume: "pandbox-fixture-node", Verification: verification.Key(installKey),
		ManifestSHA256: strings.Repeat("d", 64), Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"node"}}}
	return tools.ToolUnitJob{Key: key, Input: input, Verification: verification, FrozenDigest: lock,
		Published: &installed, Status: tools.ArtifactReady, Stage: "verified", Generation: 2, CreatedAt: at, UpdatedAt: at}
}

func fixtureUnitProfile(t *testing.T, ctx context.Context, store *Store, now time.Time) environment.Profile {
	t.Helper()
	profile := environment.Profile{ID: "unit-profile", OwnerID: "unit-owner", Name: "Node", Revision: 1,
		CreatedAt: now, UpdatedAt: now, Definition: environment.Definition{
			Tools:    []environment.ToolChoice{{ID: "node", Selector: environment.Selector{Kind: environment.SelectLatest}}},
			Services: []environment.ServiceChoice{},
		}}
	if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	return profile
}

func fixtureUnitRelease(t *testing.T, profile environment.Profile, job tools.ToolUnitJob, now time.Time) environment.Resolution {
	t.Helper()
	base := job.Verification.Base
	release := environment.Resolution{Platform: base.Platform, WorkspaceImage: base.ImageID, LocalImage: base,
		ResolvedAt: now, ValidUntil: now.Add(time.Hour), Tools: []environment.Tool{{ID: job.Input.Tool, Version: job.Input.Version}},
		Composition: &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(),
			Verification: job.Verification, Keys: []string{job.Key}, Units: []artifact.ToolUnit{*job.Published}}}
	var err error
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
	if err != nil {
		t.Fatal(err)
	}
	return release
}

func fixtureUnitTarget(release environment.Resolution) environment.Resolution {
	composition := *release.Composition
	composition.Units = nil
	release.Composition = &composition
	return release
}

func TestToolUnitRetentionProtectsRootsAndResumesRetirement(t *testing.T) {
	store, ctx, uri := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	job := readyUnitFixture(now.Add(-time.Hour))
	if _, err := store.toolUnits().InsertOne(ctx, job); err != nil {
		t.Fatal(err)
	}
	profile := fixtureUnitProfile(t, ctx, store, now)
	release := fixtureUnitRelease(t, profile, job, now)
	candidate := func(repository *Store) tools.ToolUnitJob {
		t.Helper()
		rows, err := repository.ToolUnitRetentionCandidates(ctx, "", now.Add(-10*time.Minute))
		if err != nil || len(rows) != 1 || rows[0].Key != job.Key {
			t.Fatalf("expected the exact aged unit in the retention page, got %+v, err=%v", rows, err)
		}
		return rows[0]
	}
	refuse := func(root string) {
		t.Helper()
		observed := candidate(store)
		claimed, err := store.BeginToolUnitRetirement(ctx, observed, now)
		if err != nil || claimed {
			t.Fatalf("%s did not protect the unit: claimed=%t err=%v", root, claimed, err)
		}
		if current := candidate(store); current.Status != tools.ArtifactReady || current.Stage != "verified" ||
			current.Published == nil || !current.Published.SameToolGeneration(*job.Published) {
			t.Fatalf("%s failed to preserve the published generation: %+v", root, current)
		}
	}

	if applied, err := store.SetToolCompositionDesired(ctx, profile, fixtureUnitTarget(release), now); err != nil || !applied {
		t.Fatalf("set desired-only root: applied=%t err=%v", applied, err)
	}
	refuse("desired-only profile")
	if applied, err := store.PublishToolComposition(ctx, profile, release, now); err != nil || !applied {
		t.Fatalf("publish the unit root: applied=%t err=%v", applied, err)
	}
	updated, err := store.profileCollection().UpdateByID(ctx, profile.ID, bson.M{"$unset": bson.M{"unit_desired": ""}})
	if err != nil || updated.ModifiedCount != 1 {
		t.Fatalf("isolate the published root: %v, %v", updated, err)
	}
	refuse("published-only profile")
	if err := store.ArchiveEnvironmentProfileCAS(ctx, profile.OwnerID, profile.ID, profile.Revision, now); err != nil {
		t.Fatal(err)
	}

	frozen := release.FreezeForSession()
	slot := 0
	stopped := session.Record{ID: "stopped-sandbox", OwnerID: profile.OwnerID, NamespaceSlot: &slot,
		DisplayIdentity: &session.DisplayIdentity{Name: "Stopped sandbox", ColorKey: "blue", PaletteVersion: session.DisplayPaletteVersion},
		Status:          session.StateFailed, ContainerID: strings.Repeat("e", 64), Capabilities: []string{},
		SandboxImage: release.WorkspaceImage, Environment: &frozen, IdempotencyKey: "stopped-sandbox",
		RequestFingerprint: release.EnvironmentFingerprint, Lifecycle: session.NewLifecycle("stopped-sandbox", now),
		CreatedAt: now, UpdatedAt: now}
	stopped.Lifecycle.RuntimeStoppedAt = &now
	if !stopped.ProcessesStopped() {
		t.Fatal("fixture session lacks stopped-process evidence")
	}
	sessions := store.database.Collection(SessionsCollection)
	if _, err := sessions.InsertOne(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	refuse("stopped session")
	if _, err := sessions.UpdateByID(ctx, stopped.ID, bson.M{"$set": bson.M{"status": session.StateDeleted}}); err != nil {
		t.Fatal(err)
	}

	credential := credentials.Record{ID: "codex:connection", OwnerID: profile.OwnerID, Kind: "codex", Name: "connection",
		Ciphertext: []byte("sealed"), CreatedAt: now, UpdatedAt: now,
		ImageBinding: &credentials.ImageBinding{Holder: "connection-generation", Base: &release.LocalImage, Unit: job.Published}}
	if inserted, err := store.InsertCredential(ctx, credential); err != nil || !inserted {
		t.Fatalf("store credential root: inserted=%t err=%v", inserted, err)
	}
	refuse("credential binding")
	if err := store.DeleteCredential(ctx, credential.OwnerID, credential.ID); err != nil {
		t.Fatal(err)
	}

	current := candidate(store)
	for _, want := range []int64{0, 1} {
		stale := current
		if stale.TakeSeq != want {
			t.Fatalf("fixture take_seq=%d, want %d", stale.TakeSeq, want)
		}
		if confirmed, err := store.ConfirmToolUnitUse(ctx, []artifact.ToolUnit{*job.Published}); err != nil || !confirmed {
			t.Fatalf("confirm the exact unit: confirmed=%t err=%v", confirmed, err)
		}
		current = candidate(store)
		if current.TakeSeq != want+1 || !current.UpdatedAt.Equal(stale.UpdatedAt) {
			t.Fatalf("confirmation did not move just the use fence: stale=%+v current=%+v", stale, current)
		}
		if claimed, err := store.BeginToolUnitRetirement(ctx, stale, now); err != nil || claimed {
			t.Fatalf("stale take_seq %d acquired retirement: claimed=%t err=%v", want, claimed, err)
		}
	}
	if claimed, err := store.BeginToolUnitRetirement(ctx, current, now); err != nil || !claimed {
		t.Fatalf("unused generation should retire after the final root is removed: claimed=%t err=%v", claimed, err)
	}

	reopened, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	retiring := candidate(reopened)
	if retiring.Stage != tools.UnitRetiring || retiring.Generation != job.Generation || !retiring.UpdatedAt.Equal(now) ||
		retiring.Published == nil || !retiring.Published.SameToolGeneration(*job.Published) {
		t.Fatalf("already-begun retirement did not survive a reopen: %+v", retiring)
	}
	if claimed, err := reopened.BeginToolUnitRetirement(ctx, retiring, now); err != nil || !claimed {
		t.Fatalf("resume retirement: claimed=%t err=%v", claimed, err)
	}
	if err := reopened.CompleteToolUnitRetirement(ctx, retiring); err != nil {
		t.Fatal(err)
	}
	if err := reopened.toolUnits().FindOne(ctx, bson.M{"_id": job.Key}).Err(); !errors.Is(err, mongo.ErrNoDocuments) {
		t.Fatalf("completed retirement left the unit row behind: %v", err)
	}
}

func TestToolUnitLossRequeuesOnlyTheExactPhysicalGeneration(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	job := readyUnitFixture(time.Now().UTC().Add(-time.Hour))
	if _, err := store.toolUnits().InsertOne(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordToolUnitLoss(ctx, *job.Published); err != nil {
		t.Fatal(err)
	}
	rows, err := store.ListToolUnits(ctx, []string{job.Key})
	if lost := rows[job.Key]; err != nil || lost.Generation != job.Generation+1 || lost.Status != tools.ArtifactQueued ||
		lost.Stage != "waiting_for_builder" || lost.Published != nil || lost.FrozenDigest != job.FrozenDigest {
		t.Fatalf("matching lost generation did not requeue its frozen inputs: %+v, err=%v", lost, err)
	}
	replacement := *job.Published
	replacement.AttemptID = strings.Repeat("e", 64)
	replacement.Volume = "pandbox-fixture-node-replacement"
	replacement.ManifestSHA256 = strings.Repeat("f", 64)
	filter := bson.M{"_id": job.Key}
	update, err := store.toolUnits().UpdateOne(ctx, filter, bson.M{"$set": bson.M{
		"status": tools.ArtifactReady, "stage": "verified", "published": replacement, "generation": job.Generation + 2,
	}})
	if err != nil || update.ModifiedCount != 1 {
		t.Fatalf("seed replacement generation: %v, %v", update, err)
	}
	before, err := store.toolUnits().FindOne(ctx, filter).Raw()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordToolUnitLoss(ctx, *job.Published); err != nil {
		t.Fatal(err)
	}
	after, err := store.toolUnits().FindOne(ctx, filter).Raw()
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("late loss report changed the replacement: %v", err)
	}
}
