package execution

import (
	"context"
	"sync"
)

type providerLock struct {
	mu    sync.Mutex
	users int
}

// Serialize one execution's scheduling/observations/cancellation without holding
// a global mutex over runtime I/O. Entries disappear after the last contender.
func (s *Service) lockProvider(id string) func() {
	s.mu.Lock()
	if s.providerLocks == nil {
		s.providerLocks = map[string]*providerLock{}
	}
	gate := s.providerLocks[id]
	if gate == nil {
		gate = &providerLock{}
		s.providerLocks[id] = gate
	}
	gate.users++
	s.mu.Unlock()
	gate.mu.Lock()
	return func() {
		gate.mu.Unlock()
		s.mu.Lock()
		gate.users--
		if gate.users == 0 {
			delete(s.providerLocks, id)
		}
		s.mu.Unlock()
	}
}

// readProviderLocked confirms a committed wait before the caller can replace
// it or leave it to another worker. The caller holds the provider lock for id.
func (s *Service) readProviderLocked(ctx context.Context, id string) (Record, error) {
	record, err := s.repository.ExecutionByID(ctx, id)
	if err == nil && record.Status == StateRetryWaiting {
		s.confirmObservedProviderCompletion(record)
	}
	return record, err
}
