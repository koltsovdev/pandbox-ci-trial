package mongodb

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func proofLocal(evidence string) artifact.LocalImage {
	proof, _ := tools.ParseArtifactEvidence(evidence)
	return proof.LocalImage
}

// Persist the locator before dispatch and exact candidate before verification.
// A takeover keeps this attempt identity, while publication uses its new fence.
func (s *Store) SaveArtifactMaterialization(ctx context.Context, a tools.Artifact, attempt *tools.MaterializationAttempt) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if attempt == nil || len(attempt.ID) != 64 || attempt.Locator != "pandbox-artifact:"+attempt.ID || attempt.EngineID == "" {
		return false, errors.New("invalid artifact materialization intent")
	}
	if _, err := hex.DecodeString(attempt.ID); err != nil {
		return false, errors.New("invalid attempt ID")
	}
	if attempt.Candidate != nil && (attempt.Candidate.Validate() != nil || attempt.Candidate.EngineID != attempt.EngineID || attempt.Candidate.Platform != a.Platform) {
		return false, errors.New("invalid local candidate")
	}
	filter := artifactClaimFilter(a, time.Now().UTC())
	if a.Attempt == nil {
		filter["attempt"] = bson.M{"$exists": false}
	} else {
		filter["attempt.id"] = a.Attempt.ID
		if a.Attempt.ID != attempt.ID {
			filter["attempt.finished"] = true
			filter["attempt.candidate"] = bson.M{"$exists": false}
			filter["attempt.output"] = bson.M{"$exists": false}
		}
	}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"attempt": attempt, "updated_at": time.Now().UTC()}})
	if err == nil && result.MatchedCount == 1 {
		return true, nil
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	stored, readErr := s.Artifact(readCtx, a.BuildKey)
	left, _ := json.Marshal(stored.Attempt)
	right, _ := json.Marshal(attempt)
	if readErr == nil && stored.Status == tools.ArtifactBuilding && stored.Generation == a.Generation && stored.Claimant == a.Claimant && stored.LeaseExpiresAt != nil && time.Now().Before(*stored.LeaseExpiresAt) && time.Now().Before(stored.CycleDeadline) && string(left) == string(right) {
		return true, nil
	}
	return false, err
}

// ReportUnavailable is an admission intent; only the existing worker verifies
// it and changes readiness. GET readers never call this mutation.
func (s *Store) ReportUnavailable(ctx context.Context, key string, local artifact.LocalImage) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if local.Validate() != nil {
		return errors.New("invalid local identity")
	}
	filter := bson.M{"status": tools.ArtifactReady, "local_image": local, "verification_requested": bson.M{"$ne": true}}
	if key != "" {
		filter["_id"] = key
	}
	// Coalesce repeated admission reports. Only a new request starts a budget;
	// its revision also fences a late result from an already completed request.
	_, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"verification_requested": true, "verification_attempts": int64(0)}, "$inc": bson.M{"verification_revision": 1}, "$unset": bson.M{"verification_next_attempt_at": ""}})
	return err
}

// ArtifactVerificationCandidate atomically reserves a bounded verification attempt.
func (s *Store) ArtifactVerificationCandidate(ctx context.Context) (tools.Artifact, bool, error) {
	if err := s.checkMutation(); err != nil {
		return tools.Artifact{}, false, err
	}
	now := time.Now().UTC()
	deadline := now.Add(tools.ArtifactVerificationTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	// Reserve before Docker dispatch. A crash/lost Mongo ACK consumes this
	// durable attempt and prevents another worker from inspecting concurrently.
	// Leave the worker's bounded completion write inside the reservation.
	next := deadline.Add(2 * time.Second)
	filter := bson.M{"status": tools.ArtifactReady, "verification_requested": true, "$and": bson.A{
		bson.M{"$or": bson.A{bson.M{"verification_next_attempt_at": bson.M{"$exists": false}}, bson.M{"verification_next_attempt_at": bson.M{"$lte": now}}}},
		bson.M{"$or": bson.A{bson.M{"capability_retry_lease_expires_at": bson.M{"$exists": false}}, bson.M{"capability_retry_lease_expires_at": bson.M{"$lte": now}}}},
	}}
	var a tools.Artifact
	err := s.database.Collection(ToolArtifactsCollection).FindOneAndUpdate(ctx, filter, bson.M{"$inc": bson.M{"verification_attempts": 1, "verification_revision": 0}, "$set": bson.M{"verification_next_attempt_at": next}}, options.FindOneAndUpdate().SetReturnDocument(options.After).SetSort(bson.D{{Key: "verification_next_attempt_at", Value: 1}, {Key: "updated_at", Value: 1}, {Key: "_id", Value: 1}})).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return a, false, nil
	}
	return a, err == nil, err
}
func (s *Store) FinishArtifactVerification(ctx context.Context, a tools.Artifact, failure *tools.Failure) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if a.VerificationNextAttemptAt == nil {
		return false, nil
	}
	now := time.Now().UTC()
	set := bson.M{"verification_requested": false, "updated_at": now}
	unset := bson.M{"verification_next_attempt_at": ""}
	increment := bson.M{"progress.revision": 1}
	if failure != nil {
		f := *failure
		set["last_failure"] = &f
		if f.Code == "artifact_image_missing" && f.Stage == "local_image_verification" {
			// The Engine confirmed the exact image is absent. Record the release
			// without scheduling any Docker cleanup. A root may requeue it.
			eviction := tools.ArtifactEviction{Phase: tools.EvictionEvicted, Reason: "image_missing", Generation: a.Generation, LocalImage: a.LocalImage, StartedAt: now, EvictedAt: &now}
			if a.Attempt != nil {
				eviction.AttemptID = a.Attempt.ID
			}
			set["status"], set["stage"], set["eviction"] = tools.ArtifactFailed, "evicted", eviction
			set["failure"], set["cleanup_pending"] = f.Message, false
			for _, key := range []string{"image", "local_image", "evidence", "probe_profile", "codex_capabilities",
				"capability_retry_pending", "capability_retry_next_attempt_at", "capability_retry_attempts",
				"capability_retry_claimant", "capability_retry_lease_expires_at", "capability_retry_failure"} {
				unset[key] = ""
			}
		} else {
			// Deferring consumes this reservation. Advance the epoch before
			// returning it to the queue so a duplicate outcome cannot finish
			// during backoff, even if the deadline has the same millisecond.
			increment["verification_revision"] = 1
			// Keep Ready and use the existing attempt budget per burst.
			delay := time.Second * time.Duration(1<<minInt64(a.VerificationAttempts, 5))
			if a.VerificationAttempts >= tools.ArtifactMaxAttempts {
				delay = tools.ArtifactRetryCooldown
				set["verification_attempts"] = int64(0)
			}
			set["verification_requested"] = true
			set["verification_next_attempt_at"] = now.Add(delay)
			delete(unset, "verification_next_attempt_at")
		}
	}
	filter := bson.M{
		"_id": a.BuildKey, "status": tools.ArtifactReady, "generation": a.Generation,
		"local_image": a.LocalImage, "verification_requested": true,
		"verification_revision": a.VerificationRevision, "verification_attempts": a.VerificationAttempts,
		"verification_next_attempt_at": bson.M{"$eq": a.VerificationNextAttemptAt, "$gt": now},
	}
	result, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, filter,
		bson.M{"$set": set, "$unset": unset, "$inc": increment})
	return err == nil && result.MatchedCount == 1, err
}
