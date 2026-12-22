package mongodb

import (
	"github.com/koltsovdev/pandbox/internal/tools"
	"time"
)

// Worker observation and browser receipt freshness have independent budgets.
const preparationWorkerObservationAge = tools.WorkerLiveWindow

func applyPreparationWorkerHealth(result *tools.PreparationStatus, pool preparationPool, state tools.WorkerState, now time.Time) {
	if now.Sub(state.HeartbeatAt) > preparationWorkerObservationAge ||
		now.Sub(pool.AppliedAt) > preparationWorkerObservationAge ||
		pool.Effective != tools.PreparationConcurrency || pool.EffectiveRevision != pool.ConfiguredRevision {
		result.WorkerState, result.ReasonCode, result.Reason = "unavailable", "worker_unavailable", "Checking preparation state"
		return
	}
	for _, condition := range []*tools.WorkerCondition{state.Builder, state.Materializer} {
		if condition != nil && (condition.Status == "blocked" && now.Before(condition.ValidUntil) || condition.Code == "artifact_storage_full") {
			result.WorkerState, result.ReasonCode, result.Reason = "blocked", condition.Code, condition.Message
			return
		}
	}
	if state.Status == "blocked" {
		result.WorkerState, result.ReasonCode, result.Reason = "blocked", "worker_blocked", "Checking preparation state"
	}
}

func activePreparationReservations(pool preparationPool, now time.Time) ([]tools.PreparationSlot, map[string]bool, map[string]bool) {
	jobs := []tools.PreparationSlot{}
	keys, profiles := map[string]bool{}, map[string]bool{}
	for _, slot := range pool.Slots {
		if !now.Before(slot.LeaseUntil) && ((slot.Kind != "build" && slot.Kind != "unit") || slot.BuildKey == "") {
			continue
		}
		if !now.Before(slot.LeaseUntil) {
			slot.Stage = "recovering"
		}
		jobs = append(jobs, slot)
		if slot.BuildKey != "" {
			keys[slot.BuildKey] = true
		}
		if slot.ProfileID != "" {
			profiles[slot.ProfileID] = true
		}
	}
	return jobs, keys, profiles
}
