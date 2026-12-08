package execution

// Notifications carry no data and are advisory: subscribers always reread the
// durable projection and immutable runtime journals. Subscribe before reading
// closes the race between replay catching up and a concurrent state change.
func (s *Service) subscribeProviderChanges(id string) (<-chan struct{}, func()) {
	changed := make(chan struct{}, 1)
	s.mu.Lock()
	if s.providerChanges == nil {
		s.providerChanges = map[string]map[chan struct{}]struct{}{}
	}
	if s.providerChanges[id] == nil {
		s.providerChanges[id] = map[chan struct{}]struct{}{}
	}
	s.providerChanges[id][changed] = struct{}{}
	s.mu.Unlock()
	return changed, func() {
		s.mu.Lock()
		delete(s.providerChanges[id], changed)
		if len(s.providerChanges[id]) == 0 {
			delete(s.providerChanges, id)
		}
		s.mu.Unlock()
	}
}
func (s *Service) notifyProviderChange(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for changed := range s.providerChanges[id] {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
}
