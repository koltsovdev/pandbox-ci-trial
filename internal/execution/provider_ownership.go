package execution

import "context"

// A completed monitor indexes an attempt, while capacity recovery deliberately
// keeps the logical execution ID. Retire the old index before restoring or
// installing the next attempt; otherwise retention can evict a live replacement.
// The caller holds s.mu and has established that no monitor is live.
func (s *Service) forgetCompletedProviderMonitorLocked(id string) {
	delete(s.active, id)
	kept := s.completed[:0]
	for _, completed := range s.completed {
		if completed != id {
			kept = append(kept, completed)
		}
	}
	s.completed = kept
}
func (s *Service) restoreProviderReservation(r Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveMonitorLocked(r.ID) {
		s.forgetCompletedProviderMonitorLocked(r.ID)
	}
	s.restoreReservationLocked(r.ID, r.SessionID)
}

// Inventory must not reuse a completed-attempt fence from a stale list snapshot.
// Provider terminal transitions and retry intents share this logical owner lock.
func (s *Service) inventoryProviderReservation(ctx context.Context, id string) error {
	release := s.lockProvider(id)
	defer release()
	r, err := s.readProviderLocked(ctx, id)
	if err != nil {
		return err
	}
	if r.Status.Terminal() || r.Status == StateQueued || r.Status == StateRetryWaiting {
		return nil
	}
	s.restoreProviderReservation(r)
	return nil
}
