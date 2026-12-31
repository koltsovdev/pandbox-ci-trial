//go:build integration

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func creationIntent(key string) session.Record {
	now := time.Now().UTC()
	return session.Record{ID: "session-" + key, OwnerID: "owner", IdempotencyKey: key, RequestFingerprint: strings.Repeat("a", 64),
		Capabilities: []string{}, SandboxImage: "fixture", Status: session.StateProvisioning, Lifecycle: session.NewLifecycle("session-"+key, now), CreatedAt: now, UpdatedAt: now}
}

func requireReservation(t *testing.T, s *Store, ctx context.Context, r session.Record) {
	t.Helper()
	record, err := s.ResolveSessionCreation(ctx, r.OwnerID, r.IdempotencyKey, r.RequestFingerprint)
	var marker *session.CreationReservation
	if record.ID != "" || !errors.As(err, &marker) || marker.OwnerID != r.OwnerID || marker.RequestFingerprint != r.RequestFingerprint {
		t.Fatalf("missing durable reservation: id=%q err=%v", record.ID, err)
	}
}

func TestCreationReservationSurvivesRestartAndStrictValidation(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	var info struct {
		Version string `bson:"version"`
	}
	if err := s.database.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Decode(&info); err != nil {
		t.Fatal(err)
	}
	if err := s.checkRetentionTopology(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("standalone MongoDB %s", info.Version)
	r := creationIntent("reserved")
	requireReservation(t, s, ctx, r)
	// A matching installed validator lets preflight skip reading the rows.
	incompatible := &IncompatibleStorageError{Collections: map[string]int64{}, SampleIDs: map[string][]string{}}
	if err := s.checkDocuments(ctx, SessionsCollection, collectionValidators()[SessionsCollection], incompatible); err != nil || len(incompatible.Collections) != 0 {
		t.Fatalf("schema check %v %v", err, incompatible)
	}
	raw, err := s.lifecycleCollection().FindOne(ctx, bson.M{"idempotency_key": r.IdempotencyKey}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"profile_id", "release_id", "repository_id", "first_ready_at", "first_work_ready_at", "namespace_slot", "display_identity", "lifecycle.next_attempt_at"} {
		if raw.Lookup(strings.Split(field, ".")...).Type != 0 {
			t.Fatalf("reservation contains %s", field)
		}
	}
	if raw.Lookup("_id").Type != bson.TypeEmbeddedDocument || raw.Lookup("status").StringValue() != "deleted" {
		t.Fatal("reservation could be seen as a sandbox")
	}
	var old session.Record
	if err := bson.Unmarshal(raw, &old); err == nil || old.ID != "" {
		t.Fatal("previous string-ID reader accepted a reservation")
	}
	// Discard the first response and retry with a new client.
	reopened, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	requireReservation(t, reopened, ctx, r)
	stored, err := reopened.SessionByIdempotencyKey(ctx, r.IdempotencyKey)
	var marker *session.CreationReservation
	if !errors.As(err, &marker) || stored.ID != "" {
		t.Fatalf("lookup returned %q, %v", stored.ID, err)
	}
	if record, outcome, err := reopened.InsertSessionIntentRecord(ctx, r, 0); err != nil || outcome != session.LifecycleConflict || record.ID != "" {
		t.Fatalf("late create %q, %s, %v", record.ID, outcome, err)
	}
	after, err := reopened.lifecycleCollection().FindOne(ctx, bson.M{"idempotency_key": r.IdempotencyKey}).Raw()
	if err != nil || !reflect.DeepEqual(raw, after) {
		t.Fatal("resolution changed the original reservation", err)
	}
}

func TestCreationReservationDoesNotEnterSessionInventories(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	before, err := s.ArtifactRetentionRoots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := creationIntent("invisible")
	requireReservation(t, s, ctx, r)
	if rows, err := s.ListSessions(ctx, r.OwnerID); err != nil || len(rows) != 0 {
		t.Fatal("list", rows, err)
	}
	if rows, err := s.ListRecoverableSessions(ctx); err != nil || len(rows) != 0 {
		t.Fatal("recoverable", rows, err)
	}
	if ids, err := s.LiveSessionIDs(ctx); err != nil || len(ids) != 0 {
		t.Fatal("live", ids, err)
	}
	if ids, err := s.StatisticsSandboxIDs(ctx, r.OwnerID); err != nil || len(ids) != 0 {
		t.Fatal("statistics", ids, err)
	}
	if rows, err := s.StatisticsIncarnations(ctx, []string{r.IdempotencyKey}); err != nil || len(rows) != 0 {
		t.Fatal("incarnations", rows, err)
	}
	if rows, err := s.SessionConversations(ctx, r.OwnerID, []string{r.IdempotencyKey}, chatintegrations.ConversationLinks{}); err != nil || len(rows) != 0 {
		t.Fatal("conversations", rows, err)
	}
	if rows, err := s.ListDueSessionIDs(ctx, time.Now().Add(24*time.Hour), session.LifecycleCursor{}, 5); err != nil || len(rows) != 0 {
		t.Fatal("due", rows, err)
	}
	if rows, err := s.RecentRepositories(ctx, r.OwnerID, nil, 10); err != nil || len(rows) != 0 {
		t.Fatal("repositories", rows, err)
	}
	if rows, err := s.RecentToolVersions(ctx, r.OwnerID, "git", nil, 5); err != nil || len(rows) != 0 {
		t.Fatal("tools", rows, err)
	}
	if _, err := s.SessionByID(ctx, r.IdempotencyKey); !errors.Is(err, session.ErrNotFound) {
		t.Fatal("get", err)
	}
	if _, err := s.UpdateSessionTitle(ctx, r.OwnerID, r.IdempotencyKey, "title"); !errors.Is(err, session.ErrNotFound) {
		t.Fatal("title", err)
	}
	if ok, err := s.SaveSessionRecap(ctx, r, nil, &recap.Record{Summary: "summary"}); ok || err != nil {
		t.Fatal("recap", ok, err)
	}
	if after, err := s.ArtifactRetentionRoots(ctx); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("retention", after, err)
	}
	job := readyUnitFixture(time.Now().UTC().Truncate(time.Millisecond).Add(-time.Hour))
	if _, err := s.toolUnits().InsertOne(ctx, job); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.BeginToolUnitRetirement(ctx, job, time.Now()); err != nil || !ok {
		t.Fatal("unit retention", ok, err)
	}
	// The room check during an update filters out deleted records.
	if count, err := s.lifecycleCollection().CountDocuments(ctx, bson.M{"status": bson.M{"$ne": "deleted"}}); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	for i := range session.DefaultSandboxLimit {
		other := creationIntent(fmt.Sprint(i))
		if result, applied, err := s.InsertSessionIntentRecord(ctx, other, 0); err != nil || applied != session.LifecycleApplied || result.NamespaceSlot == nil {
			t.Fatal("lost slot", i, applied, err)
		}
	}
	var full *session.SandboxLimitError
	if _, _, err := s.InsertSessionIntentRecord(ctx, creationIntent("extra"), 0); !errors.As(err, &full) {
		t.Fatal("fixture must be full", err)
	}
	requireReservation(t, s, ctx, creationIntent("full"))
	requireReservation(t, s, ctx, r)
}

func TestResolveSessionCreationWriteOrder(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	// Interleave the competing write on a second client just before the
	// driver sends the command. In particular, Create has passed its lookup.
	t.Run("resolve before insert", func(t *testing.T) {
		r := creationIntent("resolve-first")
		creator := storeWith(t, s, "delayed-create", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
			if e.CommandName == "insert" {
				requireReservation(t, s, ctx, r)
			}
		}})
		record, outcome, err := creator.InsertSessionIntentRecord(ctx, r, 0)
		if err != nil || outcome != session.LifecycleConflict || record.ID != "" {
			t.Fatalf("late create %q, %s, %v", record.ID, outcome, err)
		}
		requireReservation(t, s, ctx, r)
	})
	t.Run("insert before resolve", func(t *testing.T) {
		r := creationIntent("create-first")
		resolver := storeWith(t, s, "delayed-resolve", &event.CommandMonitor{Started: func(_ context.Context, e *event.CommandStartedEvent) {
			if e.CommandName == "findAndModify" {
				if _, outcome, err := s.InsertSessionIntentRecord(ctx, r, 0); err != nil || outcome != session.LifecycleApplied {
					t.Errorf("create %s, %v", outcome, err)
				}
			}
		}})
		record, err := resolver.ResolveSessionCreation(ctx, r.OwnerID, r.IdempotencyKey, r.RequestFingerprint)
		if err != nil || record.ID != r.ID {
			t.Fatalf("lost winning session %q, %v", record.ID, err)
		}
	})
}

func TestResolveSessionCreationRace(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	for i := range 12 {
		r := creationIntent(fmt.Sprint(i))
		start := make(chan struct{})
		var group sync.WaitGroup
		const readers = 4
		var records [readers]session.Record
		var errs [readers]error
		for j := range readers {
			group.Go(func() {
				<-start
				records[j], errs[j] = s.ResolveSessionCreation(ctx, r.OwnerID, r.IdempotencyKey, r.RequestFingerprint)
			})
		}
		close(start)
		created, outcome, err := s.InsertSessionIntentRecord(ctx, r, 0)
		group.Wait()
		if err != nil {
			t.Fatal(err)
		}
		for j, record := range records {
			// A competing upsert can return a duplicate key (HTTP 503).
			// Retry after all writers finish to obtain a confirmed outcome.
			if mongo.IsDuplicateKeyError(errs[j]) {
				if record.ID != "" {
					t.Fatal("unconfirmed resolution disclosed a session")
				}
				record, errs[j] = s.ResolveSessionCreation(ctx, r.OwnerID, r.IdempotencyKey, r.RequestFingerprint)
			}
			var marker *session.CreationReservation
			if outcome == session.LifecycleApplied {
				if record.ID != r.ID || errs[j] != nil {
					t.Fatalf("create won, resolve=%q err=%v", record.ID, errs[j])
				}
			} else if outcome != session.LifecycleConflict || created.ID != "" || record.ID != "" || !errors.As(errs[j], &marker) {
				t.Fatalf("resolve won, create=%s id=%q resolve=%q err=%v", outcome, created.ID, record.ID, errs[j])
			}
		}
		if count, err := s.lifecycleCollection().CountDocuments(ctx, bson.M{"idempotency_key": r.IdempotencyKey}); err != nil || count != 1 {
			t.Fatal(count, err)
		}
	}
}

func TestResolveSessionCreationPreservesAcceptedWinner(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	for _, state := range []session.State{session.StateProvisioning, session.StateFailed, session.StateDeleted} {
		r := creationIntent(string(state))
		r.Status = state
		record, outcome, err := s.InsertSessionIntentRecord(ctx, r, 0)
		if err != nil || outcome != session.LifecycleApplied {
			t.Fatal(outcome, err)
		}
		before, err := s.lifecycleCollection().FindOne(ctx, bson.M{"_id": record.ID}).Raw()
		if err != nil {
			t.Fatal(err)
		}
		saved, err := s.ResolveSessionCreation(ctx, r.OwnerID, r.IdempotencyKey, r.RequestFingerprint)
		if err != nil || saved.ID != record.ID || saved.Status != state {
			t.Fatal(saved.ID, saved.Status, err)
		}
		after, err := s.lifecycleCollection().FindOne(ctx, bson.M{"_id": record.ID}).Raw()
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("resolution modified a session", err)
		}
	}
}
