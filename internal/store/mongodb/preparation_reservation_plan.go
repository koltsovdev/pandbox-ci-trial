package mongodb

import (
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type preparationClaims struct {
	artifacts []tools.Artifact
	profiles  []environment.Profile
	units     map[string]tools.ToolUnitJob
}

type preparationReservationPlan struct {
	candidate      tools.PreparationSlot
	kept           []tools.PreparationSlot
	claims         preparationClaims
	now            time.Time
	live           int
	recoveryIndex  int
	heartbeatOwned bool
}

func (p *preparationReservationPlan) considerRecovery(key string, attempt *tools.MaterializationAttempt, slotIndex int) {
	resumes := attempt.ResumesWithoutNewSolve()
	if p.candidate.Recovery && (p.candidate.RecoveryAttempt != nil || !resumes) {
		return
	}
	p.candidate.BuildKey = key
	p.candidate.Kind, p.candidate.Stage = "build", "recovering"
	p.candidate.Recovery = true
	p.recoveryIndex = slotIndex
	if resumes {
		p.candidate.RecoveryAttempt = attempt
	}
}

func (p *preparationReservationPlan) expired(slot tools.PreparationSlot, artifacts map[string]tools.Artifact) bool {
	claim, known := artifacts[slot.BuildKey]
	claimExpired := known && slot.Kind == "build" && slot.Generation > 0 && slot.Generation == claim.Generation && claim.LeaseExpiresAt != nil && !p.now.Before(*claim.LeaseExpiresAt)
	return !p.now.Before(slot.LeaseUntil) || claimExpired
}

func (p *preparationReservationPlan) canTakeOver(claim tools.Artifact) bool {
	return p.heartbeatOwned && claim.Status == tools.ArtifactBuilding && claim.Claimant != "" && claim.Claimant != p.candidate.WorkerID &&
		claim.LeaseExpiresAt != nil && p.now.Before(*claim.LeaseExpiresAt) && claim.Attempt.HasManagedDrainFence()
}

func (p *preparationReservationPlan) considerTakeover(claim tools.Artifact, slotIndex int) {
	if p.candidate.RecoveryAttempt != nil {
		return
	}
	p.considerRecovery(claim.BuildKey, claim.Attempt, slotIndex)
	p.candidate.Generation = claim.Generation
	p.candidate.RecoveryClaimant = claim.Claimant
	p.candidate.RecoveryLease = *claim.LeaseExpiresAt
}

func (p *preparationReservationPlan) recoverReservations(slots []tools.PreparationSlot) {
	artifacts := map[string]tools.Artifact{}
	dispatches := map[string]tools.Artifact{}
	for _, claim := range p.claims.artifacts {
		artifacts[claim.BuildKey] = claim
		if p.canTakeOver(claim) {
			// A dispatch can be interrupted before its build key is published.
			// Never infer the binding if more than one claim matches its worker.
			if _, duplicate := dispatches[claim.Claimant]; duplicate {
				dispatches[claim.Claimant] = tools.Artifact{}
			} else {
				dispatches[claim.Claimant] = claim
			}
		}
	}
	for _, old := range slots {
		if old.Kind == "unit" {
			unit := p.claims.units[old.BuildKey]
			// A superseded or completed attempt holds no physical capacity.
			if unit.Status != tools.ArtifactBuilding && unit.Attempt == nil {
				continue
			}
			expired := !p.now.Before(old.LeaseUntil)
			if unit.Generation != old.Generation {
				// Claim and reservation updates are separate CASes. During a
				// handoff retain a live claim under this same worker.
				if unit.Claimant != old.WorkerID || unit.LeaseUntil == nil || !p.now.Before(*unit.LeaseUntil) {
					continue
				}
				old.Generation = unit.Generation
			}
			takeOver := p.heartbeatOwned && unit.Claimant != "" && old.WorkerID == unit.Claimant && old.WorkerID != p.candidate.WorkerID
			if expired || takeOver {
				if !p.candidate.Recovery {
					p.candidate.Kind, p.candidate.Stage = "unit", "recovering"
					p.candidate.BuildKey, p.candidate.Generation = old.BuildKey, old.Generation
					p.candidate.RecoveryClaimant = old.WorkerID
					p.candidate.Recovery, p.recoveryIndex = true, len(p.kept)
				}
				p.kept = append(p.kept, old)
				continue
			}
		}
		claim := artifacts[old.BuildKey]
		if old.Kind == "build" && claim.Generation == old.Generation && retiredManagedBuild(claim) {
			// Recovery persisted the stopped Solve before its slot was removed.
			// An abandoned lease cannot occupy capacity for alias-only cleanup.
			continue
		}
		if old.Kind == "dispatch" && old.BuildKey == "" {
			claim = dispatches[old.WorkerID]
		}
		if (old.WorkerID != p.candidate.WorkerID || !p.now.Before(old.LeaseUntil)) &&
			(old.Kind == "build" || old.Kind == "dispatch") && p.canTakeOver(claim) {
			p.considerTakeover(claim, len(p.kept))
			p.kept = append(p.kept, old)
			continue
		}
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
		if known[claim.BuildKey] || retiredManagedBuild(claim) {
			continue
		}
		if p.canTakeOver(claim) {
			p.considerTakeover(claim, -1)
		} else if claim.LeaseExpiresAt == nil || !p.now.Before(*claim.LeaseExpiresAt) {
			p.considerRecovery(claim.BuildKey, claim.Attempt, -1)
		} else {
			p.live++
		}
	}
}

func retiredManagedBuild(a tools.Artifact) bool {
	return a.CleanupFailure == tools.ManagedSolveStopped && a.Attempt != nil && a.Attempt.Finished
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

func planPreparationReservation(pool preparationPool, claims preparationClaims, candidate tools.PreparationSlot) ([]tools.PreparationSlot, tools.PreparationSlot, bool) {
	plan := preparationReservationPlan{candidate: candidate, claims: claims, now: candidate.StartedAt, kept: make([]tools.PreparationSlot, 0, len(pool.Slots)+1), recoveryIndex: -1,
		heartbeatOwned: pool.WorkerID == candidate.WorkerID && pool.HeartbeatAt.After(candidate.StartedAt.Add(-workerHeartbeatLease))}
	plan.recoverReservations(pool.Slots)
	plan.countArtifactClaims()
	plan.countProfileClaims()
	// A dispatched Solve is recovered first regardless of slot order. Work
	// that could start a new Solve waits until the live reservations drain.
	if plan.candidate.RecoveryAttempt == nil && plan.live >= tools.PreparationConcurrency {
		return nil, tools.PreparationSlot{}, false
	}
	if plan.recoveryIndex >= 0 {
		plan.kept = slices.Delete(plan.kept, plan.recoveryIndex, plan.recoveryIndex+1)
	}
	return append(plan.kept, plan.candidate), plan.candidate, true
}
