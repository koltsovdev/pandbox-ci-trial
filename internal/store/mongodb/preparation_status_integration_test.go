//go:build integration

package mongodb

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestPreparationQueueProjectionDistinctWorkAndHealth(t *testing.T) {
	s, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC()
	for _, status := range []string{tools.ArtifactQueued, tools.ArtifactReserved} {
		legacy := toolWorkerCrashArtifact("legacy-" + status)
		legacy.Status = status
		legacy.CreatedAt, legacy.UpdatedAt = now, now
		if _, err := s.database.Collection(ToolArtifactsCollection).InsertOne(ctx, legacy); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.PreparationStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.QueuedCount != 0 || got.RetryCount != 0 || got.BlockedCount != 0 || len(got.Queue.Items) != 0 {
		t.Fatalf("retained legacy rows became phantom queued work: %+v", got)
	}
	legacy := toolWorkerCrashArtifact("legacy-" + tools.ArtifactQueued)
	saved, err := s.Artifact(ctx, legacy.BuildKey)
	if err != nil || saved.Status != tools.ArtifactQueued {
		t.Fatalf("the previous Worker lost its queued row: %+v %v", saved, err)
	}
}
