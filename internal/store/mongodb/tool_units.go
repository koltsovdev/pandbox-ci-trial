package mongodb

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func toolUnitValidator() bson.M {
	return jsonSchema([]string{"input", "verification", "status", "stage", "generation", "created_at", "updated_at"}, bson.M{
		"input": bson.M{"bsonType": "object"}, "verification": bson.M{"bsonType": "object"},
		"status":     bson.M{"enum": bson.A{tools.ArtifactQueued, tools.ArtifactBuilding, tools.ArtifactReady, tools.ArtifactFailed}},
		"stage":      bson.M{"bsonType": "string", "minLength": 1},
		"generation": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
		"created_at": bson.M{"bsonType": "date"}, "updated_at": bson.M{"bsonType": "date"},
	})
}

func (s *Store) toolUnits() *mongo.Collection {
	return s.retentionCollection(ToolUnitsCollection)
}

func (s *Store) EnsureToolUnit(ctx context.Context, want tools.ToolUnitJob, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	want.CreatedAt, want.UpdatedAt = now, now
	want.Status, want.Stage = tools.ArtifactQueued, tools.UnitFreeze
	collection := s.toolUnits()
	_, err := collection.UpdateOne(ctx, bson.M{"_id": want.Key}, bson.M{"$setOnInsert": want}, options.UpdateOne().SetUpsert(true))
	if err != nil && !mongo.IsDuplicateKeyError(err) {
		return err
	}
	// A changed verifier retries a terminal failure or reprobes a published
	// installation. An in-flight unit keeps its original verifier and claim.
	failed := bson.M{"$eq": bson.A{"$status", tools.ArtifactFailed}}
	refresh := bson.M{"$in": bson.A{"$status", bson.A{tools.ArtifactReady, tools.ArtifactFailed}}}
	waiting := bson.M{"$switch": bson.M{"branches": bson.A{
		bson.M{"case": bson.M{"$eq": bson.A{bson.M{"$type": "$published"}, "object"}}, "then": "waiting_for_verifier"},
		bson.M{"case": bson.M{"$eq": bson.A{bson.M{"$type": "$frozen"}, "binData"}}, "then": "waiting_for_builder"},
	}, "default": tools.UnitFreeze}}
	_, err = collection.UpdateOne(ctx, bson.M{
		"_id": want.Key, "verification": bson.M{"$ne": want.Verification}, "status": bson.M{"$ne": tools.ArtifactBuilding},
		"stage": bson.M{"$ne": tools.UnitRetiring},
	}, mongo.Pipeline{bson.D{{Key: "$set", Value: bson.M{
		"verification": want.Verification, "updated_at": now,
		"status":          bson.M{"$cond": bson.A{refresh, tools.ArtifactQueued, "$status"}},
		"stage":           bson.M{"$cond": bson.A{refresh, waiting, "$stage"}},
		"last_failure":    bson.M{"$cond": bson.A{failed, "$$REMOVE", "$last_failure"}},
		"failures":        bson.M{"$cond": bson.A{failed, "$$REMOVE", "$failures"}},
		"next_attempt_at": bson.M{"$cond": bson.A{failed, "$$REMOVE", "$next_attempt_at"}},
	}}}})
	return err
}

func (s *Store) ListToolUnits(ctx context.Context, keys []string) (map[string]tools.ToolUnitJob, error) {
	result := make(map[string]tools.ToolUnitJob, len(keys))
	if len(keys) == 0 {
		return result, nil
	}
	cursor, err := s.toolUnits().Find(ctx, bson.M{"_id": bson.M{"$in": keys}}, options.Find().SetProjection(bson.M{"frozen": 0}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var job tools.ToolUnitJob
		if err := cursor.Decode(&job); err != nil {
			return nil, err
		}
		result[job.Key] = job
	}
	return result, cursor.Err()
}

func (s *Store) ToolUnitSourceWait(ctx context.Context, source string, now time.Time) (*time.Time, error) {
	if source == "" {
		return nil, nil
	}
	var row struct {
		Next *time.Time `bson:"next_attempt_at"`
	}
	err := s.toolUnits().FindOne(ctx, bson.M{"source": source, "last_failure.source": source, "status": tools.ArtifactQueued,
		"next_attempt_at": bson.M{"$gt": now}}, options.FindOne().SetSort(bson.D{{Key: "next_attempt_at", Value: -1}}).
		SetProjection(bson.M{"next_attempt_at": 1})).Decode(&row)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	return row.Next, err
}

func (s *Store) toolUnitSourceWaits(ctx context.Context, sources []string, now time.Time) (map[string]tools.UpstreamWait, error) {
	waits := map[string]tools.UpstreamWait{}
	if len(sources) == 0 {
		return waits, nil
	}
	cursor, err := s.toolUnits().Find(ctx, bson.M{"source": bson.M{"$in": sources}, "status": tools.ArtifactQueued,
		"last_failure.source": bson.M{"$in": sources}, "next_attempt_at": bson.M{"$gt": now}},
		options.Find().SetProjection(bson.M{"source": 1, "next_attempt_at": 1, "last_failure": 1}))
	if err != nil {
		return nil, err
	}
	defer cursor.Close(ctx)
	for cursor.Next(ctx) {
		var row tools.ToolUnitJob
		if err := cursor.Decode(&row); err != nil {
			return nil, err
		}
		if row.LastFailure != nil && row.Source == row.LastFailure.Source && row.NextAttempt != nil && row.NextAttempt.After(waits[row.Source].Due) {
			waits[row.Source] = tools.UpstreamWait{Source: row.Source, Due: *row.NextAttempt, Code: row.LastFailure.Code, Reason: row.LastFailure.Message}
		}
	}
	return waits, cursor.Err()
}

func (s *Store) ClaimToolUnit(ctx context.Context, demand map[string]environment.PreparationOrder, phase, worker string, now time.Time, lease time.Duration) (tools.ToolUnitJob, bool, error) {
	if err := s.checkMutation(); err != nil {
		return tools.ToolUnitJob{}, false, err
	}
	keys := make([]string, 0, len(demand))
	for key := range demand {
		keys = append(keys, key)
	}
	due := bson.M{"$or": bson.A{
		bson.M{"status": tools.ArtifactQueued, "$or": bson.A{bson.M{"next_attempt_at": bson.M{"$exists": false}}, bson.M{"next_attempt_at": bson.M{"$lte": now}}}},
		bson.M{"status": tools.ArtifactBuilding, "lease_until": bson.M{"$lte": now}},
	}}
	due["_id"] = bson.M{"$in": keys}
	due["frozen"] = bson.M{"$exists": phase != tools.UnitFreeze}
	var jobs []tools.ToolUnitJob
	cursor, err := s.toolUnits().Find(ctx, due, options.Find().SetProjection(bson.M{"frozen": 0}))
	if err != nil {
		return tools.ToolUnitJob{}, false, err
	}
	if err := cursor.All(ctx, &jobs); err != nil {
		return tools.ToolUnitJob{}, false, err
	}
	// The demand snapshot is the scheduling boundary. A request observed
	// after this read is considered at the next dispatch and never cancels it.
	slices.SortFunc(jobs, func(a, b tools.ToolUnitJob) int {
		if (a.Attempt != nil) != (b.Attempt != nil) {
			if a.Attempt != nil {
				return -1
			}
			return 1
		}
		left, right := demand[a.Key], demand[b.Key]
		left.QueuedAt, right.QueuedAt = a.CreatedAt, b.CreatedAt
		return left.Compare(right)
	})
	checked := map[string]bool{}
	for _, job := range jobs {
		if source := job.AcquisitionSource(); source != "" {
			if _, ok := checked[source]; !ok {
				next, err := s.ToolUnitSourceWait(ctx, source, now)
				if err != nil {
					return tools.ToolUnitJob{}, false, err
				}
				checked[source] = next != nil
			}
			if checked[source] {
				continue
			}
		}
		due["_id"], due["generation"], due["status"] = job.Key, job.Generation, job.Status
		stage := phase
		if phase == tools.UnitBuild && job.Published != nil {
			stage = tools.UnitVerify
		}
		var claimed tools.ToolUnitJob
		err := s.toolUnits().FindOneAndUpdate(ctx, due, bson.M{
			"$set":   bson.M{"status": tools.ArtifactBuilding, "stage": stage, "claimant": worker, "lease_until": now.Add(lease), "updated_at": now},
			"$unset": bson.M{"next_attempt_at": ""},
			"$inc":   bson.M{"generation": 1},
		}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&claimed)
		if !errors.Is(err, mongo.ErrNoDocuments) {
			return claimed, err == nil, err
		}
	}
	return tools.ToolUnitJob{}, false, nil
}

func unitFence(job tools.ToolUnitJob, now time.Time) bson.M {
	return bson.M{"_id": job.Key, "generation": job.Generation, "claimant": job.Claimant,
		"lease_until": bson.M{"$gt": now}, "status": tools.ArtifactBuilding, "verification": job.Verification}
}

func (s *Store) ClaimInterruptedToolUnit(ctx context.Context, previous tools.PreparationSlot, worker string, now time.Time, lease time.Duration) (tools.ToolUnitJob, bool, error) {
	if err := s.checkMutation(); err != nil {
		return tools.ToolUnitJob{}, false, err
	}
	if !previous.Recovery || previous.Kind != "unit" || previous.WorkerID != worker || previous.BuildKey == "" {
		return tools.ToolUnitJob{}, false, tools.ErrWorkerOwnership
	}
	var job tools.ToolUnitJob
	filter := bson.M{"_id": previous.BuildKey, "generation": previous.Generation, "$or": bson.A{
		bson.M{"status": tools.ArtifactBuilding, "claimant": previous.RecoveryClaimant},
		bson.M{"status": tools.ArtifactQueued, "attempt": bson.M{"$exists": true}},
	}}
	err := s.toolUnits().FindOneAndUpdate(ctx, filter, bson.M{"$set": bson.M{
		"status": tools.ArtifactBuilding, "claimant": worker, "lease_until": now.Add(lease), "updated_at": now,
	}, "$inc": bson.M{"generation": 1}, "$unset": bson.M{"next_attempt_at": ""}},
		options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&job)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return tools.ToolUnitJob{}, false, nil
	}
	return job, err == nil, err
}

func clearUnitClaim() bson.M { return bson.M{"claimant": "", "lease_until": ""} }

func (s *Store) SaveToolUnitInput(ctx context.Context, job tools.ToolUnitJob, input []byte, digest string, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter := unitFence(job, now)
	filter["frozen"], filter["stage"] = bson.M{"$exists": false}, tools.UnitFreeze
	unset := clearUnitClaim()
	unset["last_failure"], unset["failures"] = "", ""
	r, err := s.toolUnits().UpdateOne(ctx, filter, bson.M{"$set": bson.M{
		"frozen": input, "frozen_digest": digest, "status": tools.ArtifactQueued, "stage": "waiting_for_builder", "updated_at": now,
	}, "$unset": unset})
	return err == nil && r.MatchedCount == 1, err
}

func (s *Store) SaveToolUnitAttempt(ctx context.Context, job tools.ToolUnitJob, attempt tools.ToolUnitAttempt, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter := unitFence(job, now)
	filter["frozen_digest"] = job.FrozenDigest
	r, err := s.toolUnits().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"attempt": attempt, "updated_at": now}})
	return err == nil && r.MatchedCount == 1, err
}

func (s *Store) CompleteToolUnit(ctx context.Context, job tools.ToolUnitJob, result tools.ToolUnitResult, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	unit := result.Unit
	if job.Attempt == nil || unit.Validate() != nil || unit.QueueKey != job.Key || unit.EngineID != job.Attempt.EngineID ||
		unit.InstallKey != job.Attempt.InstallKey || unit.Verification != job.Verification.Key(unit.InstallKey) {
		return false, errors.New("tool unit evidence does not match the claimed attempt")
	}
	filter := unitFence(job, now)
	filter["attempt.id"] = job.Attempt.ID
	filter["frozen_digest"] = job.FrozenDigest
	if job.Published != nil {
		filter["published.attempt_id"] = job.Published.AttemptID
		if !unit.SameToolGeneration(*job.Published) {
			return false, errors.New("tool unit reverification changed the installation")
		}
	} else if unit.Volume != job.Attempt.Volume || unit.AttemptID != job.Attempt.ID {
		return false, errors.New("published tool unit volume differs from its attempt")
	}
	unset := clearUnitClaim()
	unset["attempt"], unset["last_failure"], unset["failures"] = "", "", ""
	set := bson.M{"published": unit, "status": tools.ArtifactReady, "stage": "verified", "updated_at": now}
	if result.Codex != nil {
		set["codex"], set["probe_profile"] = result.Codex, result.ProbeProfile
	}
	r, err := s.toolUnits().UpdateOne(ctx, filter, bson.M{"$set": set, "$unset": unset})
	if err == nil && r.MatchedCount == 1 {
		return true, nil
	}
	readback, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	rows, readErr := s.ListToolUnits(readback, []string{job.Key})
	stored := rows[job.Key]
	if readErr == nil && stored.Generation == job.Generation && stored.Status == tools.ArtifactReady &&
		stored.Published != nil && stored.Published.SameToolGeneration(unit) && stored.Published.Verification == unit.Verification {
		return true, nil
	}
	return false, err
}

func (s *Store) FailToolUnit(ctx context.Context, job tools.ToolUnitJob, failure tools.Failure, discarded bool, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	failure.OccurredAt = now
	set := bson.M{"status": tools.ArtifactFailed, "stage": "failed", "last_failure": failure, "updated_at": now}
	unset := clearUnitClaim()
	if discarded {
		unset["attempt"] = ""
	}
	if failure.Class == tools.FailureInfrastructure || !discarded {
		set["status"], set["stage"], set["failures"] = tools.ArtifactQueued, "retry_wait", job.Failures+1
		set["next_attempt_at"] = now.Add(min(time.Hour, tools.UpstreamRetryDelay(job.Failures+1, failure.RetryAfter)))
	}
	r, err := s.toolUnits().UpdateOne(ctx, unitFence(job, now), bson.M{"$set": set, "$unset": unset})
	return err == nil && r.MatchedCount == 1, err
}

func (s *Store) RetryToolUnit(ctx context.Context, job tools.ToolUnitJob, now time.Time) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	stage := tools.UnitFreeze
	if job.FrozenDigest != "" {
		stage = "waiting_for_builder"
	}
	_, err := s.toolUnits().UpdateOne(ctx, bson.M{"_id": job.Key, "generation": job.Generation,
		"verification": job.Verification, "status": tools.ArtifactFailed, "stage": "failed"}, bson.M{
		"$set":   bson.M{"status": tools.ArtifactQueued, "stage": stage, "updated_at": now},
		"$unset": bson.M{"next_attempt_at": "", "last_failure": "", "failures": ""},
	})
	return err
}

func toolUnitUseFilter(unit artifact.ToolUnit) bson.M {
	return bson.M{"_id": unit.QueueKey, "published.install_key": unit.InstallKey, "published.attempt_id": unit.AttemptID,
		"stage":               bson.M{"$ne": tools.UnitRetiring},
		"published.engine_id": unit.EngineID, "published.volume": unit.Volume, "published.manifest_sha256": unit.ManifestSHA256}
}

func (s *Store) ConfirmToolUnitUse(ctx context.Context, units []artifact.ToolUnit) (bool, error) {
	if len(units) == 0 {
		return true, nil
	}
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	clauses := make(bson.A, 0, len(units))
	for _, unit := range units {
		if err := unit.Validate(); err != nil {
			return false, err
		}
		clauses = append(clauses, toolUnitUseFilter(unit))
	}
	r, err := s.toolUnits().UpdateMany(ctx, bson.M{"$or": clauses}, bson.M{"$inc": bson.M{"take_seq": int64(1)}})
	return err == nil && r.MatchedCount == int64(len(units)), err
}

func (s *Store) RecordToolUnitLoss(ctx context.Context, unit artifact.ToolUnit) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	unset := clearUnitClaim()
	unset["published"], unset["codex"], unset["probe_profile"], unset["next_attempt_at"] = "", "", "", ""
	_, err := s.toolUnits().UpdateOne(ctx, toolUnitUseFilter(unit), bson.M{"$set": bson.M{
		"status": tools.ArtifactQueued, "stage": "waiting_for_builder", "updated_at": time.Now().UTC(),
	}, "$unset": unset, "$inc": bson.M{"generation": 1}})
	return err
}
