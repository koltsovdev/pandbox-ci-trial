package integrations

// NotifySessionChange shares the lifecycle controller's existing owner change
// notification. Only active connection checks subscribe; there is no poller.
func (s *Service) NotifySessionChange(owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for changed := range s.claudeSessionWatchers[owner] {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
}

func (s *Service) watchClaudeSession(owner string) (<-chan struct{}, func()) {
	changed := make(chan struct{}, 1)
	s.mu.Lock()
	if s.claudeSessionWatchers == nil {
		s.claudeSessionWatchers = make(map[string]map[chan struct{}]struct{})
	}
	if s.claudeSessionWatchers[owner] == nil {
		s.claudeSessionWatchers[owner] = make(map[chan struct{}]struct{})
	}
	s.claudeSessionWatchers[owner][changed] = struct{}{}
	s.mu.Unlock()
	return changed, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.claudeSessionWatchers[owner], changed)
		if len(s.claudeSessionWatchers[owner]) == 0 {
			delete(s.claudeSessionWatchers, owner)
		}
	}
}
