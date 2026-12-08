package terminal

import (
	"context"
	"errors"
)

func (s *sandboxSubscription) applyTerminal(ctx context.Context, remote runtimeTerminal) error {
	current, err := s.service.repository.TerminalByID(ctx, remote.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil || !s.ownsTerminal(current, remote) {
		return err
	}
	release, err := s.service.acquireOpenOperation(ctx, current.OwnerID, current.SessionID, current.OperationID)
	if err != nil {
		return err
	}
	defer release()
	return s.applyAcceptedTerminal(ctx, remote)
}

func (s *sandboxSubscription) ownsTerminal(current Record, remote runtimeTerminal) bool {
	return current.OwnerID == s.owner.OwnerID && current.SessionID == s.owner.SessionID &&
		current.RuntimeIncarnation == s.target.Sandbox.RuntimeIncarnation && current.Generation == remote.Generation
}

func (s *sandboxSubscription) prepareTerminalTransition(current Record, remote runtimeTerminal) bool {
	if !s.ownsTerminal(current, remote) {
		return false
	}
	// A confirmed Close reply can reach Mongo before the matching metadata.
	// Its final record must leave the cache even when no new apply is needed.
	if current.State == StateEnded || current.ClosedAt != nil {
		s.retainActiveTerminal(current)
	}
	return current.ClosedAt == nil &&
		(current.State != StateEnded || remote.Status == StateEnded) &&
		(current.State != StateStopping || remote.Status != StateRunning)
}

func (s *sandboxSubscription) applyAcceptedTerminal(ctx context.Context, remote runtimeTerminal) error {
	current, err := s.service.repository.TerminalByID(ctx, remote.ID)
	if err != nil {
		return err
	}
	if !s.prepareTerminalTransition(current, remote) {
		return nil
	}
	projected, err := s.service.apply(ctx, current, remote)
	if err != nil {
		return err
	}
	s.retainActiveTerminal(projected)
	return nil
}

func (s *sandboxSubscription) retainActiveTerminal(record Record) {
	s.service.streamMu.Lock()
	if record.State == StateEnded || record.ClosedAt != nil {
		delete(s.monitor.records, record.ID)
	} else {
		s.monitor.records[record.ID] = record
	}
	s.monitor.lastSeen = s.service.now()
	s.service.streamMu.Unlock()
	if record.State == StateEnded {
		s.stopTerminalMonitor(record.ID)
	}
}

func (s *sandboxSubscription) stopTerminalMonitor(id string) {
	s.service.mu.Lock()
	cancel := s.service.monitors[id]
	s.service.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
