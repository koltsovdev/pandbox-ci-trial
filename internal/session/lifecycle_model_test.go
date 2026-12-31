package session

import (
	"context"
	"math/rand"
	"testing"
	"time"
)

// TestLifecycleModelCorpus exercises the persisted protocol, rather than a Go
// scheduling accident. The fixed corpus is deliberately repeatable in CI and
// combines duplicate notifications, stale CAS writes, manager replacement and
// monotonic delete intents.
func TestLifecycleModelCorpus(t *testing.T) {
	for _, seed := range []int64{1, 7, 19, 53, 101, 997} {
		t.Run(time.Unix(seed, 0).UTC().Format("150405"), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			now := time.Unix(1_700_000_000, 0).UTC()
			repository := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
			record := Record{ID: "model", OwnerID: "owner", IdempotencyKey: "model-key", Status: StateProvisioning, Lifecycle: NewLifecycle("model", now)}
			if outcome, err := repository.InsertSessionIntent(context.Background(), record, 0); err != nil || outcome != LifecycleApplied {
				t.Fatalf("insert = %s, %v", outcome, err)
			}
			lastRevision := record.Lifecycle.Revision
			lastGeneration := int64(0)
			forceAccepted := false
			for iteration := 0; iteration < 500; iteration++ {
				current, err := repository.SessionByID(context.Background(), record.ID)
				if err != nil {
					t.Fatal(err)
				}
				switch random.Intn(5) {
				case 0: // Claim by the current or a newer manager.
					generation := lastGeneration + int64(random.Intn(2))
					if generation == 0 {
						generation = 1
					}
					_, _, _ = repository.ClaimSessionLifecycle(context.Background(), current.ID, current.Lifecycle.Revision, generation, now)
				case 1: // A stale owner/result is always rejected.
					staleRevision := current.Lifecycle.Revision - 1
					_, outcome, err := repository.CommitSessionLifecycle(context.Background(), current.ID, staleRevision, current.Lifecycle.OwnerGeneration, current.Lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: current.Lifecycle}, now)
					if err != nil || outcome != LifecycleConflict {
						t.Fatalf("stale commit = %s, %v", outcome, err)
					}
				case 2: // A valid checkpoint is monotonic.
					if current.Lifecycle.OwnerGeneration > 0 && current.Lifecycle.PendingDelete == nil && current.Lifecycle.Delete == nil {
						_, _, _ = repository.CommitSessionLifecycle(context.Background(), current.ID, current.Lifecycle.Revision, current.Lifecycle.OwnerGeneration, current.Lifecycle.Provision.OperationID, LifecyclePatch{Lifecycle: current.Lifecycle}, now)
					}
				case 3, 4: // Duplicate deletion may strengthen, never weaken, force.
					requestedForce := random.Intn(2) == 0
					if forceAccepted {
						requestedForce = false
					}
					_, _ = repository.RequestSessionDeletion(context.Background(), current.ID, "delete-model", DeleteOptions{Force: requestedForce}, now)
					forceAccepted = forceAccepted || requestedForce
				}

				updated, err := repository.SessionByID(context.Background(), record.ID)
				if err != nil {
					t.Fatal(err)
				}
				if updated.Lifecycle.Revision < lastRevision {
					t.Fatalf("revision moved backwards: %d < %d", updated.Lifecycle.Revision, lastRevision)
				}
				if updated.Lifecycle.OwnerGeneration < lastGeneration {
					t.Fatalf("owner generation moved backwards: %d < %d", updated.Lifecycle.OwnerGeneration, lastGeneration)
				}
				if forceAccepted && updated.Lifecycle.PendingDelete != nil && !updated.Lifecycle.PendingDelete.Force {
					t.Fatal("accepted force delete was weakened")
				}
				if updated.Lifecycle.SchemaVersion != LifecycleSchemaVersion || updated.Lifecycle.Provision.OperationID != "provision-model" {
					t.Fatalf("durable identity changed: %+v", updated.Lifecycle)
				}
				lastRevision = updated.Lifecycle.Revision
				lastGeneration = updated.Lifecycle.OwnerGeneration
			}
		})
	}
}
