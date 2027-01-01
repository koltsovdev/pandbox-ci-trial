//go:build integration

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSessionMetadataAtomicCASAndLostAcknowledgement(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	a := session.AgentSelection{Kind: "codex", Model: "model-a", Effort: "high"}
	b := session.AgentSelection{Kind: "codex", Model: "model-b", Effort: "low"}
	intent := session.Record{ID: "headless", OwnerID: "owner", LaunchMode: session.LaunchHeadless, AgentSelection: &a, AgentSelectionRevision: 1, ViewRevision: 1, Capabilities: []string{}, IdempotencyKey: "headless-key", RequestFingerprint: strings.Repeat("a", 64), Status: session.StateReady, RuntimeReachable: true, ContainerID: "container", RuntimeIncarnation: "incarnation", SandboxImage: "sha256:fixture", Lifecycle: session.NewLifecycle("headless", now), CreatedAt: now, UpdatedAt: now}
	r, outcome, err := s.InsertSessionIntentRecord(ctx, intent, 0)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	r, outcome, err = s.ClaimSessionLifecycle(ctx, r.ID, r.Lifecycle.Revision, 7, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	if _, err := s.UpdateSessionAgentSelection(ctx, "other", r.ID, b, 1, now); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("cross-owner selection=%v", err)
	}
	if _, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, a, 0, now); !errors.Is(err, session.ErrSelectionConflict) {
		t.Fatalf("creation mistaken for PATCH replay=%v", err)
	}
	r, err = s.UpdateSessionAgentSelection(ctx, "owner", r.ID, b, 1, now)
	if err != nil || r.AgentSelectionRevision != 2 {
		t.Fatal(r, err)
	}
	view := r.ViewRevision
	for _, expected := range []int64{1, 2} {
		replay, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, b, expected, now.Add(time.Second))
		if err != nil || replay.ViewRevision != view || replay.AgentSelectionRevision != 2 {
			t.Fatalf("exact replay/no-op=%+v %v", replay, err)
		}
	}
	if _, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, a, 2, now); err != nil {
		t.Fatal(err)
	}
	r, err = s.UpdateSessionAgentSelection(ctx, "owner", r.ID, b, 3, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, b, 1, now); !errors.Is(err, session.ErrSelectionConflict) {
		t.Fatalf("superseded same-value replay=%v", err)
	}
	// These writers share a document but own different fields and revisions.
	start := make(chan struct{})
	var wg sync.WaitGroup
	l := r.Lifecycle.Clone()
	l.Retry.Reason = "observed_retry"
	wg.Go(func() {
		<-start
		_, out, err := s.CommitSessionLifecycle(ctx, r.ID, r.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: l}, now)
		if err != nil || out != session.LifecycleApplied {
			t.Errorf("lifecycle=%s %v", out, err)
		}
	})
	wg.Go(func() {
		<-start
		_, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, a, 4, now)
		if err != nil {
			t.Errorf("selection=%v", err)
		}
	})
	wg.Go(func() {
		<-start
		ok, err := s.SetRuntimeActiveExecutionsProjection(ctx, r.ID, r.RuntimeIdentity(), 2, now)
		if err != nil || !ok {
			t.Errorf("activity=%v %v", ok, err)
		}
	})
	close(start)
	wg.Wait()
	current, err := s.SessionByID(ctx, r.ID)
	if err != nil || current.ViewRevision != r.ViewRevision+3 || current.ActiveExecutions != 2 || current.Lifecycle.Retry.Reason != "observed_retry" || *current.AgentSelection != a || current.RequestFingerprint != intent.RequestFingerprint {
		t.Fatalf("concurrent projections=%+v %v", current, err)
	}
	if ok, err := s.SetActiveExecutionsProjection(ctx, r.ID, 2, now.Add(time.Second)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	noOp, _ := s.SessionByID(ctx, r.ID)
	if noOp.ViewRevision != current.ViewRevision || !noOp.UpdatedAt.Equal(current.UpdatedAt) {
		t.Fatal("no-op activity advanced view")
	}
	l = current.Lifecycle.Clone()
	workReady := now.Add(time.Minute)
	current, outcome, err = s.CommitSessionLifecycle(ctx, r.ID, current.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: l, FirstWorkReadyAt: &workReady}, now)
	if err != nil || outcome != session.LifecycleApplied || current.FirstWorkReadyAt == nil {
		t.Fatal(outcome, err)
	}
	configure := func(data bson.M) {
		t.Helper()
		err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: data}}).Err()
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = s.client.Database("admin").RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	configure(bson.M{"failCommands": bson.A{"findAndModify"}, "writeConcernError": bson.M{"code": 64, "errmsg": "lost selection acknowledgement"}})
	accepted, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, b, current.AgentSelectionRevision, now)
	if err != nil || accepted.AgentSelectionRevision != current.AgentSelectionRevision+1 {
		t.Fatalf("committed lost acknowledgement=%+v %v", accepted, err)
	}
	configure(bson.M{"failCommands": bson.A{"findAndModify"}, "errorCode": 123})
	if _, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, a, accepted.AgentSelectionRevision, now); err == nil {
		t.Fatal("uncommitted write was reported successful")
	}
	final, _ := s.SessionByID(ctx, r.ID)
	if final.AgentSelectionRevision != accepted.AgentSelectionRevision || *final.AgentSelection != b {
		t.Fatal("failed mutation changed selection")
	}
	l = final.Lifecycle.Clone()
	l.Retry.Reason = "lifecycle_after_selection"
	configure(bson.M{"failCommands": bson.A{"findAndModify"}, "writeConcernError": bson.M{"code": 64, "errmsg": "lost lifecycle acknowledgement"}})
	final, outcome, err = s.CommitSessionLifecycle(ctx, r.ID, final.Lifecycle.Revision, 7, "", session.LifecyclePatch{Lifecycle: l}, now)
	if err != nil || outcome != session.LifecycleApplied || *final.AgentSelection != b || !final.FirstWorkReadyAt.Equal(workReady) {
		t.Fatalf("lifecycle read-back=%+v %s %v", final, outcome, err)
	}
	if _, err := s.RequestSessionDeletion(ctx, r.ID, "delete", session.DeleteOptions{Force: true}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSessionAgentSelection(ctx, "owner", r.ID, a, final.AgentSelectionRevision, now); !errors.Is(err, session.ErrSelectionConflict) {
		t.Fatalf("closing selection=%v", err)
	}
	t.Log("headless-metadata-mongo: PASS; lifecycle/activity/selection atomic, exact replay fenced, committed lost ACK joined, uncommitted failure rejected")
}

func TestRecentRepositoriesUseWorkReadyFactsAndRetainedTombstones(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	var docs []any
	for i := 0; i < 260; i++ {
		id := fmt.Sprintf("recent-%03d", i)
		stamp := now.Add(-time.Duration(i) * time.Minute)
		r := session.Record{ID: id, OwnerID: "owner", RepositoryID: fmt.Sprint(i + 1), Capabilities: []string{}, Status: session.StateDeleted, IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64), SandboxImage: "fixture", Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now, FirstWorkReadyAt: &stamp}
		docs = append(docs, r)
	}
	duplicate := docs[0].(session.Record)
	duplicate.ID = "duplicate"
	duplicate.IdempotencyKey = duplicate.ID
	older := now.Add(-time.Hour)
	duplicate.FirstWorkReadyAt = &older
	docs = append(docs, duplicate)
	infra := duplicate
	infra.ID = "infra-only"
	infra.IdempotencyKey = infra.ID
	infra.RepositoryID = "900"
	infra.FirstWorkReadyAt = nil
	infra.FirstReadyAt = &now
	docs = append(docs, infra)
	other := duplicate
	other.ID = "other-owner"
	other.IdempotencyKey = other.ID
	other.OwnerID = "other"
	other.RepositoryID = "901"
	other.FirstWorkReadyAt = &now
	docs = append(docs, other)
	if _, err := s.database.Collection(SessionsCollection).InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	var after *session.RecentRepository
	var ids []string
	for {
		page, err := s.RecentRepositories(ctx, "owner", after, 50)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			ids = append(ids, r.RepositoryID)
		}
		after = &page[len(page)-1]
	}
	if len(ids) != 260 || ids[0] != "1" || ids[259] != "260" {
		t.Fatalf("history count/order=%d %v", len(ids), ids)
	}
	first, _ := s.RecentRepositories(ctx, "owner", nil, 5)
	again, _ := s.RecentRepositories(ctx, "owner", nil, 5)
	if len(first) != 5 || first[0] != again[0] || !first[0].FirstWorkReadyAt.Equal(now) {
		t.Fatal("GET refreshed history or duplicate replaced newest successful use")
	}
	newUse := duplicate
	newUse.ID, newUse.IdempotencyKey, newUse.RepositoryID, newUse.LaunchMode = "new-headless-use", "new-headless-use", "42", session.LaunchHeadless
	newUse.Checkout = &session.Checkout{Mode: session.CheckoutNone}
	newTime := now.Add(time.Minute)
	newUse.FirstWorkReadyAt = &newTime
	if _, err := s.database.Collection(SessionsCollection).InsertOne(ctx, newUse); err != nil {
		t.Fatal(err)
	}
	review := newUse
	review.ID, review.IdempotencyKey = "review-sandbox", "review-sandbox"
	review.ExcludeFromRecentRepositories = true
	reviewTime := newTime.Add(time.Minute)
	review.FirstWorkReadyAt = &reviewTime
	unseen := review
	unseen.ID, unseen.IdempotencyKey, unseen.RepositoryID = "review-only", "review-only", "999"
	if _, err := s.database.Collection(SessionsCollection).InsertMany(ctx, []any{review, unseen}); err != nil {
		t.Fatal(err)
	}
	newHistory, err := s.RecentRepositories(ctx, "owner", nil, 5)
	if err != nil || newHistory[0].RepositoryID != "42" || !newHistory[0].FirstWorkReadyAt.Equal(newTime) {
		t.Fatalf("new successful source did not refresh history=%v %v", newHistory, err)
	}
	identity, err := s.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	afterRestart, err := reopened.InstallationID(ctx)
	if err != nil || afterRestart != identity {
		t.Fatalf("installation identity changed=%q %v", afterRestart, err)
	}
	t.Log("recent-repositories-mongo: PASS; 260 distinct successful repositories paged beyond old limits, tombstones retained, infra-only/other-owner excluded")
}
