package mongodb

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type preparationClaims struct {
	artifacts []tools.Artifact
	profiles  []environment.Profile
}

type preparationReservationPlan struct {
	candidate     tools.PreparationSlot
	kept          []tools.PreparationSlot
	claims        preparationClaims
	now           time.Time
	live          int
	recoveryIndex int
}

func (p *preparationReservationPlan) considerRecovery(key string, attempt *tools.MaterializationAttempt, slotIndex int) {
	resumes := attempt.ResumesWithoutNewSolve()
	if p.candidate.Recovery && (p.candidate.RecoveryAttemptID != nil || !resumes) {
		return
	}
	p.candidate.BuildKey = key
	p.candidate.Kind, p.candidate.Stage = "build", "recovering"
	p.candidate.Recovery = true
	p.recoveryIndex = slotIndex
	if resumes {
		p.candidate.RecoveryAttemptID = &attempt.ID
	}
}

func (p *preparationReservationPlan) expired(slot tools.PreparationSlot, artifacts map[string]tools.Artifact) bool {
	claim, known := artifacts[slot.BuildKey]
	claimExpired := known && slot.Kind == "build" && slot.Generation > 0 && slot.Generation == claim.Generation && claim.LeaseExpiresAt != nil && !p.now.Before(*claim.LeaseExpiresAt)
	return !p.now.Before(slot.LeaseUntil) || claimExpired
}

func (p *preparationReservationPlan) recoverReservations(slots []tools.PreparationSlot) {
	artifacts := map[string]tools.Artifact{}
	for _, claim := range p.claims.artifacts {
		artifacts[claim.BuildKey] = claim
	}
	for _, old := range slots {
		if !p.expired(old, artifacts) {
			p.kept = append(p.kept, old)
			p.live++
			continue
		}
		if old.Kind != "build" || old.BuildKey == "" {
			continue
		}
		// Retain every expired build until the recovery target has been chosen.
		p.considerRecovery(old.BuildKey, artifacts[old.BuildKey].Attempt, len(p.kept))
		p.kept = append(p.kept, old)
	}
}

func (p *preparationReservationPlan) countArtifactClaims() {
	known := map[string]bool{}
	for _, held := range p.kept {
		if held.BuildKey != "" {
			known[held.BuildKey] = true
		}
	}
	for _, claim := range p.claims.artifacts {
		if known[claim.BuildKey] {
			continue
		}
		if claim.LeaseExpiresAt == nil || !p.now.Before(*claim.LeaseExpiresAt) {
			p.considerRecovery(claim.BuildKey, claim.Attempt, -1)
		} else {
			p.live++
		}
	}
}

func (p *preparationReservationPlan) countProfileClaims() {
	known := map[string]bool{}
	for _, held := range p.kept {
		known[held.ProfileID] = true
	}
	for _, profile := range p.claims.profiles {
		if !known[profile.ID] {
			p.live++
		}
	}
}

func planPreparationReservation(pool preparationPool, claims preparationClaims, candidate tools.PreparationSlot, trace ...context.Context) ([]tools.PreparationSlot, tools.PreparationSlot, bool) {
	plan := preparationReservationPlan{candidate: candidate, claims: claims, now: candidate.StartedAt, kept: make([]tools.PreparationSlot, 0, len(pool.Slots)+1), recoveryIndex: -1}
	plan.recoverReservations(pool.Slots)
	plan.countArtifactClaims()
	plan.countProfileClaims()
	// A dispatched Solve is recovered first regardless of slot order. Work
	// that could start a new Solve waits until the live reservations drain.
	if plan.candidate.RecoveryAttemptID == nil && plan.live >= tools.PreparationConcurrency {
		if len(trace) != 0 {
			plan.traceHolders(trace[0], pool.Revision)
		}
		return nil, tools.PreparationSlot{}, false
	}
	if plan.recoveryIndex >= 0 {
		plan.kept = slices.Delete(plan.kept, plan.recoveryIndex, plan.recoveryIndex+1)
	}
	return append(plan.kept, plan.candidate), plan.candidate, true
}

func (p *preparationReservationPlan) traceHolders(ctx context.Context, revision int64) {
	artifacts := map[string]tools.Artifact{}
	for _, claim := range p.claims.artifacts {
		artifacts[claim.BuildKey] = claim
	}
	for _, slot := range p.kept {
		if p.expired(slot, artifacts) {
			continue
		}
		preparetrace.Record(ctx, preparetrace.Event{Event: "holder", Revision: revision, Operation: slot.OperationID,
			Kind: slot.Kind, HolderStage: slot.Stage, HolderProfile: slot.ProfileID, BuildKey: slot.BuildKey,
			Claimant: slot.WorkerID, StartedMS: slot.StartedAt.UnixMilli(), LeaseMS: slot.LeaseUntil.UnixMilli()})
	}
	for _, claim := range p.claims.artifacts {
		if claim.LeaseExpiresAt == nil || !p.now.Before(*claim.LeaseExpiresAt) || slices.ContainsFunc(p.kept, func(slot tools.PreparationSlot) bool { return slot.BuildKey == claim.BuildKey }) {
			continue
		}
		preparetrace.Record(ctx, preparetrace.Event{Event: "holder", Revision: revision, Kind: "artifact_claim", HolderStage: claim.Stage,
			BuildKey: claim.BuildKey, Claimant: claim.Claimant, LeaseMS: claim.LeaseExpiresAt.UnixMilli()})
	}
	for _, profile := range p.claims.profiles {
		if slices.ContainsFunc(p.kept, func(slot tools.PreparationSlot) bool { return slot.ProfileID == profile.ID }) {
			continue
		}
		preparetrace.Record(ctx, preparetrace.Event{Event: "holder", Revision: revision, Kind: "profile_claim", HolderStage: profile.Work.Stage,
			HolderProfile: profile.ID, Claimant: profile.Work.Claimant, StartedMS: profile.Work.StartedAt.UnixMilli(), LeaseMS: profile.Work.LeaseUntil.UnixMilli()})
	}
}
