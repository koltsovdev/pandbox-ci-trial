package mongodb

import (
	"context"
	"errors"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Freezing and service materialization are owned steps of the existing profile
// lifecycle. Waiting for a workspace artifact never consumes a step attempt.
func (s *Store) ClaimEnvironmentPreparation(ctx context.Context, p environment.Profile, stage, target, worker string, now time.Time) (environment.PreparationWork, bool, error) {
	if err := s.checkMutation(); err != nil {
		return environment.PreparationWork{}, false, err
	}
	var current environment.Profile
	err := s.profileCollection().FindOne(ctx, bson.M{"_id": p.ID, "revision": p.Revision, "active": true}).Decode(&current)
	if errors.Is(err, mongo.ErrNoDocuments) {
		preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "profile_changed"})
		return environment.PreparationWork{}, false, nil
	}
	if err != nil {
		return environment.PreparationWork{}, false, err
	}
	w := environment.PreparationWork{Stage: stage, Target: target, StartedAt: now, Deadline: now.Add(12 * time.Minute)}
	filter := bson.M{"_id": p.ID, "revision": p.Revision, "active": true}
	fenceEnvironmentRetryIntent(filter, current)
	reuseAttempt := false
	if old := current.Work; old != nil {
		filter["work.fence"] = old.Fence
		w.Fence = old.Fence
		if old.Phase == "running" && now.Before(old.LeaseUntil) && now.Before(old.Deadline) {
			preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "active_lease", HolderStage: old.Stage, Claimant: old.Claimant, LeaseMS: old.LeaseUntil.UnixMilli()})
			return w, false, nil
		}
		if old.Stage == stage && old.Target == target {
			w = *old
			retry := current.RetryRequested && current.RetryWorkFence == old.Fence && old.Phase == "failed"
			if retry {
				w.Attempts = 0
				w.StartedAt = now
				w.Deadline = now.Add(12 * time.Minute)
			} else {
				// A known busy reply means the confirmation did not start.
				// Keep its reserved attempt even if another Worker takes it.
				reuseAttempt = old.IsSandboxConfirmation() && old.Phase == "retry_wait" && old.ReasonCode == environment.ProbeBusyCode
				if old.Phase == "failed" || old.Phase == "idle" {
					preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "parked"})
					return w, false, nil
				}
				if old.IsSandboxConfirmation() && !reuseAttempt && (old.Phase == "running" || old.Claimant != worker) {
					preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "interrupted"})
					const message = "Sandbox confirmation was interrupted. Retry to run another check."
					filter["work.phase"] = old.Phase
					_, err = s.profileCollection().UpdateOne(ctx, filter, bson.M{
						"$set": bson.M{"work.phase": "failed", "work.reason_code": "sandbox_confirmation_interrupted", "work.reason": message,
							"work.updated_at": now, "status": "failed", "failure": message, "updated_at": now},
						"$unset": bson.M{"work.claimant": "", "work.next_attempt_at": ""},
					})
					return w, false, err
				}
				if old.NextAttemptAt != nil && now.Before(*old.NextAttemptAt) {
					preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "retry_not_due"})
					return w, false, nil
				}
				if !now.Before(old.Deadline) || (!reuseAttempt && old.Attempts >= tools.ArtifactMaxAttempts) {
					preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "exhausted"})
					_, err = s.profileCollection().UpdateOne(ctx, filter, bson.M{"$set": bson.M{"work.phase": "failed", "work.reason_code": "profile_retry_exhausted", "work.reason": "Preparation stopped after its retry budget was exhausted.", "work.updated_at": now, "status": "failed", "failure": "Preparation stopped after its retry budget was exhausted."}})
					return w, false, err
				}
			}
		}
	} else {
		filter["work"] = bson.M{"$exists": false}
	}
	w.Fence++
	if !reuseAttempt {
		w.Attempts++
	}
	w.Claimant = worker
	w.LeaseUntil = now.Add(4*time.Minute + 10*time.Second)
	w.Phase = "running"
	w.StageStartedAt = now
	w.UpdatedAt = now
	w.NextAttemptAt = nil
	w.Reason = ""
	w.ReasonCode = ""
	set := bson.M{"work": w, "status": "preparing", "failure": "", "updated_at": now}
	if current.RetryRequested && current.RetryWorkFence > 0 && current.Work != nil && current.RetryWorkFence == current.Work.Fence {
		set["retry_requested"] = false
	}
	var result environment.Profile
	err = s.profileCollection().FindOneAndUpdate(ctx, filter, bson.M{"$set": set}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&result)
	if errors.Is(err, mongo.ErrNoDocuments) {
		preparetrace.Record(ctx, preparetrace.Event{Event: "claim_declined", Reason: "claim_cas_changed"})
		return w, false, nil
	}
	if err != nil {
		var stored environment.Profile
		if readErr := s.profileCollection().FindOne(ctx, bson.M{"_id": p.ID}).Decode(&stored); readErr == nil && stored.Revision == p.Revision && stored.Work != nil && stored.Work.Fence == w.Fence && stored.Work.Claimant == worker && stored.Work.Phase == "running" && now.Before(stored.Work.LeaseUntil) {
			return *stored.Work, true, nil
		}
	}
	return w, err == nil, err
}

func (s *Store) FinishEnvironmentPreparation(ctx context.Context, p environment.Profile, w environment.PreparationWork, failure *tools.Failure, now time.Time) (bool, error) {
	if err := s.checkMutation(); err != nil {
		return false, err
	}
	filter := bson.M{"_id": p.ID, "revision": p.Revision, "active": true, "work.fence": w.Fence, "work.claimant": w.Claimant, "work.phase": "running", "work.lease_until": bson.M{"$gt": now}}
	if !now.Before(w.Deadline) && failure == nil {
		failure = &tools.Failure{Class: tools.FailureConfiguration, Code: "profile_retry_exhausted", Message: "Preparation stopped after its retry budget was exhausted."}
	}
	set := bson.M{"work.phase": "idle", "work.updated_at": now, "updated_at": now}
	if failure != nil {
		busy := w.IsSandboxConfirmation() && failure.Class == tools.FailureInfrastructure && failure.Code == environment.ProbeBusyCode
		delay := 5 * time.Second
		if !busy {
			delay <<= uint(minInt64(w.Attempts-1, 3))
		}
		next := now.Add(delay)
		phase := "failed"
		if failure.Class == tools.FailureInfrastructure && (busy || w.Attempts < tools.ArtifactMaxAttempts) && next.Before(w.Deadline) {
			phase = "retry_wait"
			set["work.next_attempt_at"] = next
		}
		set["work.phase"] = phase
		set["work.reason_code"] = failure.Code
		set["work.reason"] = failure.Message
		set["failure"] = failure.Message
		if phase == "failed" {
			set["status"] = "failed"
		} else {
			set["status"] = "preparing"
		}
	}
	update := bson.M{"$set": set}
	if !w.IsSandboxConfirmation() || set["work.phase"] != "retry_wait" {
		update["$unset"] = bson.M{"work.claimant": ""}
	}
	result, err := s.profileCollection().UpdateOne(ctx, filter, update)
	return err == nil && result.MatchedCount == 1, err
}

// A claim must consume exactly the Retry intent it observed. Conversely, Retry
// admission must not cross a claim which has already selected different inputs.
func fenceEnvironmentRetryIntent(filter bson.M, current environment.Profile) {
	filter["retry_sequence"] = current.RetrySequence
	if current.RetrySequence == 0 {
		// Zero-valued fields are omitted by the current Profile BSON schema.
		filter["retry_sequence"] = bson.M{"$in": bson.A{int64(0), nil}}
	}
	if current.RetryRequested {
		filter["retry_requested"] = true
	} else {
		filter["retry_requested"] = bson.M{"$ne": true}
	}
}
