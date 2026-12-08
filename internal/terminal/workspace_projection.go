package terminal

import (
	"reflect"
	"strconv"
	"time"
)

// A missed inspect must not preserve a confident status forever. This budget
// includes the monitor period, bounded bridge opening and transient slot waits.
const observerFreshness = 15 * time.Second

type agentObservation struct {
	identity  string
	revision  int64
	observed  string
	confirmed time.Time
	stale     bool
}

func (s *Service) SetSessionChangeNotifier(notify func(string, string)) {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	s.onSessionChange = notify
}

func (s *Service) notifySession(record Record) {
	s.changeMu.RLock()
	notify := s.onSessionChange
	s.changeMu.RUnlock()
	if notify != nil {
		notify(record.OwnerID, record.SessionID)
	} else {
		s.notifyChange(record.OwnerID)
	}
}

func visibleTerminal(record Record) any {
	return struct {
		ID, Incarnation, Title, LaunchKind, DisplayReason         string
		Generation, TitleRevision, RecapRevision, ControllerEpoch int64
		State                                                     State
		Display                                                   DisplayState
		End                                                       EndReason
		Closed                                                    *time.Time
		Exit                                                      *int
		Agent                                                     *AgentMetadata
		CleanupStatus, CleanupReason, CloseOperationID            string
		StopRequested                                             *time.Time
		ForceClose                                                bool
	}{record.ID, record.RuntimeIncarnation, record.Title, record.LaunchKind, record.DisplayReason,
		record.Generation, record.TitleRevision, record.RecapRevision, record.ControllerEpoch,
		record.State, record.DisplayState, record.EndReason, record.ClosedAt, record.ExitCode, SemanticAgent(record.Agent),
		record.CleanupStatus, record.CleanupReason, record.CloseOperationID, record.StopRequestedAt, record.ForceCloseRequested}
}

func sameVisibleTerminal(a, b Record) bool {
	return reflect.DeepEqual(visibleTerminal(a), visibleTerminal(b))
}

func (s *Service) observeAgent(record Record) bool {
	if record.State == StateEnded {
		s.observationMu.Lock()
		delete(s.observations, record.ID)
		s.observationMu.Unlock()
		return false
	}
	if record.Agent == nil {
		return false
	}
	s.observationMu.Lock()
	defer s.observationMu.Unlock()
	if s.observations == nil {
		s.observations = map[string]agentObservation{}
	}
	now := s.now()
	s.recoveryElapsedLocked(now)
	previous := s.observations[record.ID]
	current := observationOf(record)
	changed := previous.identity != current.identity || previous.revision != current.revision || previous.observed != current.observed
	if changed || previous.confirmed.IsZero() {
		current.confirmed = now
		s.observations[record.ID] = current
		return previous.stale
	}
	return false
}

// observationOf describes the stored agent status, not yet confirmed.
func observationOf(record Record) agentObservation {
	observed := ""
	if record.Agent.ObservedAt != nil {
		observed = record.Agent.ObservedAt.String()
	}
	return agentObservation{identity: agentIdentity(record), revision: record.Agent.Revision, observed: observed}
}

// recoveryElapsedLocked reports whether a status this Manager never confirmed,
// for example one saved before a restart, has outlived the observer budget.
func (s *Service) recoveryElapsedLocked(now time.Time) bool {
	if s.observingSince.IsZero() {
		s.observingSince = now
	}
	return now.Sub(s.observingSince) >= observerFreshness
}

func (s *Service) expireAgent(record Record) {
	if record.State == StateEnded {
		return
	}
	s.observationMu.Lock()
	now := s.now()
	observation, ok := s.observations[record.ID]
	changed := ok && !observation.stale && now.Sub(observation.confirmed) >= observerFreshness
	if !ok && record.Agent != nil && s.recoveryElapsedLocked(now) {
		// Keep the unconfirmed identity so a later confirmation reports recovery.
		observation, changed = observationOf(record), true
	}
	if changed {
		observation.stale = true
		if s.observations == nil {
			s.observations = map[string]agentObservation{}
		}
		s.observations[record.ID] = observation
	}
	s.observationMu.Unlock()
	if changed {
		s.notifySession(record)
	}
}

func (s *Service) WorkspaceRecord(record Record) Record {
	if record.Agent != nil && s.agentStatusStale(record) {
		copy := *record.Agent
		copy.Activity = "unknown"
		copy.ObserverState = "degraded"
		copy.StatusReasonCode = "observer_stale"
		copy.StatusReason = "Agent observation is unavailable"
		record.Agent = &copy
	}
	return record
}

// agentStatusStale is fenced by identity: a stale observation of one terminal
// generation does not hide the status of the next one.
func (s *Service) agentStatusStale(record Record) bool {
	s.observationMu.Lock()
	defer s.observationMu.Unlock()
	now := s.now()
	observation, ok := s.observations[record.ID]
	if !ok {
		return record.State != StateEnded && s.recoveryElapsedLocked(now)
	}
	return observation.identity == agentIdentity(record) && (observation.stale || now.Sub(observation.confirmed) >= observerFreshness)
}

func agentIdentity(record Record) string {
	if record.Agent == nil {
		return ""
	}
	return record.RuntimeIncarnation + "/" + strconv.FormatInt(record.Generation, 10) + "/" + record.Agent.Kind
}
