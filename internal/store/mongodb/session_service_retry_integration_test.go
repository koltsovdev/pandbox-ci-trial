//go:build integration

package mongodb

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestServiceRetryAdmissionSurvivesLifecycleObservation(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	const generation = 7
	lifecycle := session.NewLifecycle("image-outage", now)
	lifecycle.OwnerGeneration = generation
	lifecycle.Provision.Step = session.StepComplete
	lifecycle.Provision.Spec.ServiceSteps = []session.FrozenServiceStep{
		{ID: "mongo", Health: "ready", Ready: true},
		{ID: "redis", Health: "degraded", HealthFailures: 3, StartFailure: &session.ServiceStartFailure{
			Stage: session.ServiceNotStarted, ReasonCode: "service_image_unavailable",
		}},
	}
	intent := session.Record{
		ID: "image-outage", OwnerID: "owner", IdempotencyKey: "retry-observation", Status: session.StateReady,
		Capabilities: []string{}, SandboxImage: "sha256:fixture", RequestFingerprint: strings.Repeat("a", 64),
		RuntimeReachable: true, Lifecycle: lifecycle, CreatedAt: now, UpdatedAt: now,
	}
	snapshot, outcome, err := store.InsertSessionIntentRecord(ctx, intent, 0)
	if err != nil || outcome != session.LifecycleApplied || !snapshot.IsReadyForWork() {
		t.Fatalf("ready sandbox: outcome=%s err=%v ready=%t", outcome, err, snapshot.IsReadyForWork())
	}

	// A controller observation commits after the owner sees degraded Redis.
	observed := snapshot.Lifecycle.Clone()
	observed.Provision.Spec.ServiceSteps[0].ObservedAt = now.Add(time.Second)
	observed.Retry.Reason = "observation_retry"
	current, outcome, err := store.CommitSessionLifecycle(ctx, snapshot.ID, snapshot.Lifecycle.Revision, generation, "", session.LifecyclePatch{Lifecycle: observed}, now)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("controller observation: outcome=%s err=%v", outcome, err)
	}
	stale := snapshot.Lifecycle.Clone()
	stale.Provision.Spec.ServiceSteps[1].Health = "recovering"
	if _, outcome, err := store.CommitSessionLifecycle(ctx, snapshot.ID, snapshot.Lifecycle.Revision, generation, "", session.LifecyclePatch{Lifecycle: stale}, now); err != nil || outcome != session.LifecycleConflict {
		t.Fatalf("former retry write: outcome=%s err=%v", outcome, err)
	}

	const redis = "redis"
	if _, err := store.RequestServiceRetry(ctx, "other", snapshot.ID, redis, generation, now); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("cross-owner retry: %v", err)
	}
	if _, err := store.RequestServiceRetry(ctx, snapshot.OwnerID, snapshot.ID, redis, generation-1, now); !errors.Is(err, session.ErrInvalidInput) {
		t.Fatalf("stale generation retry: %v", err)
	}
	if _, err := store.RequestServiceRetry(ctx, snapshot.OwnerID, snapshot.ID, "mongo", generation, now); !errors.Is(err, session.ErrInvalidInput) {
		t.Fatalf("healthy sibling retry: %v", err)
	}
	retryAt := now.Add(2 * time.Second)
	retried, err := store.RequestServiceRetry(ctx, snapshot.OwnerID, snapshot.ID, redis, generation, retryAt)
	if err != nil {
		t.Fatal(err)
	}
	steps := retried.Lifecycle.Provision.Spec.ServiceSteps
	if steps[0].Health != "ready" || !steps[0].ObservedAt.Equal(observed.Provision.Spec.ServiceSteps[0].ObservedAt) ||
		steps[1].Health != "recovering" || steps[1].HealthFailures != 0 || steps[1].StartFailure == nil ||
		steps[1].StartFailure.ReasonCode != "service_image_unavailable" {
		t.Fatalf("service steps after retry: %+v", steps)
	}
	if retried.Lifecycle.Revision != current.Lifecycle.Revision+1 || retried.ViewRevision != current.ViewRevision+1 || retried.Lifecycle.Retry != (session.RetryState{}) ||
		retried.Lifecycle.NextAttemptAt == nil || !retried.Lifecycle.NextAttemptAt.Equal(retryAt) {
		t.Fatalf("retry scheduling: lifecycle=%+v view_revision=%d", retried.Lifecycle, retried.ViewRevision)
	}
	if _, outcome, err := store.CommitSessionLifecycle(ctx, current.ID, current.Lifecycle.Revision, generation, "", session.LifecyclePatch{Lifecycle: observed}, retryAt); err != nil || outcome != session.LifecycleConflict {
		t.Fatalf("in-flight observation after retry: outcome=%s err=%v", outcome, err)
	}
	if _, err := store.RequestServiceRetry(ctx, snapshot.OwnerID, snapshot.ID, redis, generation, retryAt); !errors.Is(err, session.ErrInvalidInput) {
		t.Fatalf("duplicate retry: %v", err)
	}

	// Keep Redis degraded in each fixture so only the sandbox state blocks admission.
	current = retried
	for _, tc := range []struct {
		name    string
		status  session.State
		pending *session.DeleteIntent
		active  *session.DeleteLifecycle
	}{
		{name: "failed sandbox", status: session.StateFailed},
		{name: "pending delete", status: session.StateReady, pending: &session.DeleteIntent{OperationID: "close", RequestedAt: now}},
		{name: "active delete", status: session.StateReady, active: &session.DeleteLifecycle{OperationID: "close", RequestedAt: now, Step: session.StepDeleteResources}},
	} {
		closed := observed.Clone()
		closed.PendingDelete, closed.Delete = tc.pending, tc.active
		current, outcome, err = store.CommitSessionLifecycle(ctx, current.ID, current.Lifecycle.Revision, generation, "", session.LifecyclePatch{
			Status: &tc.status, Lifecycle: closed,
		}, now)
		if err != nil || outcome != session.LifecycleApplied {
			t.Fatalf("%s fixture: outcome=%s err=%v", tc.name, outcome, err)
		}
		if _, err := store.RequestServiceRetry(ctx, current.OwnerID, current.ID, redis, generation, retryAt); !errors.Is(err, session.ErrInvalidInput) {
			t.Fatalf("%s retry: %v", tc.name, err)
		}
		stored, err := store.SessionByID(ctx, current.ID)
		if err != nil || stored.Lifecycle.Revision != current.Lifecycle.Revision || stored.Lifecycle.Provision.Spec.ServiceSteps[1].Health != "degraded" {
			t.Fatalf("%s denial changed lifecycle: revision=%d err=%v", tc.name, stored.Lifecycle.Revision, err)
		}
	}
}
