package terminal

import "context"

func (s *Service) persistAutomaticCloseIntent(ctx context.Context, ownerID, id, key string) error {
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if record.ClosedAt != nil {
		return nil
	}
	if record.CloseOperationID != "" {
		key = record.CloseOperationID
	}
	fields := map[string]any{"close_operation_id": key, "force_close_requested": true}
	if record.StopRequestedAt == nil {
		fields["stop_requested_at"] = s.now().UTC()
	}
	var applied bool
	if record.State == StateRunning || record.State == StateStarting {
		applied, err = s.transition(ctx, id, record.State, StateStopping, fields)
	} else {
		applied, err = s.update(ctx, id, record.State, fields)
	}
	if err != nil {
		return err
	}
	if !applied {
		return ErrConflict
	}
	return nil
}
