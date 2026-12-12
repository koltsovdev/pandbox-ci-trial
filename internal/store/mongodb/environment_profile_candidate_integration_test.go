//go:build integration

package mongodb

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func openCandidateStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	t.Cleanup(cancel)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	return store, ctx
}

// publishCandidateRelease resolves and publishes one release at revision, with
// a ready artifact record, as the preparation worker would.
func publishCandidateRelease(t *testing.T, ctx context.Context, store *Store, id string, revision int64, image string, now time.Time) environment.Resolution {
	t.Helper()
	current, err := store.profileCollection().Find(ctx, bson.M{"_id": id})
	if err != nil {
		t.Fatal(err)
	}
	var profiles []environment.Profile
	if err := current.All(ctx, &profiles); err != nil || len(profiles) != 1 {
		t.Fatalf("profile %s: %v", id, err)
	}
	r := environment.Resolution{ResolvedAt: now, Platform: "linux/amd64", BaseImage: "sha256:base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: strings.Repeat(image[:1], 64), Tools: []environment.Tool{{ID: "go", Version: "1.19.13", Backend: "core:go", SourceIdentity: "go:1.19.13"}}, Services: []environment.Service{}}
	r.WorkspaceBuildKey, r.EnvironmentFingerprint, _ = r.Identity()
	if desired := profiles[0].Desired; desired != nil {
		r.ObservedDesiredAt = &desired.ResolvedAt
		r.ObservedDesiredFingerprint = desired.EnvironmentFingerprint
		r.ObservedDesiredValidUntil = desired.ValidUntil
	}
	if applied, err := store.SetLegacyFixtureTarget(ctx, id, revision, r, now); err != nil || !applied {
		t.Fatalf("desired at revision %d: %t %v", revision, applied, err)
	}
	r.WorkspaceImage = "sha256:" + strings.Repeat(image[:1], 64)
	r.LocalImage = localTestImage(r.WorkspaceImage)
	frozen := r
	record := tools.Artifact{Environment: &frozen, BuildInput: []byte("input"), Kind: tools.ArtifactWorkspaceEnvironment, BuildKey: r.WorkspaceBuildKey, BuildInputDigest: r.BuildInputDigest, Platform: r.Platform, BaseImage: r.BaseImage, Image: r.WorkspaceImage, LocalImage: r.LocalImage, Status: tools.ArtifactReady}
	if _, err := store.database.Collection(ToolArtifactsCollection).ReplaceOne(ctx, bson.M{"_id": r.WorkspaceBuildKey}, record, options.Replace().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
	return r
}

func nodeSelector(d environment.Definition) environment.Selector {
	for _, tool := range d.Tools {
		if tool.ID == "node" {
			return tool.Selector
		}
	}
	return environment.Selector{}
}

func admittedRelease(t *testing.T, ctx context.Context, store *Store, owner, id string) string {
	t.Helper()
	p, err := store.EnvironmentProfileForAdmission(ctx, owner, id)
	if err != nil {
		t.Fatal(err)
	}
	decision := p.DecideAdmission(time.Now())
	if decision.State != environment.AdmissionAdmitted {
		t.Fatalf("profile is not admitted: %+v profile=%+v", decision, p)
	}
	return decision.ReleaseID
}

// The definitions are rebuilt for every scenario, so no scenario can mutate
// another's fixture.
func liveCandidateDefinition() environment.Definition {
	return environment.Definition{ComponentOrder: []string{"tools:go", "tools:node"}, Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1.19.13"}}, {ID: "node", Selector: environment.Selector{Kind: environment.SelectExact, Version: "22"}}}, Services: []environment.ServiceChoice{}}
}

func withNode(d environment.Definition, selector environment.Selector) environment.Definition {
	d.Tools = []environment.ToolChoice{d.Tools[0], {ID: "node", Selector: selector}}
	return d
}

func reversed(d environment.Definition) environment.Definition {
	d.ComponentOrder = []string{d.ComponentOrder[1], d.ComponentOrder[0]}
	d.Tools = []environment.ToolChoice{d.Tools[1], d.Tools[0]}
	return d
}

var node24 = environment.Selector{Kind: environment.SelectExact, Version: "24"}

type candidateFixture struct {
	store *Store
	ctx   context.Context
	now   time.Time
	owner string
}

// published creates a profile named id whose live definition has a verified
// release at revision 1.
func (f candidateFixture) published(t *testing.T, id string) (environment.Profile, string) {
	t.Helper()
	profile := environment.Profile{ID: id, OwnerID: f.owner, Name: id, Revision: 1, Definition: liveCandidateDefinition(), CreatedAt: f.now, UpdatedAt: f.now}
	if err := f.store.CreateEnvironmentProfile(f.ctx, profile); err != nil {
		t.Fatal(err)
	}
	release := publishCandidateRelease(t, f.ctx, f.store, id, 1, "a", f.now)
	if applied, err := f.store.PublishLegacyFixture(f.ctx, id, 1, release.EnvironmentFingerprint, release, f.now); err != nil || !applied {
		t.Fatalf("first release: %t %v", applied, err)
	}
	return f.read(t, id), admittedRelease(t, f.ctx, f.store, f.owner, id)
}

// withCandidate is published plus a pending Node 24 edit at revision 2.
func (f candidateFixture) withCandidate(t *testing.T, id string) (environment.Profile, string) {
	t.Helper()
	_, release := f.published(t, id)
	return f.update(t, id, 1, id, withNode(liveCandidateDefinition(), node24)), release
}

func (f candidateFixture) update(t *testing.T, id string, revision int64, name string, definition environment.Definition) environment.Profile {
	t.Helper()
	p, err := f.store.UpdateEnvironmentProfileCAS(f.ctx, f.owner, id, revision, name, definition, f.now)
	if err != nil {
		t.Fatalf("update %s at revision %d: %v", id, revision, err)
	}
	return p
}

func (f candidateFixture) read(t *testing.T, id string) environment.Profile {
	t.Helper()
	p, err := f.store.EnvironmentProfile(f.ctx, f.owner, id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvironmentProfileEditIsVerifiedBeforeItReplacesTheLiveDefinition(t *testing.T) {
	store, ctx := openCandidateStore(t)
	f := candidateFixture{store: store, ctx: ctx, now: time.Now().UTC().Truncate(time.Millisecond), owner: "owner-candidate"}

	t.Run("rename_and_order_change_keep_preparation", func(t *testing.T) {
		_, release := f.published(t, "rename")
		p := f.update(t, "rename", 1, "rename API", reversed(liveCandidateDefinition()))
		if p.Revision != 2 || p.PendingDefinition != nil || p.Desired == nil || p.Status != "ready" || p.Definition.ComponentOrder[0] != "tools:node" {
			t.Fatalf("rename/order restarted preparation: %+v", p)
		}
		if admittedRelease(t, ctx, store, f.owner, "rename") != release {
			t.Fatal("rename changed the admitted release")
		}
	})

	t.Run("component_edit_becomes_candidate", func(t *testing.T) {
		p, release := f.withCandidate(t, "edit")
		if p.Revision != 2 || p.PendingDefinition == nil || nodeSelector(*p.PendingDefinition).Version != "24" || nodeSelector(p.Definition).Version != "22" || p.Desired != nil || p.Ready == nil || p.Status != "preparing" {
			t.Fatalf("edit replaced the live definition: %+v", p)
		}
		if admittedRelease(t, ctx, store, f.owner, "edit") != release {
			t.Fatal("candidate revoked the live release")
		}
		projected, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{p}, tools.ServiceConfig{}, f.now)
		if err != nil || projected[0].Candidate == nil || projected[0].Candidate.State != "verifying" || nodeSelector(projected[0].Definition).Version != "22" {
			t.Fatalf("projection = %+v %v", projected, err)
		}
	})

	t.Run("same_candidate_again_keeps_its_preparation", func(t *testing.T) {
		f.withCandidate(t, "same")
		desired := publishCandidateRelease(t, ctx, store, "same", 2, "b", f.now.Add(time.Second))
		again := reversed(withNode(liveCandidateDefinition(), node24))
		p := f.update(t, "same", 2, "same renamed", again)
		if p.Revision != 3 || p.PendingDefinition == nil || p.PendingDefinition.ComponentOrder[0] != "tools:node" || p.Desired == nil || p.Desired.EnvironmentFingerprint != desired.EnvironmentFingerprint || p.Name != "same renamed" {
			t.Fatalf("same candidate restarted preparation: %+v", p)
		}
	})

	t.Run("live_presentation_change_keeps_candidate", func(t *testing.T) {
		f.withCandidate(t, "presentation")
		desired := publishCandidateRelease(t, ctx, store, "presentation", 2, "b", f.now.Add(time.Second))
		p := f.update(t, "presentation", 2, "presentation renamed", reversed(liveCandidateDefinition()))
		if p.Revision != 3 || p.PendingDefinition == nil || nodeSelector(*p.PendingDefinition).Version != "24" || p.Definition.ComponentOrder[0] != "tools:node" || p.Desired == nil || p.Desired.EnvironmentFingerprint != desired.EnvironmentFingerprint || p.Name != "presentation renamed" {
			t.Fatalf("live rename/reorder discarded the candidate: %+v", p)
		}
	})

	t.Run("failed_candidate_keeps_live_release_with_reason", func(t *testing.T) {
		observed, release := f.withCandidate(t, "failed")
		if applied, err := store.failLegacyFixtureResolution(ctx, observed, "Node.js 24 could not be verified", f.now); err != nil || !applied {
			t.Fatalf("fail candidate: %t %v", applied, err)
		}
		if admittedRelease(t, ctx, store, f.owner, "failed") != release {
			t.Fatal("failed candidate revoked the live release")
		}
		failed := f.read(t, "failed")
		public := failed.PublicAt(f.now)
		if public.Candidate == nil || public.Candidate.State != "failed" || public.Candidate.Reason != "Node.js 24 could not be verified" || nodeSelector(failed.Definition).Version != "22" {
			t.Fatalf("failure is not reported beside the live definition: %+v", public.Candidate)
		}
	})

	t.Run("different_candidate_replaces_it", func(t *testing.T) {
		f.withCandidate(t, "replace")
		publishCandidateRelease(t, ctx, store, "replace", 2, "b", f.now.Add(time.Second))
		p := f.update(t, "replace", 2, "replace", withNode(liveCandidateDefinition(), environment.Selector{Kind: environment.SelectLatest}))
		if p.Revision != 3 || p.PendingDefinition == nil || nodeSelector(*p.PendingDefinition).Kind != environment.SelectLatest || p.Desired != nil || p.Status != "preparing" || p.Failure != "" {
			t.Fatalf("replacement candidate = %+v", p)
		}
	})

	t.Run("edit_during_build_fences_the_old_candidate", func(t *testing.T) {
		f.withCandidate(t, "building")
		building := publishCandidateRelease(t, ctx, store, "building", 2, "c", f.now.Add(2*time.Second))
		f.update(t, "building", 2, "building", withNode(liveCandidateDefinition(), environment.Selector{Kind: environment.SelectLatest}))
		if applied, err := store.PublishLegacyFixture(ctx, "building", 2, building.EnvironmentFingerprint, building, f.now.Add(2*time.Second)); err != nil || applied {
			t.Fatalf("replaced candidate was published: %t %v", applied, err)
		}
	})

	t.Run("discard_returns_to_the_live_release", func(t *testing.T) {
		_, release := f.withCandidate(t, "discard")
		building := publishCandidateRelease(t, ctx, store, "discard", 2, "b", f.now.Add(time.Second))
		p, err := store.DiscardEnvironmentCandidateCAS(ctx, f.owner, "discard", 2, f.now)
		if err != nil || p.Revision != 3 || p.PendingDefinition != nil || nodeSelector(p.Definition).Version != "22" || p.Desired != nil {
			t.Fatalf("discard = %+v %v", p, err)
		}
		if admittedRelease(t, ctx, store, f.owner, "discard") != release {
			t.Fatal("discarded candidate did not return to the live release immediately")
		}
		if applied, err := store.PublishLegacyFixture(ctx, "discard", 2, building.EnvironmentFingerprint, building, f.now.Add(time.Second)); err != nil || applied {
			t.Fatalf("discarded candidate was published: %t %v", applied, err)
		}
		if _, err := store.DiscardEnvironmentCandidateCAS(ctx, f.owner, "discard", 3, f.now); !errors.Is(err, environment.ErrProfileConflict) {
			t.Fatalf("discard without a candidate = %v", err)
		}
		if _, err := store.DiscardEnvironmentCandidateCAS(ctx, f.owner, environment.DefaultProfileID, 1, f.now); !errors.Is(err, environment.ErrProfileConflict) {
			t.Fatalf("Default candidate discarded by a user: %v", err)
		}
	})

	t.Run("verified_candidate_is_promoted_with_a_new_revision", func(t *testing.T) {
		_, release := f.withCandidate(t, "promote")
		candidate := publishCandidateRelease(t, ctx, store, "promote", 2, "d", f.now.Add(3*time.Second))
		if applied, err := store.PublishLegacyFixture(ctx, "promote", 2, candidate.EnvironmentFingerprint, candidate, f.now.Add(3*time.Second)); err != nil || !applied {
			t.Fatalf("promotion: %t %v", applied, err)
		}
		promoted := f.read(t, "promote")
		if promoted.Revision != 3 || promoted.PendingDefinition != nil || nodeSelector(promoted.Definition).Version != "24" || promoted.PublishedDefinition != withNode(liveCandidateDefinition(), node24).PublicationDefinition() || promoted.Ready.WorkspaceImage != candidate.WorkspaceImage {
			t.Fatalf("promotion = %+v", promoted)
		}
		if next := admittedRelease(t, ctx, store, f.owner, "promote"); next == release || next != promoted.Ready.ReleaseID() {
			t.Fatalf("admission did not move to the promoted release: %s", next)
		}
		if _, err := store.UpdateEnvironmentProfileCAS(ctx, f.owner, "promote", 2, "promote", liveCandidateDefinition(), f.now); !errors.Is(err, environment.ErrProfileConflict) {
			t.Fatalf("editor on the pre-promotion revision overwrote the new definition: %v", err)
		}
		// A version refresh of the promoted definition does not change the revision.
		refreshed := publishCandidateRelease(t, ctx, store, "promote", 3, "e", f.now.Add(4*time.Second))
		if applied, err := store.PublishLegacyFixture(ctx, "promote", 3, refreshed.EnvironmentFingerprint, refreshed, f.now.Add(4*time.Second)); err != nil || !applied {
			t.Fatalf("refresh: %t %v", applied, err)
		}
		if p := f.read(t, "promote"); p.Revision != 3 {
			t.Fatalf("version refresh changed the revision: %d", p.Revision)
		}
	})

	t.Run("new_profile_without_release_is_edited_in_place", func(t *testing.T) {
		fresh := environment.Profile{ID: "fresh", OwnerID: f.owner, Name: "fresh", Revision: 1, Definition: liveCandidateDefinition(), CreatedAt: f.now, UpdatedAt: f.now}
		if err := store.CreateEnvironmentProfile(ctx, fresh); err != nil {
			t.Fatal(err)
		}
		p := f.update(t, "fresh", 1, "fresh", withNode(liveCandidateDefinition(), node24))
		if p.PendingDefinition != nil || nodeSelector(p.Definition).Version != "24" || p.Status != "preparing" {
			t.Fatalf("first build edit = %+v", p)
		}
	})

	t.Run("edit_decided_before_first_publication_conflicts", func(t *testing.T) {
		racing := environment.Profile{ID: "racing", OwnerID: f.owner, Name: "racing", Revision: 1, Definition: liveCandidateDefinition(), CreatedAt: f.now, UpdatedAt: f.now}
		if err := store.CreateEnvironmentProfile(ctx, racing); err != nil {
			t.Fatal(err)
		}
		// The edit is decided (in place: nothing is published yet); then the
		// first release is published without advancing the revision.
		observed := f.read(t, "racing")
		release := publishCandidateRelease(t, ctx, store, "racing", 1, "a", f.now)
		if applied, err := store.PublishLegacyFixture(ctx, "racing", 1, release.EnvironmentFingerprint, release, f.now); err != nil || !applied {
			t.Fatalf("first release: %t %v", applied, err)
		}
		if _, err := store.writeDefinitionEdit(ctx, observed, "racing", withNode(liveCandidateDefinition(), node24), f.now); !errors.Is(err, environment.ErrProfileConflict) {
			t.Fatalf("an edit decided before the first publication replaced its definition: %v", err)
		}
		if p := f.read(t, "racing"); p.Revision != 1 || nodeSelector(p.Definition).Version != "22" {
			t.Fatalf("published definition changed: %+v", p)
		}
		admittedRelease(t, ctx, store, f.owner, "racing")
		// The editor reloads and saves again: the edit now becomes a candidate.
		if p := f.update(t, "racing", 1, "racing", withNode(liveCandidateDefinition(), node24)); p.PendingDefinition == nil || nodeSelector(p.Definition).Version != "22" {
			t.Fatalf("edit after reload = %+v", p)
		}
	})
}

func TestDefaultProfileUpgradeIsOneCandidate(t *testing.T) {
	latest := environment.Selector{Kind: environment.SelectLatest}
	beforePython := environment.DefaultDefinition()
	beforePython.Tools = slices.DeleteFunc(beforePython.Tools, func(tool environment.ToolChoice) bool { return tool.ID == "python" })
	for name, previous := range map[string]environment.Definition{
		"before claude": {Tools: []environment.ToolChoice{{ID: agents.Codex, Selector: latest}, {ID: "gitlab-cli", Selector: latest}}, Services: []environment.ServiceChoice{}},
		"before python": beforePython,
	} {
		t.Run(name, func(t *testing.T) { checkDefaultProfileUpgradeIsOneCandidate(t, previous) })
	}
}

// A published Default without the newest tools gets them as one candidate:
// its live release keeps serving, and a restart neither repeats the upgrade
// nor resets the candidate's preparation.
func checkDefaultProfileUpgradeIsOneCandidate(t *testing.T, previous environment.Definition) {
	t.Helper()
	store, ctx := openCandidateStore(t)
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := store.profileCollection().UpdateOne(ctx, bson.M{"_id": environment.DefaultProfileID}, bson.M{"$set": bson.M{"definition": previous}}); err != nil {
		t.Fatal(err)
	}
	ready := publishCandidateRelease(t, ctx, store, environment.DefaultProfileID, 1, "f", now)
	if applied, err := store.PublishLegacyFixture(ctx, environment.DefaultProfileID, 1, ready.EnvironmentFingerprint, ready, now); err != nil || !applied {
		t.Fatalf("publish previous Default: %t %v", applied, err)
	}
	release := admittedRelease(t, ctx, store, "any-owner", environment.DefaultProfileID)
	for restart := 0; restart < 2; restart++ {
		if err := store.bootstrapDefaultEnvironmentProfile(ctx); err != nil {
			t.Fatal(err)
		}
		p, err := store.EnvironmentProfile(ctx, "any-owner", environment.DefaultProfileID)
		if err != nil || p.Revision != 2 || p.PendingDefinition == nil || !slices.Equal(p.PendingDefinition.Tools, environment.DefaultDefinition().Tools) ||
			!slices.Equal(p.Definition.Tools, previous.Tools) {
			t.Fatalf("restart %d: Default upgrade = %+v %v", restart, p, err)
		}
		if admittedRelease(t, ctx, store, "any-owner", environment.DefaultProfileID) != release {
			t.Fatal("Default upgrade revoked its live release")
		}
		if restart == 0 {
			// Preparation progress survives the next restart.
			publishCandidateRelease(t, ctx, store, environment.DefaultProfileID, 2, "g", now.Add(time.Second))
		} else if p.Desired == nil {
			t.Fatal("restart reset the Default candidate's preparation")
		}
	}
}

// The worker's preparation failure record is fenced on the revision, the
// Retry intent and the record it read; a Retry or a target edit ends it.
func TestProfilePreparationFailureRecordIsFencedAndCleared(t *testing.T) {
	store, ctx := openCandidateStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	definition := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{{ID: "postgres", Selector: environment.Selector{Kind: environment.SelectLatest}}}}
	if err := store.CreateEnvironmentProfile(ctx, environment.Profile{ID: "failing", OwnerID: "owner", Name: "failing", Revision: 1, Definition: definition, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	read := func() environment.Profile {
		t.Helper()
		p, err := store.EnvironmentProfile(ctx, "owner", "failing")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	before := read()
	record := environment.PreparationFailure{Definition: before.TargetDefinition().PublicationDefinition(), RetrySequence: before.RetrySequence, Code: "service_identity_incomplete",
		Stage: "resolving_versions", Component: "services:postgres", Message: "The saved version of this service has no image digest.", Attempts: 1, FailedAt: now, NextAttemptAt: now.Add(time.Minute)}
	if ok, err := store.RecordProfilePreparationFailureCAS(ctx, before, record, false); err != nil || !ok {
		t.Fatalf("record=%v,%v", ok, err)
	}
	saved := read()
	if saved.PreparationFailureFor() == nil || *saved.PreparationFailure != record || saved.Revision != before.Revision || saved.StateRevision != before.StateRevision+1 {
		t.Fatalf("saved=%+v revision=%d state=%d", saved.PreparationFailure, saved.Revision, saved.StateRevision)
	}
	// A reader that has not seen this record cannot replace it.
	second := record
	second.Attempts, second.FailedAt = 2, now.Add(time.Minute)
	if ok, err := store.RecordProfilePreparationFailureCAS(ctx, before, second, false); err != nil || ok {
		t.Fatalf("stale record write=%v,%v", ok, err)
	}
	// A Retry moves the sequence: the old record no longer holds the profile
	// back, and the failed attempt it starts consumes that Retry.
	if _, err := store.profileCollection().UpdateOne(ctx, bson.M{"_id": "failing"}, bson.M{"$set": bson.M{"retry_requested": true}, "$inc": bson.M{"retry_sequence": int64(1)}}); err != nil {
		t.Fatal(err)
	}
	retried := read()
	if retried.PreparationFailureFor() != nil {
		t.Fatal("record outlived the Retry")
	}
	afterRetry := record
	afterRetry.RetrySequence = retried.RetrySequence
	if ok, err := store.RecordProfilePreparationFailureCAS(ctx, retried, afterRetry, true); err != nil || !ok {
		t.Fatalf("record after retry=%v,%v", ok, err)
	}
	if consumed := read(); consumed.RetryRequested || consumed.PreparationFailureFor() == nil {
		t.Fatalf("Retry not consumed: requested=%t record=%+v", consumed.RetryRequested, consumed.PreparationFailure)
	}
	// Success clears exactly the record that was read.
	current := read()
	if ok, err := store.ClearProfilePreparationFailureCAS(ctx, current); err != nil || !ok || read().PreparationFailure != nil {
		t.Fatalf("clear=%v,%v", ok, err)
	}
	if ok, err := store.ClearProfilePreparationFailureCAS(ctx, current); err != nil || ok {
		t.Fatalf("second clear=%v,%v", ok, err)
	}
	// An edit that changes the target ends a record and fences older writers.
	current = read()
	if ok, err := store.RecordProfilePreparationFailureCAS(ctx, current, afterRetry, false); err != nil || !ok {
		t.Fatalf("record before edit=%v,%v", ok, err)
	}
	pinned := environment.Definition{Tools: []environment.ToolChoice{}, Services: []environment.ServiceChoice{{ID: "postgres", Selector: environment.Selector{Kind: environment.SelectExact, Version: "17.2"}}}}
	edited, err := store.UpdateEnvironmentProfileCAS(ctx, "owner", "failing", read().Revision, "failing", pinned, now)
	if err != nil || edited.PreparationFailure != nil || read().PreparationFailure != nil {
		t.Fatalf("edit kept the record: %+v %v", edited.PreparationFailure, err)
	}
	if ok, err := store.RecordProfilePreparationFailureCAS(ctx, current, second, false); err != nil || ok {
		t.Fatalf("pre-edit writer recorded=%v,%v", ok, err)
	}
	t.Log("profile-preparation-failure-record: PASS; fenced on revision, Retry and the read record; Retry consumed; cleared by success and by a target edit")
}
