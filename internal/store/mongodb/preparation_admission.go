package mongodb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/koltsovdev/pandbox/internal/tools"
)

func (s *Store) AcquirePreparationSlot(ctx context.Context, worker string, lease time.Duration) (tools.PreparationSlot, bool, error) {
	if err := s.ensurePreparationPool(ctx); err != nil {
		return tools.PreparationSlot{}, false, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return tools.PreparationSlot{}, false, err
	}
	for range preparationReservationCASAttempts {
		pool, err := s.readPreparationPool(ctx)
		if err != nil {
			return tools.PreparationSlot{}, false, err
		}
		now := time.Now().UTC()
		candidate := tools.PreparationSlot{OperationID: hex.EncodeToString(id), WorkerID: worker, Kind: "dispatch", Stage: "claiming", StartedAt: now, LeaseUntil: now.Add(lease)}
		claims, err := s.preparationClaims(ctx, pool.Slots, now)
		if err != nil {
			return tools.PreparationSlot{}, false, err
		}
		slots, candidate, admitted := planPreparationReservation(pool, claims, candidate)
		if !admitted {
			return tools.PreparationSlot{}, false, nil
		}
		requiredWorker := ""
		if pool.WorkerID == worker {
			requiredWorker = worker
		}
		saved, err := s.savePreparationSlots(ctx, pool, slots, requiredWorker)
		if err != nil {
			return tools.PreparationSlot{}, false, err
		}
		if saved {
			return candidate, true, nil
		}
	}
	return tools.PreparationSlot{}, false, nil
}
