//go:build integration

package mongodb

import (
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// The profile view joins service images to the release that admission
// authorizes, after either preparation projection: while a candidate with
// another service version is prepared beside a retained legacy release, and
// after a Latest target expired while the published release still admits.
func TestServiceImagesFollowTheAdmittedReleaseInEitherProjection(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	profile := environment.Profile{ID: "service-images-view", OwnerID: "owner", Name: "Service images view", Revision: 1,
		Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}},
			Services: []environment.ServiceChoice{{ID: "mongo", Selector: environment.Selector{Kind: environment.SelectLatest}, MongoMode: "standalone"}}},
		CreatedAt: now, UpdatedAt: now}
	if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	legacyMongo := environment.Service{ID: "mongo", Version: "7.0.29", Image: "docker.io/library/mongo@sha256:" + strings.Repeat("1", 64), MongoMode: "standalone"}
	candidateMongo := environment.Service{ID: "mongo", Version: "8.0.4", Image: "docker.io/library/mongo@sha256:" + strings.Repeat("2", 64), MongoMode: "standalone"}

	// A legacy release with MongoDB 7.0.29 serves sessions.
	base := localTestImage("sha256:" + strings.Repeat("a", 64))
	legacyImage := localTestImage("sha256:" + strings.Repeat("b", 64))
	selected := []environment.Tool{{ID: "go", Version: "1.19.13", Backend: "core:go"}}
	legacy := environment.Resolution{LocalImage: legacyImage, WorkspaceImage: legacyImage.ImageID, Platform: legacyImage.Platform,
		BaseImage: base.ImageID, BuildContract: environment.LegacyWorkspaceBuildContract, BuildInputDigest: strings.Repeat("c", 64),
		ResolvedAt: now, ValidUntil: now.Add(time.Hour), Tools: selected, Services: []environment.Service{legacyMongo}}
	legacy.WorkspaceBuildKey, legacy.EnvironmentFingerprint, _ = legacy.Identity()
	if ok, err := store.SetLegacyFixtureTarget(ctx, profile.ID, profile.Revision, legacy, now); err != nil || !ok {
		t.Fatalf("save legacy target: %t %v", ok, err)
	}
	if ok, err := store.PublishLegacyFixture(ctx, profile.ID, profile.Revision, legacy.EnvironmentFingerprint, legacy, now); err != nil || !ok {
		t.Fatalf("publish legacy release: %t %v", ok, err)
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(ctx, tools.Artifact{BuildKey: legacy.WorkspaceBuildKey,
		Kind: tools.ArtifactWorkspaceEnvironment, Status: tools.ArtifactReady, Platform: legacy.Platform, BaseImage: legacy.BaseImage,
		BuildInput: []byte("fixture"), BuildInputDigest: legacy.BuildInputDigest, LocalImage: legacy.LocalImage, Image: legacy.WorkspaceImage,
		Environment: &legacy, Generation: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}

	profile, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Its unit candidate freezes MongoDB 8.0.4; its Latest metadata is valid for an hour.
	input := artifact.ToolInputs{Tool: "go", Version: "1.19.13", Backend: "core:go", Platform: base.Platform}
	lock := strings.Repeat("d", 64)
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "unit", Policy: "fixture"}
	unit := artifact.ToolUnit{QueueKey: input.QueueKey(), InstallKey: input.InstalledKey(lock), EngineID: base.EngineID, AttemptID: "frozen-attempt",
		Volume: "pandbox-fixture-go", ManifestSHA256: strings.Repeat("e", 64),
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"go"}}}
	unit.Verification = verification.Key(unit.InstallKey)
	if err := store.EnsureToolUnit(ctx, tools.ToolUnitJob{Key: unit.QueueKey, Input: input, Verification: verification}, now); err != nil {
		t.Fatal(err)
	}
	target := environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform, ResolvedAt: now, ValidUntil: now.Add(time.Hour),
		Tools: selected, Services: []environment.Service{candidateMongo},
		Composition: &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(), Verification: verification, Keys: []string{unit.QueueKey}}}
	if target.WorkspaceBuildKey, target.EnvironmentFingerprint, err = target.Identity(); err != nil {
		t.Fatal(err)
	}
	if ok, e := store.SetToolCompositionDesired(ctx, profile, target, now); e != nil || !ok {
		t.Fatalf("save unit target: %t %v", ok, e)
	}

	// The live Worker has observed both digests.
	fingerprint := strings.Repeat("f", 64)
	if err := store.RecordWorkerState(ctx, tools.WorkerState{ID: tools.WorkerStateID, InstanceID: "worker-live", ConfigurationFingerprint: fingerprint, Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	observe := func(at time.Time) {
		t.Helper()
		if err := store.TouchWorkerHeartbeat(ctx, "worker-live", fingerprint, at); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordServiceImageReport(ctx, tools.ServiceImageReport{InstanceID: "worker-live", UpdatedAt: at, Images: []tools.ServiceImageObservation{
			{Service: "mongo", Version: candidateMongo.Version, Image: candidateMongo.Image, Platform: base.Platform, State: tools.ServiceImagePulling, ObservedAt: at},
			{Service: "mongo", Version: legacyMongo.Version, Image: legacyMongo.Image, Platform: base.Platform, State: tools.ServiceImageAvailable, ObservedAt: at},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	view := func(phase string, at time.Time, release string, want environment.Service, state string) {
		t.Helper()
		stored, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
		if err != nil {
			t.Fatal(err)
		}
		views, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{stored}, tools.ServiceConfig{}, at)
		if err != nil || len(views) != 1 {
			t.Fatalf("%s: %v", phase, err)
		}
		if got := views[0].DecideAdmission(at); got.State != environment.AdmissionAdmitted || got.ReleaseID != release {
			t.Fatalf("%s: fixture admission = %+v", phase, got)
		}
		images := views[0].ServiceImages
		if len(images) != 1 || images[0].Version != want.Version || images[0].Image != want.Image || images[0].State != state {
			t.Fatalf("%s: service images = %+v, want %s %s", phase, images, want.Version, state)
		}
	}

	observe(now)
	view("legacy release beside its candidate", now, legacy.ReleaseID(), legacyMongo, tools.ServiceImageAvailable)
	later := now.Add(2 * time.Hour)
	observe(later)
	view("legacy release after the candidate's Latest expired", later, legacy.ReleaseID(), legacyMongo, tools.ServiceImageAvailable)

	// The unit release with MongoDB 8.0.4 is published; then its Latest expires.
	job := tools.ToolUnitJob{Key: unit.QueueKey, Input: input, Verification: verification, FrozenDigest: lock, Published: &unit,
		Status: tools.ArtifactReady, Stage: "verified", CreatedAt: now, UpdatedAt: now}
	if _, err = store.toolUnits().ReplaceOne(ctx, bson.M{"_id": job.Key}, job); err != nil {
		t.Fatal(err)
	}
	target.Composition.Units = []artifact.ToolUnit{unit}
	if ok, e := store.PublishToolComposition(ctx, profile, target, now); e != nil || !ok {
		t.Fatalf("publish unit release: %t %v", ok, e)
	}
	observe(now)
	view("published unit release", now, target.ReleaseID(), candidateMongo, tools.ServiceImagePulling)
	observe(later)
	view("published unit release after its Latest expired", later, target.ReleaseID(), candidateMongo, tools.ServiceImagePulling)
}
