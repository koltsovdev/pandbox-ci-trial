//go:build integration

package mongodb

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSessionTitlePersistsAndPreviousReaderIgnoresIt(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	collection := store.lifecycleCollection()
	const owner = "title-owner"
	now := time.Now().UTC()
	insert := func(id, mode string, status session.State, pending bool) session.Record {
		t.Helper()
		record := session.Record{ID: id, OwnerID: owner, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64),
			LaunchMode: mode, Capabilities: []string{}, SandboxImage: "sha256:fixture", Status: status,
			TaskDescription: "Original immutable task", RecapSettingRevision: 3, Lifecycle: session.NewLifecycle(id, now),
			CreatedAt: now, UpdatedAt: now}
		if pending {
			record.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "delete-operation", RequestedAt: now}
		}
		saved, outcome, err := store.InsertSessionIntentRecord(ctx, record, 0)
		if err != nil || outcome != session.LifecycleApplied {
			t.Fatalf("insert %s: %v %v", id, outcome, err)
		}
		return saved
	}
	original := insert("api-session", session.LaunchHeadless, session.StateReady, false)
	insert("terminal", session.LaunchInteractive, session.StateReady, false)
	insert("deleting", session.LaunchHeadless, session.StateDeleting, false)
	insert("deleted", session.LaunchHeadless, session.StateDeleted, false)
	insert("pending", session.LaunchHeadless, session.StateReady, true)
	t.Run("session groups retain closing sessions until deletion", func(t *testing.T) {
		ids, err := store.GroupableSessionIDs(ctx, owner)
		slices.Sort(ids)
		if err != nil || !slices.Equal(ids, []string{"api-session", "deleting", "pending", "terminal"}) {
			t.Fatalf("group members = %v: %v", ids, err)
		}
		if other, err := store.GroupableSessionIDs(ctx, "another-owner"); err != nil || len(other) != 0 {
			t.Fatalf("another owner's sessions = %v: %v", other, err)
		}
		if _, err := store.InstallationID(ctx); err != nil {
			t.Fatal(err)
		}
		if initial, err := store.LoadSessionGroups(ctx, owner); err != nil || initial.Revision != 0 || initial.Groups == nil || len(initial.Groups) != 0 {
			t.Fatalf("initial groups = %+v: %v", initial, err)
		}
		groups := []installation.SessionGroup{{ID: "0b8f6c1e-5a57-4d0c-9d0e-0f5f3d1c2a11", Name: "Work", SessionIDs: ids}}
		if _, err := store.SaveSessionGroups(ctx, owner, 0, groups); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SaveSessionGroups(ctx, owner, 0, []installation.SessionGroup{}); !errors.Is(err, installation.ErrSessionGroupsConflict) {
			t.Fatalf("stale group save = %v", err)
		}
		saved, err := store.LoadSessionGroups(ctx, owner)
		if err != nil || saved.Revision != 1 || len(saved.Groups) != 1 || !slices.Equal(saved.Groups[0].SessionIDs, ids) {
			t.Fatalf("saved groups = %+v: %v", saved, err)
		}
	})
	insert("cleanup", session.LaunchHeadless, session.StateFailed, false)
	if _, err := collection.UpdateOne(ctx, bson.M{"_id": "cleanup"}, bson.M{"$set": bson.M{"cleanup_pending": true}}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		owner, id string
		want      error
	}{
		{"another-owner", original.ID, session.ErrNotFound},
		{owner, "terminal", session.ErrInvalidInput},
		{owner, "deleting", session.ErrInvalidInput},
		{owner, "deleted", session.ErrInvalidInput},
		{owner, "pending", session.ErrInvalidInput},
	} {
		if _, err := store.UpdateSessionTitle(ctx, target.owner, target.id, "Rejected"); !errors.Is(err, target.want) {
			t.Fatalf("%s: got %v, want %v", target.id, err, target.want)
		}
	}
	// A lost runtime can require cleanup without an active deletion.
	if saved, err := store.UpdateSessionTitle(ctx, owner, "cleanup", "Recovery"); err != nil || saved.Title != "Recovery" || !saved.CanRename() {
		t.Fatalf("rename before deletion: title=%q, err=%v", saved.Title, err)
	}
	saved, err := store.UpdateSessionTitle(ctx, owner, original.ID, "Release checks")
	if err != nil || saved.Title != "Release checks" || saved.ViewRevision != original.ViewRevision+1 ||
		saved.TaskDescription != original.TaskDescription || saved.RecapSettingRevision != original.RecapSettingRevision {
		t.Fatalf("rename: title=%q, revision=%d, err=%v", saved.Title, saved.ViewRevision, err)
	}
	recap, err := store.UpdateSessionRecapSetting(ctx, original, false)
	if err != nil || recap.Title != saved.Title || recap.ViewRevision != original.ViewRevision+2 ||
		recap.RecapEnabled == nil || *recap.RecapEnabled || recap.RecapSettingRevision != 4 {
		t.Fatalf("recap after rename: title=%q, revision=%d, err=%v", recap.Title, recap.ViewRevision, err)
	}
	record, err := store.SessionByID(ctx, original.ID)
	if err != nil || record.Title != saved.Title || record.ViewRevision != recap.ViewRevision {
		t.Fatalf("read: title=%q, revision=%d, err=%v", record.Title, record.ViewRevision, err)
	}

	// The previous record shape has no title field.
	var previous struct {
		ID              string        `bson:"_id"`
		OwnerID         string        `bson:"owner_id"`
		Status          session.State `bson:"status"`
		TaskDescription string        `bson:"task_description"`
	}
	err = collection.FindOne(ctx, bson.M{"_id": original.ID}).Decode(&previous)
	if err != nil || previous.ID != original.ID || previous.OwnerID != owner ||
		previous.Status != original.Status || previous.TaskDescription != original.TaskDescription {
		t.Fatalf("previous reader: %+v, %v", previous, err)
	}
}
