//go:build integration

package mongodb

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestCreateWaitsAfterPublishedUnitIsReplacedDespiteLegacyReady(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	profile := environment.Profile{ID: "rollout-admission", OwnerID: "owner", Name: "Rollout admission", Revision: 1,
		Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}}},
		CreatedAt:  now, UpdatedAt: now}
	if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	base := localTestImage("sha256:" + strings.Repeat("a", 64))
	legacyImage := localTestImage("sha256:" + strings.Repeat("b", 64))
	selected := []environment.Tool{{ID: "go", Version: "1.19.13", Backend: "core:go"}}
	legacy := environment.Resolution{LocalImage: legacyImage, WorkspaceImage: legacyImage.ImageID, Platform: legacyImage.Platform,
		BaseImage: base.ImageID, BuildContract: environment.LegacyWorkspaceBuildContract, BuildInputDigest: strings.Repeat("c", 64), ResolvedAt: now, ValidUntil: now.Add(time.Hour), Tools: selected}
	legacy.WorkspaceBuildKey, legacy.EnvironmentFingerprint, _ = legacy.Identity()
	if ok, err := store.SetLegacyFixtureTarget(ctx, profile.ID, profile.Revision, legacy, now); err != nil || !ok {
		t.Fatalf("save legacy target: %t %v", ok, err)
	}
	if ok, err := store.PublishLegacyFixture(ctx, profile.ID, profile.Revision, legacy.EnvironmentFingerprint, legacy, now); err != nil || !ok {
		t.Fatalf("publish legacy release: %t %v", ok, err)
	}
	legacyArtifact := tools.Artifact{BuildKey: legacy.WorkspaceBuildKey, Kind: tools.ArtifactWorkspaceEnvironment, Status: tools.ArtifactReady,
		Platform: legacy.Platform, BaseImage: legacy.BaseImage, BuildInput: []byte("fixture"), BuildInputDigest: legacy.BuildInputDigest,
		LocalImage: legacy.LocalImage, Image: legacy.WorkspaceImage, Environment: &legacy, Generation: 1, CreatedAt: now, UpdatedAt: now}
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(ctx, legacyArtifact); err != nil {
		t.Fatal(err)
	}
	const legacyFailure = "prior diagnostic"
	if _, err := store.profileCollection().UpdateByID(ctx, profile.ID, bson.M{"$set": bson.M{"failure": legacyFailure}}); err != nil {
		t.Fatal(err)
	}
	profile, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
	if err != nil || profile.DecideAdmission(now).ReleaseID != legacy.ReleaseID() {
		t.Fatalf("legacy Ready did not serve the upgrade window: %+v %v", profile.DecideAdmission(now), err)
	}

	input := artifact.ToolInputs{Tool: "go", Version: "1.19.13", Backend: "core:go", Platform: base.Platform}
	lock := strings.Repeat("d", 64)
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "unit", Policy: "fixture"}
	unit := artifact.ToolUnit{QueueKey: input.QueueKey(), InstallKey: input.InstalledKey(lock), EngineID: base.EngineID, AttemptID: "frozen-attempt",
		Volume: "pandbox-fixture-go", ManifestSHA256: strings.Repeat("e", 64),
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"go"}}}
	unit.Verification = verification.Key(unit.InstallKey)
	job := tools.ToolUnitJob{Key: unit.QueueKey, Input: input, Verification: verification, FrozenDigest: lock, Published: &unit,
		Status: tools.ArtifactReady, Stage: "verified", CreatedAt: now, UpdatedAt: now}
	if err = store.EnsureToolUnit(ctx, tools.ToolUnitJob{Key: unit.QueueKey, Input: input, Verification: verification}, now); err != nil {
		t.Fatal(err)
	}
	target := environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform, ResolvedAt: now, ValidUntil: now.Add(time.Hour), Tools: selected,
		Composition: &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(), Verification: verification, Keys: []string{unit.QueueKey}}}
	target.WorkspaceBuildKey, target.EnvironmentFingerprint, err = target.Identity()
	if err != nil {
		t.Fatal(err)
	}
	if ok, e := store.SetToolCompositionDesired(ctx, profile, target, now); e != nil || !ok {
		t.Fatalf("save unit target: %t %v", ok, e)
	}
	assertLegacyState := func(phase string) environment.Profile {
		t.Helper()
		stored, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
		if err != nil || stored.Status != "ready" || stored.Failure != legacyFailure || stored.UnitDesired == nil || stored.UnitReady != nil {
			t.Fatalf("%s changed the previous Manager's stored status or failure: %s / %q (%v)", phase, stored.Status, stored.Failure, err)
		}
		pending, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
		if err != nil || pending.DecideAdmission(now).ReleaseID != legacy.ReleaseID() {
			t.Fatalf("%s hid the verified legacy release: %+v %v", phase, pending.DecideAdmission(now), err)
		}
		return stored
	}
	pending := assertLegacyState("in progress")
	if decision := pending.DecideAdmission(legacy.ValidUntil); decision.ReleaseID != legacy.ReleaseID() || decision.MetadataFresh {
		t.Fatalf("catalog expiry hid the verified release during the first rollout: %+v", decision)
	}
	claim, ok, err := store.ClaimToolUnit(ctx, tools.ToolUnitDemand([]environment.Profile{pending}), tools.UnitFreeze, "rollout", now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim the first unit: %t %v", ok, err)
	}
	if applied, err := store.FailToolUnit(ctx, claim, tools.Failure{Class: tools.FailureCompatibility, Code: "unit_probe_incompatible"}, true, now); err != nil || !applied {
		t.Fatalf("record first unit failure: %t %v", applied, err)
	}
	failed := assertLegacyState("failed")
	views, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{failed}, tools.ServiceConfig{}, now)
	if err != nil || len(views) != 1 || views[0].Preparation.State != "failed" || views[0].DecideAdmission(now).ReleaseID != legacy.ReleaseID() {
		t.Fatalf("unit failure must be visible without losing legacy admission: %+v %v", views, err)
	}
	if _, err = store.toolUnits().ReplaceOne(ctx, bson.M{"_id": job.Key}, job); err != nil {
		t.Fatal(err)
	}
	target.Composition.Units = []artifact.ToolUnit{unit}
	if ok, e := store.PublishToolComposition(ctx, profile, target, now); e != nil || !ok {
		t.Fatalf("publish unit release: %t %v", ok, e)
	}
	raw, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
	if err != nil || raw.Status != "ready" || raw.Failure != legacyFailure || raw.UnitReady == nil {
		t.Fatalf("publication changed the predecessor's stored status or diagnostic: %+v %v", raw, err)
	}
	published, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
	if err != nil || published.DecideAdmission(now).ReleaseID != target.ReleaseID() {
		t.Fatalf("published unit did not take over admission: %+v %v", published.DecideAdmission(now), err)
	}
	if _, err := store.toolUnits().UpdateByID(ctx, job.Key, bson.M{"$set": bson.M{"published.attempt_id": "replacement-attempt"}}); err != nil {
		t.Fatal(err)
	}

	sessions, err := session.NewService(store, &lastTabSandboxRuntime{}, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetEnvironmentProfiles(store)
	const operation = "create-after-unit-replacement"
	_, err = sessions.Create(ctx, session.CreateRequest{OwnerID: profile.OwnerID, ProfileID: profile.ID, ProfileRevision: profile.Revision,
		IdempotencyKey: operation, LaunchMode: session.LaunchHeadless})
	var preparation *session.EnvironmentPreparationError
	if !errors.As(err, &preparation) || preparation.Profile.Status != "preparing" ||
		preparation.Profile.Admission == nil || preparation.Profile.Admission.State != environment.AdmissionWaiting {
		t.Fatalf("revision-only Create did not wait after replacement: %+v %v", preparation, err)
	}
	if _, err = store.SessionByIdempotencyKey(ctx, operation); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("blocked Create left a session intent: %v", err)
	}
	stored, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
	if err != nil || stored.UnitReady == nil || stored.Ready == nil || stored.Ready.ReleaseID() != legacy.ReleaseID() {
		t.Fatalf("rollback data was changed: %v", err)
	}
	projected, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{stored}, tools.ServiceConfig{}, now)
	if err != nil || len(projected) != 1 || projected[0].DecideAdmission(now).State != environment.AdmissionWaiting {
		t.Fatalf("public projection advertised the legacy release: %+v %v", projected, err)
	}
	saved, err := store.Artifact(ctx, legacyArtifact.BuildKey)
	if err != nil || saved.Status != tools.ArtifactReady || saved.LocalImage != legacy.LocalImage {
		t.Fatalf("legacy artifact was not preserved for rollback: %+v %v", saved, err)
	}
}

func TestPublishedEnvironmentSurvivesDiscoveryFailureAndStaleFailureCAS(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	p := environment.Profile{ID: "release-profile", OwnerID: "owner", Name: "Release", Revision: 1, Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectLatest}}}, Services: []environment.ServiceChoice{}}, CreatedAt: now, UpdatedAt: now}
	if err := s.CreateEnvironmentProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	r := environment.Resolution{ResolvedAt: now, ValidUntil: now.Add(time.Hour), Platform: "linux/amd64", BuildContract: environment.LegacyWorkspaceBuildContract, BaseImage: "base", BuildInputDigest: strings.Repeat("a", 64), Tools: []environment.Tool{{ID: "codex", Version: "1"}}, Services: []environment.Service{}, WorkspaceImage: "sha256:" + strings.Repeat("a", 64)}
	r.LocalImage = localTestImage(r.WorkspaceImage)
	r.WorkspaceBuildKey, r.EnvironmentFingerprint, _ = r.Identity()
	if ok, err := s.SetLegacyFixtureTarget(ctx, p.ID, 1, r, now); err != nil || !ok {
		t.Fatalf("desired %v %v", ok, err)
	}
	before, err := s.EnvironmentProfile(ctx, p.OwnerID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.PublishLegacyFixture(ctx, p.ID, 1, r.EnvironmentFingerprint, r, now); err != nil || !ok {
		t.Fatalf("publish %v %v", ok, err)
	}
	// Same millisecond and unchanged fingerprint: epoch must still fence old failure.
	if ok, err := s.failLegacyFixtureResolution(ctx, before, "old failure", now); err != nil || ok {
		t.Fatalf("stale failure applied %v %v", ok, err)
	}
	current, err := s.EnvironmentProfile(ctx, p.OwnerID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	later := now.Add(2 * time.Hour)
	if ok, err := s.failLegacyFixtureResolution(ctx, current, "discovery unavailable", later); err != nil || !ok {
		t.Fatalf("failure %v %v", ok, err)
	}
	current, err = s.EnvironmentProfile(ctx, p.OwnerID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Ready == nil || current.Ready.ReleaseID() != r.ReleaseID() || !current.ReadyForCreate(later) || current.Status != "failed" {
		t.Fatalf("lost publication: %+v", current)
	}
	if ok, err := s.failLegacyFixtureResolution(ctx, current, current.Failure, later.Add(time.Minute)); err != nil || ok {
		t.Fatalf("repeated failure moved the Retry timestamp: %t %v", ok, err)
	}
	repeated, err := s.EnvironmentProfile(ctx, p.OwnerID, p.ID)
	if err != nil || !repeated.UpdatedAt.Equal(later) {
		t.Fatalf("repeated failure changed updated_at: %v %v", repeated.UpdatedAt, err)
	}
	// An image record must exist and remain ready; historical ready alone is insufficient.
	admitted, err := s.EnvironmentProfileForAdmission(ctx, p.OwnerID, p.ID)
	if err != nil || admitted.ReadyForCreate(later) {
		t.Fatalf("absent artifact admitted: %+v %v", admitted, err)
	}
	// Use raw fixture insert to isolate admission from external image building.
	a := tools.Artifact{BuildKey: r.WorkspaceBuildKey, Kind: tools.ArtifactWorkspaceEnvironment, Status: tools.ArtifactReady, Platform: r.Platform, BaseImage: r.BaseImage, BuildInput: []byte("fixture"), BuildInputDigest: r.BuildInputDigest, LocalImage: r.LocalImage, Image: r.WorkspaceImage, Environment: &r, Generation: 1, CreatedAt: now, UpdatedAt: now}
	if _, err := s.database.Collection(ToolArtifactsCollection).InsertOne(ctx, a); err != nil {
		t.Fatal(err)
	}
	admitted, err = s.EnvironmentProfileForAdmission(ctx, p.OwnerID, p.ID)
	if err != nil || !admitted.ReadyForCreate(later) {
		t.Fatalf("verified artifact not admitted: %+v %v", admitted, err)
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"status": tools.ArtifactFailed}}); err != nil {
		t.Fatal(err)
	}
	admitted, err = s.EnvironmentProfileForAdmission(ctx, p.OwnerID, p.ID)
	if err != nil || admitted.ReadyForCreate(later) {
		t.Fatalf("revoked artifact admitted: %+v %v", admitted, err)
	}
}

func TestLegacyReadyRequiresPredecessorBuildContract(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	p := environment.Profile{ID: "contract-profile", OwnerID: "owner", Name: "Contract", Revision: 1, Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1"}}}, Services: []environment.ServiceChoice{}}, CreatedAt: now, UpdatedAt: now}
	if err := s.CreateEnvironmentProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	r := environment.Resolution{ResolvedAt: now, Platform: "linux/amd64", BuildContract: environment.LegacyWorkspaceBuildContract, BaseImage: "base", BuildInputDigest: strings.Repeat("a", 64), Tools: []environment.Tool{{ID: "codex", Version: "1"}}, Services: []environment.Service{}, WorkspaceImage: "sha256:" + strings.Repeat("c", 64)}
	r.LocalImage = localTestImage(r.WorkspaceImage)
	r.WorkspaceBuildKey, r.EnvironmentFingerprint, _ = r.Identity()
	if ok, err := s.SetLegacyFixtureTarget(ctx, p.ID, 1, r, now); err != nil || !ok {
		t.Fatalf("desired %v %v", ok, err)
	}
	if ok, err := s.PublishLegacyFixture(ctx, p.ID, 1, r.EnvironmentFingerprint, r, now); err != nil || !ok {
		t.Fatalf("publish %v %v", ok, err)
	}
	a := tools.Artifact{BuildKey: r.WorkspaceBuildKey, Kind: tools.ArtifactWorkspaceEnvironment, Status: tools.ArtifactReady, Platform: r.Platform, BaseImage: r.BaseImage, BuildInput: []byte("fixture"), BuildInputDigest: r.BuildInputDigest, LocalImage: r.LocalImage, Image: r.WorkspaceImage, Environment: &r, Generation: 1, CreatedAt: now, UpdatedAt: now}
	if _, err := s.database.Collection(ToolArtifactsCollection).InsertOne(ctx, a); err != nil {
		t.Fatal(err)
	}
	// Both the obsolete Ready and its artifact are internally consistent. A
	// failed legacy rebuild must neither revive it nor reject unit preparation.
	obsolete := r
	obsolete.BuildContract = "previous-contract"
	obsolete.WorkspaceBuildKey, obsolete.EnvironmentFingerprint, _ = obsolete.Identity()
	a.BuildKey, a.Environment = obsolete.WorkspaceBuildKey, &obsolete
	if _, err := s.database.Collection(ToolArtifactsCollection).InsertOne(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, releaseID string
		ready           environment.Resolution
	}{
		{"predecessor", r.ReleaseID(), r},
		{"obsolete", "", obsolete},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := s.profileCollection().UpdateByID(ctx, p.ID, bson.M{"$set": bson.M{
				"ready": test.ready, "status": "failed", "failure": "legacy build failed",
			}}); err != nil {
				t.Fatal(err)
			}
			assertRevisionOnlyAdmission(t, ctx, s, p, "legacy-contract-"+test.name, test.releaseID)
		})
	}
}

func TestUnchangedUnitPublicationKeepsLegacyStatus(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	base := localTestImage("sha256:" + strings.Repeat("a", 64))
	for _, state := range []string{"preparing", "failed", "ready"} {
		t.Run(state, func(t *testing.T) {
			p := environment.Profile{ID: state, OwnerID: "owner", Name: state, Revision: 1, CreatedAt: now, UpdatedAt: now,
				Definition: environment.Definition{Services: []environment.ServiceChoice{{ID: "redis", Selector: environment.Selector{Kind: environment.SelectLatest}}}}}
			if err := s.CreateEnvironmentProfile(ctx, p); err != nil {
				t.Fatal(err)
			}
			failure := ""
			if state == "failed" {
				failure = "previous Worker could not build this definition"
			}
			if state != "preparing" {
				if _, err := s.profileCollection().UpdateByID(ctx, p.ID, bson.M{"$set": bson.M{"status": state, "failure": failure}}); err != nil {
					t.Fatal(err)
				}
			}
			release := environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform, ResolvedAt: now,
				ValidUntil:  now.Add(time.Minute),
				Services:    []environment.Service{{ID: "redis", Version: "7.4", Image: "docker.io/library/redis@sha256:" + strings.Repeat("b", 64), PlatformDigest: "sha256:" + strings.Repeat("c", 64)}},
				Composition: &environment.ToolComposition{Definition: p.Definition.PublicationDefinition(), Verification: artifact.ToolUnitVerification{Base: base, Runtime: "unit", Policy: "fixture"}}}
			release.WorkspaceBuildKey, release.EnvironmentFingerprint, _ = release.Identity()
			if ok, err := s.SetToolCompositionDesired(ctx, p, release, now); err != nil || !ok {
				t.Fatalf("set unit target: %t %v", ok, err)
			}
			if ok, err := s.PublishToolComposition(ctx, p, release, now); err != nil || !ok {
				t.Fatalf("publish unit release: %t %v", ok, err)
			}
			stored, err := s.EnvironmentProfile(ctx, p.OwnerID, p.ID)
			if err != nil || stored.Status != state || stored.Failure != failure || stored.UnitReady == nil {
				t.Fatalf("publication changed the stored legacy fields: %+v %v", stored, err)
			}
			view, err := s.ProjectEnvironmentProfiles(ctx, []environment.Profile{stored}, tools.ServiceConfig{}, now)
			if err != nil || len(view) != 1 || view[0].Status != "ready" || view[0].Failure != "" || view[0].DecideAdmission(now).ReleaseID != release.ReleaseID() {
				t.Fatalf("public state did not follow the unit release: %+v %v", view, err)
			}
			expired, err := s.ProjectEnvironmentProfiles(ctx, []environment.Profile{stored}, tools.ServiceConfig{}, now.Add(time.Hour))
			if err != nil || len(expired) != 1 || expired[0].Admission == nil || expired[0].Admission.ReleaseID != release.ReleaseID() {
				t.Fatalf("catalog expiry withdrew the published release: %+v %v", expired, err)
			}
			assertNoLegacyPreparationFailure(t, expired[0])
		})
	}
}

func TestScheduledCatalogRecoveryCoalescesAfterRestart(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	key := tools.ServiceConfig{}.ComponentKey("tools", "codex")
	initial := requestCatalog(t, s, ctx, key, tools.CatalogRequest{Action: "ensure", Exact: "2"}, now)
	sibling := key
	sibling.ID = "claude"
	for i := int64(1); i <= 8; i++ {
		claim := claimCatalog(t, s, ctx, key, "worker", now)
		if i == 1 {
			requestCatalog(t, s, ctx, sibling, tools.CatalogRequest{Action: "ensure"}, now)
		}
		if ok, err := s.FailComponentCatalog(ctx, claim, tools.CatalogFailure{Code: "subprocess_failed", Retryable: true, RetryAfter: time.Second}, now); err != nil || !ok {
			t.Fatal(ok, err)
		}
		c := readCatalog(t, s, ctx, key)
		if c.Refresh.Phase != tools.CatalogRetryWait || c.Refresh.NextAttemptAt == nil || c.Refresh.Failures != i || c.Refresh.Generation != initial.Refresh.Generation {
			t.Fatalf("source failure became a terminal or new operation: %+v", c.Refresh)
		}
		if _, ok, err := s.ClaimComponentCatalog(ctx, "early", key.Source, now, time.Minute); ok || err != nil {
			t.Fatalf("same source continued during its shared wait: %t %v", ok, err)
		}
		if i != 8 {
			now = *c.Refresh.NextAttemptAt
		}
	}
	waiting := readCatalog(t, s, ctx, key)
	due := *waiting.Refresh.NextAttemptAt
	if due.Sub(now) != time.Hour {
		t.Fatalf("long outage did not reach the one-hour delay: %s", due.Sub(now))
	}
	healthy := tools.ServiceConfig{}.ComponentKey("services", "redis")
	requestCatalog(t, s, ctx, healthy, tools.CatalogRequest{Action: "ensure"}, now)
	if _, claimed, err := s.ClaimComponentCatalog(ctx, "healthy", healthy.Source, now, time.Minute); !claimed || err != nil {
		t.Fatalf("paused source blocked another provider: %t %v", claimed, err)
	}
	restarted, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close(context.Background())
	unchanged := requestCatalog(t, restarted, ctx, key, tools.CatalogRequest{Action: "ensure", Exact: "2"}, due.Add(-time.Millisecond))
	if unchanged.Refresh.Generation != initial.Refresh.Generation || unchanged.Refresh.NextAttemptAt == nil || !unchanged.Refresh.NextAttemptAt.Equal(due) {
		t.Fatal("restart or ensure moved the persisted wait")
	}
	var wg sync.WaitGroup
	results := make(chan tools.ComponentCatalog, 12)
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, claimed, err := restarted.ClaimComponentCatalog(ctx, "recovered-worker", key.Source, due, time.Minute)
			if claimed {
				results <- c
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(results) != 1 {
		t.Fatalf("got %d source probes after restart", len(results))
	}
	claim := <-results
	if claim.ID != initial.ID || claim.Refresh.Generation != initial.Refresh.Generation || claim.Refresh.Continuation.Exact != "2" {
		t.Fatalf("retry lost the original lookup: %+v", claim.Refresh)
	}
	release := tools.ComponentRelease{Version: "2", SourceIdentity: "codex@2"}
	if ok, err := restarted.PublishComponentCatalogChunk(ctx, claim, tools.CatalogChunk{Releases: []tools.ComponentRelease{release}, Complete: true, ExactOnly: true}, due); err != nil || !ok {
		t.Fatal(ok, err)
	}
	recovered := readCatalog(t, restarted, ctx, key)
	if recovered.Refresh.Phase != tools.CatalogIdle || recovered.Refresh.Failures != 0 || len(recovered.Releases) != 1 {
		t.Fatalf("not recovered %+v", recovered)
	}
	if next, ok, err := restarted.ClaimComponentCatalog(ctx, "next", key.Source, due, time.Minute); !ok || err != nil || next.Key != sibling {
		t.Fatalf("successful source probe did not release the other component: %t %v", ok, err)
	}
}

func TestRevisionOnlyCreateUsesProfileAdmissionForEdits(t *testing.T) {
	for _, test := range []struct {
		name    string
		stamped bool
	}{
		{"pending edit on a published definition", true},
		{"in-place edit without a published definition", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, ctx := openCandidateStore(t)
			now := time.Now().UTC().Truncate(time.Millisecond)
			f := candidateFixture{store: store, ctx: ctx, now: now, owner: "owner"}
			profile, previousRelease := f.published(t, "edited")
			base := profile.Ready.LocalImage
			verification := artifact.ToolUnitVerification{Base: base, Runtime: "unit", Policy: "fixture"}
			target := func(definition environment.Definition, at time.Time) environment.Resolution {
				r := environment.Resolution{WorkspaceImage: base.ImageID, LocalImage: base, Platform: base.Platform, ResolvedAt: at,
					Composition: &environment.ToolComposition{Definition: definition.PublicationDefinition(), Verification: verification}}
				r.WorkspaceBuildKey, r.EnvironmentFingerprint, _ = r.Identity()
				return r
			}
			if ok, err := store.SetToolCompositionDesired(ctx, profile, target(profile.Definition, now), now); err != nil || !ok {
				t.Fatalf("set first unit target: %t %v", ok, err)
			}
			update := bson.M{"$set": bson.M{"frozen_input": []byte("legacy frozen input")}}
			if !test.stamped {
				update["$unset"] = bson.M{"published_definition": ""}
			}
			if _, err := store.profileCollection().UpdateByID(ctx, profile.ID, update); err != nil {
				t.Fatal(err)
			}
			if !test.stamped {
				loaded, err := store.EnvironmentProfileForAdmission(ctx, f.owner, profile.ID)
				if err != nil || loaded.ReadyForCreate(now) {
					t.Fatalf("old unstamped release was selectable before editing: %+v %v", loaded.Admission, err)
				}
			}
			definition := withNode(profile.Definition, node24)
			edited := f.update(t, profile.ID, profile.Revision, profile.Name, definition)
			assertCleared := func(stored environment.Profile) {
				t.Helper()
				if stored.Status != "preparing" || stored.Desired != nil || len(stored.FrozenInput) != 0 ||
					stored.PublishedDefinition == definition.PublicationDefinition() || stored.Ready == nil || stored.Ready.ReleaseID() != previousRelease {
					t.Fatalf("definition edit kept the old candidate proof or changed the rollback image: %+v", stored)
				}
			}
			assertCleared(f.read(t, profile.ID))
			if got := nodeSelector(edited.TargetDefinition()).Version; got != "24" || (edited.PendingDefinition != nil) != test.stamped {
				t.Fatalf("saved edit: %+v", edited)
			}
			want := ""
			if test.stamped {
				want = previousRelease
			}
			assertRevisionOnlyAdmission(t, ctx, store, edited, "create-before-edited-profile-publishes", want)
			if test.stamped {
				// Publication promotes the new definition while retaining only
				// the old image binding for rollback and saved sessions.
				next := target(definition, now.Add(time.Second))
				if ok, err := store.SetToolCompositionDesired(ctx, edited, next, next.ResolvedAt); err != nil || !ok {
					t.Fatalf("set candidate target: %t %v", ok, err)
				}
				if ok, err := store.PublishToolComposition(ctx, edited, next, next.ResolvedAt); err != nil || !ok {
					t.Fatalf("publish candidate: %t %v", ok, err)
				}
				published := f.read(t, profile.ID)
				assertCleared(published)
				if published.PendingDefinition != nil || nodeSelector(published.Definition).Version != "24" || !published.ReadyForCreate(now) {
					t.Fatalf("publication did not promote the candidate: %+v", published)
				}
			}
		})
	}
}

type profileAdmissionRuntime struct{ appRuntime.SandboxRuntime }

func (profileAdmissionRuntime) VerifyLocalImage(context.Context, artifact.LocalImage) error {
	return nil
}

// Exercise the GET projection and Create up to the durable admission boundary.
// The fixture leaves provisioning to the physical rollback test.
func assertRevisionOnlyAdmission(t *testing.T, ctx context.Context, store *Store, profile environment.Profile, key, release string) {
	t.Helper()
	project := func(ctx context.Context, rows []environment.Profile, now time.Time) ([]environment.Profile, error) {
		return store.ProjectEnvironmentProfiles(ctx, rows, tools.ServiceConfig{}, now)
	}
	stored, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := project(ctx, []environment.Profile{stored}, time.Now())
	if err != nil || len(view) != 1 || view[0].Admission == nil || view[0].Admission.ReleaseID != release || view[0].Failure != "" {
		t.Fatalf("unexpected GET projection for release %q: %+v %v", release, view, err)
	}
	sessions, err := session.NewService(store, profileAdmissionRuntime{}, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetEnvironmentProfiles(store, project)
	created, createErr := sessions.Create(ctx, session.CreateRequest{OwnerID: profile.OwnerID, ProfileID: profile.ID, ProfileRevision: profile.Revision, IdempotencyKey: key})
	intent, readErr := store.SessionByIdempotencyKey(ctx, key)
	if release != "" {
		assertNoLegacyPreparationFailure(t, view[0])
		if view[0].Admission.State != environment.AdmissionAdmitted || created.ReleaseID != release || readErr != nil || intent.ReleaseID != release {
			t.Fatalf("revision-only Create did not freeze the release shown by GET: %+v %+v %v %v", created, intent, createErr, readErr)
		}
		return
	}
	var preparation *session.EnvironmentPreparationError
	if view[0].Admission.State != environment.AdmissionWaiting || !errors.As(createErr, &preparation) ||
		preparation.Profile.Admission == nil || preparation.Profile.Admission.State != view[0].Admission.State ||
		preparation.Profile.Failure != "" || !errors.Is(readErr, session.ErrNotFound) {
		t.Fatalf("revision-only Create did not wait with GET or left a sandbox intent: %+v %v %v", preparation, createErr, readErr)
	}
}

func assertNoLegacyPreparationFailure(t *testing.T, profile environment.Profile) {
	t.Helper()
	p := profile.Preparation
	if p == nil || p.State == "failed" || p.Reason == "legacy build failed" ||
		p.Reason == "previous Worker could not build this definition" || p.CanRetry {
		t.Fatalf("admitted profile exposes obsolete preparation failure or Retry: %+v", p)
	}
}
