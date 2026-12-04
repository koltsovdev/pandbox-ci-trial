package mongodb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"github.com/koltsovdev/pandbox/internal/preparetrace"
	"github.com/koltsovdev/pandbox/internal/tools"
	"time"
)

func (s *Store) AcquirePreparationSlot(ctx context.Context, worker string, lease time.Duration) (tools.PreparationSlot, bool, error) {
	if err := s.ensurePreparationPool(ctx); err != nil {
		return tools.PreparationSlot{}, false, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return tools.PreparationSlot{}, false, err
	}
	for attempt := range preparationReservationCASAttempts {
		pool, err := s.readPreparationPool(ctx)
		if err != nil {
			return tools.PreparationSlot{}, false, err
		}
		preparetrace.Record(ctx, preparetrace.Event{Event: "pool_read", Revision: pool.Revision, Attempt: attempt + 1})
		now := time.Now().UTC()
		candidate := tools.PreparationSlot{OperationID: hex.EncodeToString(id), WorkerID: worker, Kind: "dispatch", Stage: "claiming", StartedAt: now, LeaseUntil: now.Add(lease)}
		claims, err := s.preparationClaims(ctx, pool.Slots, now)
		if err != nil {
			return tools.PreparationSlot{}, false, err
		}
		slots, candidate, admitted := planPreparationReservation(pool, claims, candidate, ctx)
		if !admitted {
			preparetrace.Reason(ctx, "slot_occupied")
			preparetrace.Record(ctx, preparetrace.Event{Event: "acquire", Revision: pool.Revision, Attempt: attempt + 1})
			return tools.PreparationSlot{}, false, nil
		}
		saved, err := s.savePreparationSlots(ctx, pool, slots)
		if err != nil {
			return tools.PreparationSlot{}, false, err
		}
		if saved {
			preparetrace.Grant(ctx)
			preparetrace.Record(ctx, preparetrace.Event{Event: "acquire", Reason: "admitted", Revision: pool.Revision, Attempt: attempt + 1, Operation: candidate.OperationID, Kind: candidate.Kind, BuildKey: candidate.BuildKey, StartedMS: candidate.StartedAt.UnixMilli(), LeaseMS: candidate.LeaseUntil.UnixMilli()})
			return candidate, true, nil
		}
	}
	preparetrace.Reason(ctx, "cas_exhausted")
	preparetrace.Record(ctx, preparetrace.Event{Event: "acquire", Attempt: preparationReservationCASAttempts})
	return tools.PreparationSlot{}, false, nil
}
