//go:build integration

package mongodb

import (
	"errors"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/koltsovdev/pandbox/internal/tools"
)

// The predecessor, d3de42a1, has the same tool_worker_state validator as this
// release without service_images, the same RecordWorkerState and
// TouchWorkerHeartbeat, and reads the document as tools.WorkerState, which
// this release does not change.
func TestServiceImageReportSurvivesThePredecessorWorker(t *testing.T) {
	store := retentionStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	fingerprint := strings.Repeat("a", 64)
	if err := store.RecordWorkerState(ctx, tools.WorkerState{ID: tools.WorkerStateID, InstanceID: "worker-candidate",
		ConfigurationFingerprint: fingerprint, Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	next := now.Add(time.Minute)
	report := tools.ServiceImageReport{InstanceID: "worker-candidate", UpdatedAt: now, Images: []tools.ServiceImageObservation{
		{Service: "mongo", Version: "7.0.29", Image: "docker.io/library/mongo@sha256:" + strings.Repeat("1", 64), Platform: "linux/amd64",
			State: tools.ServiceImageWaiting, ReasonCode: "service_registry_unavailable", Reason: "The service image registry is unavailable.",
			NextAttemptAt: &next, ObservedAt: now},
		{Service: "redis", Version: "7.4.2", Image: "docker.io/library/redis@sha256:" + strings.Repeat("2", 64), Platform: "linux/amd64",
			State: tools.ServiceImageAvailable, ObservedAt: now},
	}}
	if err := store.RecordServiceImageReport(ctx, report); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordServiceImageReport(ctx, tools.ServiceImageReport{InstanceID: "worker-other", UpdatedAt: now,
		Images: []tools.ServiceImageObservation{}}); !errors.Is(err, tools.ErrWorkerOwnership) {
		t.Fatalf("another Worker instance replaced the report: %v", err)
	}
	invalid := report
	invalid.Images = []tools.ServiceImageObservation{{Service: "mongo", Image: "mongo", Platform: "linux/amd64", State: "downloading", ObservedAt: now}}
	if err := store.RecordServiceImageReport(ctx, invalid); err == nil {
		t.Fatal("the validator accepted an unknown service image state")
	}
	state, stored, err := store.readWorkerObservation(ctx)
	if err != nil || stored == nil || stored.InstanceID != "worker-candidate" || len(stored.Images) != 2 ||
		stored.Images[0].State != tools.ServiceImageWaiting || stored.Images[0].NextAttemptAt == nil || !stored.Images[0].NextAttemptAt.Equal(next) {
		t.Fatalf("stored report = %+v, %v", stored, err)
	}
	if live := tools.LiveServiceImages(stored, state, time.Now().UTC()); len(live) != 2 {
		t.Fatalf("the candidate's own report is not live: %+v", live)
	}

	// Roll back: the predecessor's validator, without service_images.
	predecessor := collectionValidators()
	delete(predecessor[ToolWorkerStateCollection]["$jsonSchema"].(bson.M)["properties"].(bson.M), "service_images")
	installValidators(t, store, predecessor)
	// The candidate Worker stops; its heartbeat ages past the ownership lease.
	if _, err := store.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID},
		bson.M{"$set": bson.M{"heartbeat_at": now.Add(-2 * time.Minute)}}); err != nil {
		t.Fatalf("an ordinary write failed under the predecessor validator: %v", err)
	}
	// The predecessor Worker takes over, heartbeats and reads its state.
	if err := store.RecordWorkerState(ctx, tools.WorkerState{ID: tools.WorkerStateID, InstanceID: "worker-predecessor",
		ConfigurationFingerprint: fingerprint, Status: "ready"}); err != nil {
		t.Fatalf("predecessor registration: %v", err)
	}
	heartbeat := time.Now().UTC().Truncate(time.Millisecond)
	if err := store.TouchWorkerHeartbeat(ctx, "worker-predecessor", fingerprint, heartbeat); err != nil {
		t.Fatalf("predecessor heartbeat: %v", err)
	}
	var read tools.WorkerState
	if err := store.database.Collection(ToolWorkerStateCollection).FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Decode(&read); err != nil {
		t.Fatalf("predecessor read: %v", err)
	}
	if read.InstanceID != "worker-predecessor" || !read.HeartbeatAt.Equal(heartbeat) || read.Status != "ready" {
		t.Fatalf("predecessor read = %+v", read)
	}
	// The old report stays in the document but is no longer shown: it belongs
	// to a Worker instance that is not the live one.
	state, stored, err = store.readWorkerObservation(ctx)
	if err != nil || stored == nil || stored.InstanceID != "worker-candidate" {
		t.Fatalf("report after rollback = %+v, %v", stored, err)
	}
	if live := tools.LiveServiceImages(stored, state, time.Now().UTC()); live != nil {
		t.Fatalf("an earlier Worker's report was shown as live: %+v", live)
	}

	// Roll forward again: the candidate validator and a new Worker's report.
	installValidators(t, store, collectionValidators())
	if err := store.RecordServiceImageReport(ctx, tools.ServiceImageReport{InstanceID: "worker-predecessor", UpdatedAt: heartbeat,
		Images: []tools.ServiceImageObservation{}}); err != nil {
		t.Fatalf("report after roll-forward: %v", err)
	}
}
