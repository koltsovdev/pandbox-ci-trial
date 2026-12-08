package integrations

import "time"

// WorkspaceLoginFlow retains the last completion after its durable login
// owner is removed, so subscribers can finish an in-flight cancellation.
func (s *Service) WorkspaceLoginFlow(ownerID string) (LoginFlow, error) {
	s.mu.Lock()
	s.pruneFlowsLocked(time.Now().UTC())
	var latest *flowState
	for _, state := range s.flows {
		if state.ownerID == ownerID && (latest == nil || state.flow.CreatedAt.After(latest.flow.CreatedAt)) {
			latest = state
		}
	}
	if latest != nil {
		flow := latest.flow
		s.mu.Unlock()
		return s.withLoginTerminal(ownerID, flow), nil
	}
	s.mu.Unlock()
	return s.CurrentLoginFlow(ownerID)
}

func (s *Service) SetChangeNotifier(notify func(string)) {
	s.notifyMu.Lock()
	defer s.notifyMu.Unlock()
	s.onChange = notify
}

func (s *Service) notifyWorkspace(ownerID string) {
	s.notifyMu.RLock()
	notify := s.onChange
	for changed := range s.workspaceWatchers[ownerID] {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	s.notifyMu.RUnlock()
	if notify != nil {
		notify(ownerID)
	}
}

// Subscribe before reading the projection so a concurrent publication cannot
// be lost between the read and the wait. Notifications coalesce per owner.
func (s *Service) watchWorkspaceChanges(ownerID string) (<-chan struct{}, func()) {
	changed := make(chan struct{}, 1)
	s.notifyMu.Lock()
	if s.workspaceWatchers == nil {
		s.workspaceWatchers = make(map[string]map[chan struct{}]struct{})
	}
	if s.workspaceWatchers[ownerID] == nil {
		s.workspaceWatchers[ownerID] = make(map[chan struct{}]struct{})
	}
	s.workspaceWatchers[ownerID][changed] = struct{}{}
	s.notifyMu.Unlock()
	return changed, func() {
		s.notifyMu.Lock()
		defer s.notifyMu.Unlock()
		delete(s.workspaceWatchers[ownerID], changed)
		if len(s.workspaceWatchers[ownerID]) == 0 {
			delete(s.workspaceWatchers, ownerID)
		}
	}
}
