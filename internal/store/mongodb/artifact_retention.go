package mongodb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

// Retention correctness depends on one ordering argument: a consumer stores
// its root and then confirms the artifact (incrementing take_seq); the
// collector reads candidates with take_seq, then reads roots, then evicts
// with take_seq unchanged. That argument needs every read below to observe
// every acknowledged write that preceded it. The supported deployment is a
// single-node MongoDB read from its primary, which guarantees this; any
// other topology is refused instead of being trusted.

var _ tools.RetentionRepository = (*Store)(nil)

var zeroFingerprint = strings.Repeat("0", 64)

// ErrRetentionTopology refuses retention on a topology whose reads may miss
// acknowledged writes.
var ErrRetentionTopology = tools.ErrRetentionTopology

func (s *Store) retentionCollection(name string) *mongo.Collection {
	return s.database.Collection(name, options.Collection().SetReadPreference(readpref.Primary()))
}

func (s *Store) checkRetentionTopology(ctx context.Context) error {
	var hello struct {
		SetName           string `bson:"setName"`
		Msg               string `bson:"msg"`
		IsWritablePrimary bool   `bson:"isWritablePrimary"`
	}
	if err := s.database.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		return fmt.Errorf("observe MongoDB topology: %w", err)
	}
	if hello.SetName != "" || hello.Msg == "isdbgrid" || !hello.IsWritablePrimary {
		return ErrRetentionTopology
	}
	return nil
}

// ConfirmArtifact is a consumer's confirmation after its root is stored. It
// succeeds only for the exact generation and LocalImage the consumer named.
func (s *Store) ConfirmArtifact(ctx context.Context, ref artifact.Ref) (tools.ConfirmOutcome, error) {
	if err := s.checkMutation(); err != nil {
		return "", err
	}
	if ref.LocalImage.Validate() != nil {
		return "", errors.New("artifact confirmation requires an exact local image")
	}
	filter := bson.M{"status": tools.ArtifactReady, "local_image": ref.LocalImage, "cleanup_pending": bson.M{"$ne": true}}
	if ref.BuildKey != "" {
		filter["_id"] = ref.BuildKey
	}
	if ref.Generation != 0 {
		filter["generation"] = ref.Generation
	}
	update := mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
		"take_seq": bson.M{"$add": bson.A{bson.M{"$ifNull": bson.A{"$take_seq", int64(0)}}, int64(1)}},
		"taken_at": "$$NOW",
	}}}}
	collection := s.retentionCollection(ToolArtifactsCollection)
	result, err := collection.UpdateMany(ctx, filter, update)
	if err != nil {
		return "", err
	}
	if result.MatchedCount > 0 {
		return tools.ArtifactConfirmed, nil
	}
	// No exact ready record matched. The ref is refused when a record with
	// its build key exists (whatever its status, generation or image) or
	// when any record names its image, as local_image or as a released
	// eviction.local_image. Only when neither exists is it unmanaged: no
	// stored link ties this ref to a managed artifact now, so retention has
	// nothing of it to evict. A Ready release published without an artifact
	// record, which admission accepts while it is the current candidate, is
	// such a ref. An error is never absence.
	clauses := bson.A{bson.M{"local_image": ref.LocalImage}, bson.M{"eviction.local_image": ref.LocalImage}}
	if ref.BuildKey != "" {
		clauses = append(clauses, bson.M{"_id": ref.BuildKey})
	}
	known := bson.M{"$or": clauses}
	count, err := collection.CountDocuments(ctx, known)
	if err != nil {
		return "", err
	}
	if count == 0 {
		return tools.ArtifactUnmanaged, nil
	}
	return tools.ArtifactRefused, nil
}

// ArtifactByLocalImage returns the ready artifact that currently names local.
func (s *Store) ArtifactByLocalImage(ctx context.Context, local artifact.LocalImage) (tools.Artifact, bool, error) {
	var a tools.Artifact
	err := s.retentionCollection(ToolArtifactsCollection).FindOne(ctx, bson.M{"status": tools.ArtifactReady, "local_image": local}, options.FindOne().SetProjection(bson.M{"build_input": 0}).SetSort(bson.D{{Key: "_id", Value: 1}})).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, false, nil
	}
	return a, err == nil, err
}

var retentionProjection = bson.M{"build_input": 0, "environment.tools": 0, "environment.services": 0, "codex_capabilities": 0, "evidence": 0, "failure_history": 0}

// ArtifactRetentionCandidates lists ready artifacts of this Engine after the
// pass cursor in stable key order. The collector decides each one; the list
// is a read, never a claim.
func (s *Store) ArtifactRetentionCandidates(ctx context.Context, after string, limit int) ([]tools.Artifact, error) {
	filter := bson.M{"status": tools.ArtifactReady}
	if after != "" {
		filter["_id"] = bson.M{"$gt": after}
	}
	cursor, err := s.retentionCollection(ToolArtifactsCollection).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit)).SetProjection(retentionProjection))
	if err != nil {
		return nil, err
	}
	var result []tools.Artifact
	err = cursor.All(ctx, &result)
	return result, err
}

// InterruptedEviction returns a failed artifact of the given Engine and
// platform whose eviction was committed but whose cleanup state no longer
// drives it, which a previous release's cleanup leaves behind. A record of
// another Engine or platform is never returned, so it cannot hide a later one
// that this Engine can resolve.
func (s *Store) InterruptedEviction(ctx context.Context, local artifact.LocalImage) (tools.Artifact, bool, error) {
	var a tools.Artifact
	err := s.retentionCollection(ToolArtifactsCollection).FindOne(ctx, bson.M{
		"status": tools.ArtifactFailed, "eviction.phase": tools.EvictionRemoving, "cleanup_pending": bson.M{"$ne": true}, "cleanup_blocked": bson.M{"$ne": true},
		"attempt.engine_id": local.EngineID, "platform": local.Platform,
		"$expr": bson.M{"$and": bson.A{bson.M{"$eq": bson.A{"$eviction.generation", "$generation"}}, bson.M{"$eq": bson.A{"$eviction.attempt_id", "$attempt.id"}}}},
	}, options.FindOne().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(retentionProjection)).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, false, nil
	}
	return a, err == nil, err
}

// ArtifactRetentionRoots reads every durable root that can name an artifact.
// It is read after the candidates, from the primary of a single-node server.
func (s *Store) ArtifactRetentionRoots(ctx context.Context) (tools.RetentionRoots, error) {
	if err := s.checkRetentionTopology(ctx); err != nil {
		return tools.RetentionRoots{}, err
	}
	roots := tools.NewRetentionRoots()
	var state struct {
		Targets   []string `bson:"target_build_keys"`
		Consumers *struct {
			Generation int64 `bson:"manager_generation"`
			Protocol   int   `bson:"protocol"`
		} `bson:"retention_consumers"`
	}
	err := s.retentionCollection(ToolWorkerStateCollection).FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Decode(&state)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return roots, err
	}
	for _, key := range state.Targets {
		roots.AddKey(key, "reconcile_target")
	}
	if c := state.Consumers; c != nil && c.Protocol == tools.RetentionConsumerProtocol {
		count, err := s.retentionCollection(ManagerLocksCollection).CountDocuments(ctx, bson.M{"_id": "manager", "generation": c.Generation, "$expr": bson.M{"$gt": bson.A{"$expires_at", "$$NOW"}}})
		if err != nil {
			return roots, err
		}
		roots.ConsumersCurrent = count == 1
	}
	profiles, err := s.retentionCollection(EnvironmentProfilesCollection).Find(ctx, bson.M{"status": bson.M{"$ne": "archived"}}, options.Find().SetProjection(bson.M{
		"desired.workspace_build_key": 1, "desired.local_image": 1, "ready.workspace_build_key": 1, "ready.local_image": 1,
		"unit_desired.local_image": 1, "unit_ready.local_image": 1,
	}))
	if err != nil {
		return roots, err
	}
	var profileRows []struct {
		Desired *struct {
			Key   string              `bson:"workspace_build_key"`
			Local artifact.LocalImage `bson:"local_image"`
		} `bson:"desired"`
		Ready *struct {
			Key   string              `bson:"workspace_build_key"`
			Local artifact.LocalImage `bson:"local_image"`
		} `bson:"ready"`
		UnitDesired *struct {
			Local artifact.LocalImage `bson:"local_image"`
		} `bson:"unit_desired"`
		UnitReady *struct {
			Local artifact.LocalImage `bson:"local_image"`
		} `bson:"unit_ready"`
	}
	if err := profiles.All(ctx, &profileRows); err != nil {
		return roots, err
	}
	for _, row := range profileRows {
		if row.Desired != nil {
			roots.AddKey(row.Desired.Key, "profile_desired")
			roots.AddImage(row.Desired.Local.ImageID, "profile_desired")
		}
		if row.Ready != nil {
			roots.AddKey(row.Ready.Key, "profile_ready")
			roots.AddImage(row.Ready.Local.ImageID, "profile_ready")
		}
		if row.UnitDesired != nil {
			roots.AddImage(row.UnitDesired.Local.ImageID, "unit_profile_desired")
		}
		if row.UnitReady != nil {
			roots.AddImage(row.UnitReady.Local.ImageID, "unit_profile_ready")
		}
	}
	sessions, err := s.retentionCollection(SessionsCollection).Find(ctx, bson.M{"status": bson.M{"$ne": string(session.StateDeleted)}}, options.Find().SetProjection(bson.M{"sandbox_image": 1, "environment.workspace_build_key": 1, "environment.local_image": 1}))
	if err != nil {
		return roots, err
	}
	var sessionRows []struct {
		Image       string `bson:"sandbox_image"`
		Environment *struct {
			Key   string              `bson:"workspace_build_key"`
			Local artifact.LocalImage `bson:"local_image"`
		} `bson:"environment"`
	}
	if err := sessions.All(ctx, &sessionRows); err != nil {
		return roots, err
	}
	for _, row := range sessionRows {
		roots.AddImage(row.Image, "session")
		if row.Environment != nil {
			roots.AddKey(row.Environment.Key, "session")
			roots.AddImage(row.Environment.Local.ImageID, "session")
		}
	}
	// Only the open projection is read: never ciphertext.
	bindings, err := s.retentionCollection(CredentialsCollection).Find(ctx, bson.M{"image_binding": bson.M{"$exists": true}}, options.Find().SetProjection(bson.M{"image_binding": 1}))
	if err != nil {
		return roots, err
	}
	var bindingRows []struct {
		Binding *struct {
			Artifact artifact.Ref         `bson:"artifact"`
			Base     *artifact.LocalImage `bson:"base"`
		} `bson:"image_binding"`
	}
	if err := bindings.All(ctx, &bindingRows); err != nil {
		return roots, err
	}
	for _, row := range bindingRows {
		if row.Binding != nil {
			roots.AddKey(row.Binding.Artifact.BuildKey, "integration_binding")
			roots.AddImage(row.Binding.Artifact.LocalImage.ImageID, "integration_binding")
			if row.Binding.Base != nil && row.Binding.Base.Validate() == nil {
				roots.AddImage(row.Binding.Base.ImageID, "integration_binding")
			}
		}
	}
	return roots, nil
}

// EvictArtifact commits the eviction of one ready artifact. The filter is the
// whole decision: the same generation, attempt and image, no consumer
// confirmation since the candidate read, no operation in progress, and ready
// and untaken for longer than the delay. Removal is then owned by cleanup.
func (s *Store) EvictArtifact(ctx context.Context, a tools.Artifact, reason string, delay time.Duration) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if a.Attempt == nil || a.Attempt.Candidate == nil || a.LocalImage.Validate() != nil {
		return false, errors.New("only a materialized ready artifact can be evicted")
	}
	before := bson.M{"$dateSubtract": bson.M{"startDate": "$$NOW", "unit": "millisecond", "amount": delay.Milliseconds()}}
	seq := bson.A{bson.M{"take_seq": a.TakeSeq}}
	if a.TakeSeq == 0 {
		seq = append(seq, bson.M{"take_seq": bson.M{"$exists": false}})
	}
	filter := bson.M{
		"_id": a.BuildKey, "status": tools.ArtifactReady, "generation": a.Generation, "local_image": a.LocalImage,
		"attempt.id": a.Attempt.ID, "attempt.candidate": bson.M{"$exists": true},
		"cleanup_pending": bson.M{"$ne": true}, "verification_requested": bson.M{"$ne": true}, "capability_retry_pending": bson.M{"$ne": true},
		"$and": bson.A{
			bson.M{"$or": seq},
			bson.M{"$expr": bson.M{"$lte": bson.A{"$updated_at", before}}},
			bson.M{"$or": bson.A{bson.M{"taken_at": bson.M{"$exists": false}}, bson.M{"$expr": bson.M{"$lte": bson.A{"$taken_at", before}}}}},
		},
	}
	update := mongo.Pipeline{
		bson.D{{Key: "$set", Value: bson.M{
			"status": tools.ArtifactFailed, "stage": "evicting", "cleanup_pending": true, "updated_at": "$$NOW",
			"eviction": bson.M{"phase": tools.EvictionRemoving, "reason": reason, "generation": "$generation", "attempt_id": "$attempt.id", "local_image": "$local_image", "started_at": "$$NOW"},
		}}},
		bson.D{{Key: "$unset", Value: bson.A{"cleanup_attempts", "cleanup_next_attempt_at", "cleanup_failure", "cleanup_blocked", "cleanup_blocked_at", "next_attempt_at"}}},
	}
	result, err := s.retentionCollection(ToolArtifactsCollection).UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

// ResolveInterruptedEviction completes an eviction whose cleanup a previous
// release finished without recording it. absent must come from an
// observation of the exact attempt locator on this Engine: it marks the
// artifact evicted; otherwise cleanup is reopened for the same attempt.
func (s *Store) ResolveInterruptedEviction(ctx context.Context, a tools.Artifact, absent bool) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	if a.Attempt == nil || a.Eviction == nil {
		return false, errors.New("interrupted eviction requires its attempt")
	}
	filter := bson.M{"_id": a.BuildKey, "status": tools.ArtifactFailed, "generation": a.Generation, "attempt.id": a.Attempt.ID,
		"eviction.phase": tools.EvictionRemoving, "eviction.generation": a.Generation, "eviction.attempt_id": a.Attempt.ID,
		"cleanup_pending": bson.M{"$ne": true}, "cleanup_blocked": bson.M{"$ne": true}}
	var update any
	if absent {
		update = mongo.Pipeline{
			bson.D{{Key: "$set", Value: bson.M{"eviction.phase": tools.EvictionEvicted, "eviction.evicted_at": "$$NOW", "stage": "evicted", "updated_at": "$$NOW"}}},
			bson.D{{Key: "$unset", Value: bson.A{"local_image", "image", "evidence"}}},
		}
	} else {
		update = bson.M{"$set": bson.M{"cleanup_pending": true}, "$unset": bson.M{"cleanup_attempts": "", "cleanup_next_attempt_at": "", "cleanup_failure": ""}}
	}
	result, err := s.retentionCollection(ToolArtifactsCollection).UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

// RequeueEvictedArtifact prepares an evicted artifact again because a root
// asks for it. It is the on-demand path; it has no cooldown and no receipt,
// and it never applies to another generation or to an ordinary failure.
func (s *Store) RequeueEvictedArtifact(ctx context.Context, key string, generation int64, maxQueued int) (tools.Artifact, error) {
	if err := s.checkMutation(); err != nil {
		return tools.Artifact{}, err
	}
	filter := bson.M{"_id": key, "status": tools.ArtifactFailed, "generation": generation, "eviction.phase": tools.EvictionEvicted, "eviction.generation": generation, "cleanup_pending": bson.M{"$ne": true}}
	for slot := 0; slot < maxQueued; slot++ {
		now := time.Now().UTC()
		var updated tools.Artifact
		err := s.database.Collection(ToolArtifactsCollection).FindOneAndUpdate(ctx, filter, bson.M{
			"$set":   bson.M{"cycle_started_at": now, "cycle_deadline": now.Add(tools.ArtifactCycleBudget), "execution_attempts": int64(0), "dependency_checks": int64(0), "build_failure_count": int64(0), "infrastructure_retries": int64(0), "progress": tools.ArtifactProgress{Stage: "queued", StageStartedAt: now, LastProgressAt: now}, "status": tools.ArtifactQueued, "stage": "waiting_for_builder", "admission_slot": slot, "updated_at": now},
			"$unset": bson.M{"next_attempt_at": "", "claimant": "", "lease_expires_at": "", "attempt": "", "image": "", "local_image": "", "evidence": "", "failure": "", "last_failure": "", "verification_requested": "", "verification_attempts": "", "verification_revision": "", "verification_next_attempt_at": "", "cleanup_attempts": "", "cleanup_next_attempt_at": "", "cleanup_failure": "", "cleanup_blocked": "", "cleanup_blocked_at": "", "eviction": ""},
		}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&updated)
		if err == nil {
			return updated, nil
		}
		if errors.Is(err, mongo.ErrNoDocuments) {
			return tools.Artifact{}, tools.ErrRetryConflict
		}
		if !mongo.IsDuplicateKeyError(err) {
			return tools.Artifact{}, err
		}
	}
	return tools.Artifact{}, tools.ErrPreparationCapacity
}

// RequestArtifactRetention asks for one more retention pass. A request made
// while a pass runs is kept: the pass completes only the revision it saw.
func (s *Store) RequestArtifactRetention(ctx context.Context) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{
		"$inc":         bson.M{"retention_requested": int64(1)},
		"$setOnInsert": bson.M{"instance_id": "pending", "configuration_fingerprint": zeroFingerprint, "status": "blocked", "heartbeat_at": time.Unix(0, 0), "requested_revision": int64(0), "completed_revision": int64(0), "target_build_keys": bson.A{}, "updated_at": time.Now().UTC()},
	}, options.UpdateOne().SetUpsert(true))
	return err
}

// RecordRetentionConsumers states that the manager of the given lock
// generation confirms artifacts before use and has published its integration
// bindings. The collector honors it only while that lease is unexpired; a
// manager of another release acquires a new generation and voids it.
func (s *Store) RecordRetentionConsumers(ctx context.Context, generation int64) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, bson.M{"_id": tools.WorkerStateID}, bson.M{
		"$set":         bson.M{"retention_consumers": bson.M{"manager_generation": generation, "protocol": tools.RetentionConsumerProtocol, "recorded_at": time.Now().UTC()}},
		"$setOnInsert": bson.M{"instance_id": "pending", "configuration_fingerprint": zeroFingerprint, "status": "blocked", "heartbeat_at": time.Unix(0, 0), "requested_revision": int64(0), "completed_revision": int64(0), "target_build_keys": bson.A{}, "updated_at": time.Now().UTC()},
	}, options.UpdateOne().SetUpsert(true))
	return err
}

// RetentionPass returns the durable pass request and its cursor.
func (s *Store) RetentionPass(ctx context.Context) (tools.RetentionPass, error) {
	var state tools.RetentionPass
	err := s.retentionCollection(ToolWorkerStateCollection).FindOne(ctx, bson.M{"_id": tools.WorkerStateID}).Decode(&state)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.RetentionPass{}, nil
	}
	return state, err
}

func liveWorkerFilter(instanceID string) bson.M {
	return bson.M{"_id": tools.WorkerStateID, "instance_id": instanceID, "$expr": bson.M{"$gt": bson.A{"$heartbeat_at", bson.M{"$dateSubtract": bson.M{"startDate": "$$NOW", "unit": "second", "amount": 30}}}}}
}

// RetentionOwnershipCurrent reports whether instanceID still owns the worker
// state with a fresh heartbeat. It only reads: a worker that lost ownership
// is not given it back.
func (s *Store) RetentionOwnershipCurrent(ctx context.Context, instanceID string) (bool, error) {
	count, err := s.retentionCollection(ToolWorkerStateCollection).CountDocuments(ctx, liveWorkerFilter(instanceID))
	return count == 1, err
}

// AdvanceRetentionPass records progress of the pass for revision. It is
// fenced by the live worker ownership, so a worker that lost it stops.
func (s *Store) AdvanceRetentionPass(ctx context.Context, instanceID string, revision int64, cursor string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	filter := liveWorkerFilter(instanceID)
	filter["retention_requested"] = bson.M{"$gte": revision}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, filter, bson.M{"$set": bson.M{"retention_pass": revision, "retention_cursor": cursor}})
	if err == nil && result.MatchedCount == 0 {
		return tools.ErrWorkerOwnership
	}
	return err
}

// CompleteRetentionPass completes revision. A later request stays pending.
func (s *Store) CompleteRetentionPass(ctx context.Context, instanceID string, revision int64) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	result, err := s.database.Collection(ToolWorkerStateCollection).UpdateOne(ctx, liveWorkerFilter(instanceID), bson.M{"$max": bson.M{"retention_completed": revision}, "$unset": bson.M{"retention_cursor": "", "retention_pass": ""}})
	if err == nil && result.MatchedCount == 0 {
		return tools.ErrWorkerOwnership
	}
	return err
}

// RequestManualEviction records the owner's request to release one ready
// generation with its image and then asks for a retention pass, so a pass
// that starts after the request reads it. A request already pending for that
// generation is kept as it is and asks for a pass again. If the pass request
// fails, the stored request waits for the next pass. ErrManualEvictionStale
// means that generation or image is no longer the ready one: a selection is
// never carried over to another generation.
func (s *Store) RequestManualEviction(ctx context.Context, key string, generation int64, imageID string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	collection := s.retentionCollection(ToolArtifactsCollection)
	current := bson.M{"_id": key, "status": tools.ArtifactReady, "generation": generation, "local_image.image_id": imageID, "cleanup_pending": bson.M{"$ne": true}}
	filter := bson.M{"$and": bson.A{current, bson.M{"$or": bson.A{
		bson.M{"manual_eviction.state": bson.M{"$ne": tools.ManualEvictionRequested}},
		bson.M{"manual_eviction.generation": bson.M{"$ne": generation}},
	}}}}
	result, err := collection.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"manual_eviction": bson.M{"generation": generation, "state": tools.ManualEvictionRequested, "requested_at": time.Now().UTC()}}})
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 {
		pending := bson.M{"$and": bson.A{current, bson.M{"manual_eviction.state": tools.ManualEvictionRequested, "manual_eviction.generation": generation}}}
		count, err := collection.CountDocuments(ctx, pending)
		if err != nil {
			return err
		}
		if count == 0 {
			return tools.ErrManualEvictionStale
		}
	}
	return s.RequestArtifactRetention(ctx)
}

// ManualEvictionCandidate returns the oldest pending request whose generation
// is still the ready one, with its take_seq.
func (s *Store) ManualEvictionCandidate(ctx context.Context) (tools.Artifact, bool, error) {
	var a tools.Artifact
	err := s.retentionCollection(ToolArtifactsCollection).FindOne(ctx, bson.M{
		"status": tools.ArtifactReady, "manual_eviction.state": tools.ManualEvictionRequested,
		"$expr": bson.M{"$eq": bson.A{"$manual_eviction.generation", "$generation"}},
	}, options.FindOne().SetSort(bson.D{{Key: "manual_eviction.requested_at", Value: 1}, {Key: "_id", Value: 1}}).SetProjection(retentionProjection)).Decode(&a)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.Artifact{}, false, nil
	}
	return a, err == nil, err
}

// DecideManualEviction records that the collector kept a requested
// generation, with its reason. Only the pending request of that generation
// changes.
func (s *Store) DecideManualEviction(ctx context.Context, a tools.Artifact, state, reason string) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	result, err := s.retentionCollection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{
		"_id": a.BuildKey, "generation": a.Generation, "manual_eviction.state": tools.ManualEvictionRequested, "manual_eviction.generation": a.Generation,
	}, bson.M{"$set": bson.M{"manual_eviction.state": state, "manual_eviction.reason": reason, "manual_eviction.decided_at": time.Now().UTC()}})
	return err == nil && result.MatchedCount == 1, err
}

// RecordRetentionHolds stores the reason a pass kept each ready generation.
// It leaves updated_at alone: that time belongs to the delay against churn.
func (s *Store) RecordRetentionHolds(ctx context.Context, kept []tools.Artifact) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	models := make([]mongo.WriteModel, 0, len(kept))
	for _, a := range kept {
		if a.RetentionHold == nil {
			continue
		}
		models = append(models, mongo.NewUpdateOneModel().
			SetFilter(bson.M{"_id": a.BuildKey, "status": tools.ArtifactReady, "generation": a.Generation}).
			SetUpdate(bson.M{"$set": bson.M{"retention_hold": a.RetentionHold}}))
	}
	if len(models) == 0 {
		return nil
	}
	_, err := s.retentionCollection(ToolArtifactsCollection).BulkWrite(ctx, models, options.BulkWrite().SetOrdered(false))
	return err
}
