//go:build integration

package mongodb

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// A profile's last-start mark comes from the viewer's own sandboxes of the
// admitted release only: another user's newer launch of the same profile (as
// on the shared Default) and a launch of an older release do not show, and
// the read examines no more than the viewer's sandboxes of that release. The
// read never looks at the profile's owner, only at the viewer.
func TestServiceStartMarksReadOnlyTheViewersLaunchesOfTheRelease(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	reserved := creationIntent("service-history")
	reserved.OwnerID = "viewer"
	requireReservation(t, store, ctx, reserved)
	now := time.Now().UTC().Truncate(time.Millisecond)
	profile := environment.Profile{ID: "service-start-marks", OwnerID: "viewer", Name: "Service start marks", Revision: 1,
		Definition: environment.Definition{Services: []environment.ServiceChoice{{ID: "mongo", Selector: environment.Selector{Kind: environment.SelectExact, Version: "8.0.29"}, MongoMode: "standalone"}}},
		CreatedAt:  now, UpdatedAt: now}
	if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	mongo := environment.Service{ID: "mongo", Version: "8.0.29", Image: "docker.io/library/mongo@sha256:" + strings.Repeat("1", 64), MongoMode: "standalone"}
	image := localTestImage("sha256:" + strings.Repeat("b", 64))
	release := environment.Resolution{LocalImage: image, WorkspaceImage: image.ImageID, Platform: image.Platform,
		BaseImage: "sha256:" + strings.Repeat("a", 64), BuildContract: environment.LegacyWorkspaceBuildContract, BuildInputDigest: strings.Repeat("c", 64),
		ResolvedAt: now, ValidUntil: now.Add(time.Hour), Services: []environment.Service{mongo}}
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, _ = release.Identity()
	if ok, err := store.SetLegacyFixtureTarget(ctx, profile.ID, profile.Revision, release, now); err != nil || !ok {
		t.Fatalf("save target: %t %v", ok, err)
	}
	if ok, err := store.PublishLegacyFixture(ctx, profile.ID, profile.Revision, release.EnvironmentFingerprint, release, now); err != nil || !ok {
		t.Fatalf("publish release: %t %v", ok, err)
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(ctx, tools.Artifact{BuildKey: release.WorkspaceBuildKey,
		Kind: tools.ArtifactWorkspaceEnvironment, Status: tools.ArtifactReady, Platform: release.Platform, BaseImage: release.BaseImage,
		BuildInput: []byte("fixture"), BuildInputDigest: release.BuildInputDigest, LocalImage: release.LocalImage, Image: release.WorkspaceImage,
		Environment: &release, Generation: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	older := release
	older.EnvironmentFingerprint = strings.Repeat("9", 64)

	insert := func(id, owner, profileID string, resolution environment.Resolution, created time.Time, step session.FrozenServiceStep) {
		t.Helper()
		record := session.Record{ID: id, OwnerID: owner, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64),
			LaunchMode: session.LaunchInteractive, Capabilities: []string{}, SandboxImage: "sha256:fixture", Status: session.StateReady,
			ProfileID: profileID, ReleaseID: resolution.ReleaseID(), Environment: &resolution,
			Lifecycle: session.NewLifecycle(id, created), CreatedAt: created, UpdatedAt: created}
		record.Lifecycle.Provision.Spec.ServiceSteps = []session.FrozenServiceStep{step}
		if _, outcome, err := store.InsertSessionIntentRecord(ctx, record, 0); err != nil || outcome != session.LifecycleApplied {
			t.Fatalf("insert %s: %v %v", id, outcome, err)
		}
	}
	exit := 1
	exitedAt, startedAt := now.Add(-2*time.Minute), now.Add(-30*time.Second)
	insert("viewer-launch", "viewer", profile.ID, release, now.Add(-3*time.Minute), session.FrozenServiceStep{ID: "mongo", Health: "degraded",
		StartFailure: &session.ServiceStartFailure{Stage: session.ServiceExited, ReasonCode: "service_exited", ExitCode: &exit, Message: "private log line", At: exitedAt}})
	// Earlier launches of the release by the viewer, more than one read takes.
	for index := range session.ServiceStartSessions {
		earlier := now.Add(-time.Hour - time.Duration(index)*time.Minute)
		insert(fmt.Sprintf("viewer-earlier-%d", index), "viewer", profile.ID, release, earlier, session.FrozenServiceStep{ID: "mongo", Ready: true, Health: "ready", StartedAt: &earlier})
	}
	insert("other-user-launch", "other", profile.ID, release, now.Add(-time.Minute), session.FrozenServiceStep{ID: "mongo", Ready: true, Health: "ready", StartedAt: &startedAt})
	// More late launches of an older release than one read takes.
	for index := range session.ServiceStartSessions + 1 {
		insert(fmt.Sprintf("older-release-late-%d", index), "viewer", profile.ID, older, now.Add(-time.Duration(index)*time.Second), session.FrozenServiceStep{ID: "mongo", Ready: true, Health: "ready", StartedAt: &now})
	}
	for index := range 8 {
		insert(fmt.Sprintf("viewer-other-profile-%d", index), "viewer", "another-profile", release, now.Add(-time.Duration(index)*time.Second), session.FrozenServiceStep{ID: "mongo"})
	}

	stored, err := store.EnvironmentProfile(ctx, "viewer", profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{stored}, tools.ServiceConfig{}, now)
	if err != nil || len(projected) != 1 || len(projected[0].ServiceImages) != 1 {
		t.Fatalf("fixture projection: %+v %v", projected, err)
	}
	mark := func(viewer string) *environment.ServiceStartMark {
		t.Helper()
		marked, err := store.AttachServiceStarts(ctx, viewer, projected, now)
		if err != nil {
			t.Fatal(err)
		}
		return marked[0].ServiceImages[0].LastStart
	}
	// The viewer's read is profiled: one index range of the viewer's newest
	// sandboxes of this release, at most ServiceStartSessions of them.
	if err := store.database.RunCommand(ctx, bson.D{{Key: "profile", Value: 2}}).Err(); err != nil {
		t.Fatal(err)
	}
	got := mark("viewer")
	if err := store.database.RunCommand(ctx, bson.D{{Key: "profile", Value: 0}}).Err(); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Outcome != session.ServiceStartFailed || got.Stage != session.ServiceExited ||
		got.ExitCode == nil || *got.ExitCode != 1 || !got.At.Equal(exitedAt) {
		t.Fatalf("viewer mark = %+v", got)
	}
	var read struct {
		PlanSummary  string `bson:"planSummary"`
		DocsExamined int64  `bson:"docsExamined"`
		KeysExamined int64  `bson:"keysExamined"`
		Returned     int64  `bson:"nreturned"`
		SortStage    bool   `bson:"hasSortStage"`
	}
	if err := store.database.Collection("system.profile").FindOne(ctx, bson.M{"ns": store.database.Name() + "." + SessionsCollection, "command.filter.owner_id": "viewer"}).Decode(&read); err != nil {
		t.Fatal(err)
	}
	if read.PlanSummary != "IXSCAN { owner_id: 1, profile_id: 1, release_id: 1, created_at: -1 }" || read.SortStage ||
		read.Returned != session.ServiceStartSessions || read.DocsExamined != session.ServiceStartSessions || read.KeysExamined > session.ServiceStartSessions+1 {
		t.Fatalf("the mark read is not one bounded index range: %+v", read)
	}
	// Newer failures in sandboxes where Retry is not open (failed, deleted,
	// being deleted) mark nothing: the read projects what tells them apart.
	deletions := map[string]bson.M{
		"viewer-failed":         {"status": session.StateFailed},
		"viewer-deleted":        {"status": session.StateDeleted},
		"viewer-delete-pending": {"lifecycle.pending_delete": bson.M{"operation_id": "delete-1", "force": false, "requested_at": now}},
		"viewer-deleting":       {"lifecycle.delete": bson.M{"operation_id": "delete-2", "force": false, "step": "delete_resources"}},
	}
	for id, change := range deletions {
		code := 2
		insert(id, "viewer", profile.ID, release, now.Add(-time.Minute), session.FrozenServiceStep{ID: "mongo", Health: "degraded",
			StartFailure: &session.ServiceStartFailure{Stage: session.ServiceExited, ReasonCode: "service_exited", ExitCode: &code, Message: "deleted", At: now.Add(-40 * time.Second)}})
		if _, err := store.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": change}); err != nil {
			t.Fatalf("mark %s deleted: %v", id, err)
		}
	}
	if got := mark("viewer"); got == nil || got.Outcome != session.ServiceStartFailed || got.ExitCode == nil || *got.ExitCode != 1 || !got.At.Equal(exitedAt) {
		t.Fatalf("a deleted sandbox marked the service: %+v", got)
	}
	if got := mark("other"); got == nil || got.Outcome != session.ServiceStartStarted || !got.At.Equal(startedAt) {
		t.Fatalf("other user's mark = %+v", got)
	}
	if got := mark("nobody"); got == nil || got.Outcome != session.ServiceStartNotChecked {
		t.Fatalf("a viewer without launches = %+v", got)
	}
}
