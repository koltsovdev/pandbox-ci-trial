//go:build integration

package mongodb

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// A sandbox recovery is stored in the lifecycle, survives a reopen of the
// store, is validated, and leaves the document readable by a reader that
// does not know it (the previous release), with the same failed status and
// stop proof it would have saved itself.
func TestSandboxRecoveryPersistsAndPreviousReadersIgnoreIt(t *testing.T) {
	uri := os.Getenv("MONGO_TEST_URI")
	if uri == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("Mongo integration is not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	isolated, database := isolatedIntegrationURI(t, uri)
	t.Cleanup(func() { dropIntegrationDatabase(t, isolated, database) })
	store, err := Open(ctx, isolated)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close(ctx)
	now := time.Now().UTC().Truncate(time.Millisecond)
	record := session.Record{ID: "recovering", OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: "recovering", RequestFingerprint: strings.Repeat("a", 64), Status: session.StateProvisioning, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("recovering", now), CreatedAt: now, UpdatedAt: now}
	if outcome, e := store.InsertSessionIntent(ctx, record, 0); e != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, e)
	}
	claimed, outcome, err := store.ClaimSessionLifecycle(ctx, record.ID, 1, 3, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	stopped := now.Add(-time.Minute)
	lifecycle := claimed.Lifecycle.Clone()
	lifecycle.RuntimeStoppedAt = &stopped
	lifecycle.Recovery = &session.RecoveryLifecycle{State: session.RecoveryRecovering, Trigger: "container_stopped", Stage: "start_workspace", Generation: 3, StartedAt: now, Deadline: now.Add(10 * time.Minute), Starts: 1,
		Start:   &session.RecoveryStart{Attempt: 1, IntentAt: now, StartedBefore: "2026-11-11T20:00:00.123456789Z"},
		Volumes: []appRuntime.RetainedVolume{{Container: "workspace", Destination: "/workspace", Name: "anon", CreatedAt: "2026-11-01T00:00:00Z"}}, PreviousIncarnation: "before"}
	failed := session.StateFailed
	updated, outcome, err := store.CommitSessionLifecycle(ctx, record.ID, claimed.Lifecycle.Revision, 3, "", session.LifecyclePatch{Status: &failed, Lifecycle: lifecycle}, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	reopened, err := Open(ctx, isolated)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(ctx)
	got, err := reopened.SessionByID(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec := got.Lifecycle.Recovery
	if rec == nil || rec.State != session.RecoveryRecovering || rec.Start == nil || rec.Start.StartedBefore != "2026-11-11T20:00:00.123456789Z" || len(rec.Volumes) != 1 || rec.Volumes[0].CreatedAt != "2026-11-01T00:00:00Z" || !rec.Deadline.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("recovery after reopen: %+v", rec)
	}
	if got.PublicRecovery() == nil || got.PublicRecovery().State != session.RecoveryRecovering {
		t.Fatalf("projection: %+v", got.PublicRecovery())
	}
	// Artifact retention keeps the image of a sandbox that recovers.
	roots, err := reopened.ArtifactRetentionRoots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if roots.Images[record.SandboxImage] == "" {
		t.Fatalf("the image of a recovering sandbox is not a retention root: %v", roots.Images)
	}

	// The validator refuses an unknown recovery state.
	bad := updated.Lifecycle.Clone()
	bad.Recovery.State = "restarted"
	if _, _, err := store.CommitSessionLifecycle(ctx, record.ID, updated.Lifecycle.Revision, 3, "", session.LifecyclePatch{Lifecycle: bad}, now); err == nil {
		t.Fatal("an invalid recovery state was stored")
	}

	// A reader without the field: the stored document decodes, and its
	// status and stop proof are what a runtime loss saves.
	var previous struct {
		Status    string `bson:"status"`
		Lifecycle struct {
			RuntimeStoppedAt *time.Time `bson:"runtime_stopped_at"`
			Revision         int64      `bson:"revision"`
		} `bson:"lifecycle"`
	}
	if err := reopened.database.Collection(SessionsCollection).FindOne(ctx, bson.M{"_id": record.ID}).Decode(&previous); err != nil {
		t.Fatal(err)
	}
	if previous.Status != string(session.StateFailed) || previous.Lifecycle.RuntimeStoppedAt == nil || previous.Lifecycle.Revision != updated.Lifecycle.Revision {
		t.Fatalf("previous reader: %+v", previous)
	}

	// The incident's record as the previous release left it: failed, a stop
	// proof, no next attempt, no recovery. The due scan does not find it;
	// the Manager start's list does.
	t.Run("incident_record_is_found_by_the_manager_start", func(t *testing.T) {
		if _, err := reopened.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": record.ID}, bson.M{"$unset": bson.M{"lifecycle.recovery": "", "lifecycle.next_attempt_at": ""}}); err != nil {
			t.Fatal(err)
		}
		due, err := reopened.ListDueSessionIDs(ctx, time.Now().UTC().Add(time.Hour), session.LifecycleCursor{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range due {
			if item.ID == record.ID {
				t.Fatal("the due scan found a record without a next attempt")
			}
		}
		recoverable, err := reopened.ListRecoverableSessions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, found := range recoverable {
			if found.ID == record.ID {
				if found.Lifecycle.Recovery != nil || found.Lifecycle.NextAttemptAt != nil || found.Lifecycle.RuntimeStoppedAt == nil || found.Status != session.StateFailed {
					t.Fatalf("incident record as read: %+v", found.Lifecycle)
				}
				return
			}
		}
		t.Fatal("the Manager start does not list the incident record")
	})
}
