package terminal

import (
	"context"
	"errors"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type sandboxSubscription struct {
	service *Service
	target  RuntimeTarget
	owner   Record
	monitor *sandboxMonitor
	bridge  appRuntime.AgentBridge
}

type sandboxFrame struct {
	Type        string          `json:"type"`
	Incarnation string          `json:"runtime_incarnation"`
	Terminal    runtimeTerminal `json:"terminal"`
	Agents      []string        `json:"agents"`
}

func (s *sandboxSubscription) consume(ctx context.Context) error {
	if err := s.bridge.Send(ctx, map[string]any{"type": "sandbox.subscribe", "runtime_incarnation": s.bridge.Identity().Incarnation}); err != nil {
		return err
	}
	for ctx.Err() == nil {
		frame, err := s.receive(ctx)
		if err != nil {
			return err
		}
		if err := s.dispatch(ctx, frame); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *sandboxSubscription) receive(ctx context.Context) (sandboxFrame, error) {
	readCtx, cancel := context.WithTimeout(ctx, observerFreshness)
	defer cancel()
	var frame sandboxFrame
	if err := s.bridge.Receive(readCtx, &frame); err != nil {
		return frame, err
	}
	if frame.Incarnation != s.bridge.Identity().Incarnation {
		return frame, errors.New("sandbox metadata incarnation mismatch")
	}
	return frame, nil
}

func (s *sandboxSubscription) dispatch(ctx context.Context, frame sandboxFrame) error {
	switch frame.Type {
	case "sandbox.snapshot.begin":
		s.beginSnapshot()
	case "sandbox.snapshot.end":
		s.endSnapshot()
	case "sandbox.terminal":
		return s.applyTerminal(ctx, frame.Terminal)
	case "sandbox.heartbeat":
		s.service.confirmSandboxAgents(s.monitor, frame.Agents)
	default:
		return errors.New("unsupported sandbox metadata frame")
	}
	return nil
}

func (s *sandboxSubscription) beginSnapshot() {
	s.service.streamMu.Lock()
	defer s.service.streamMu.Unlock()
	s.monitor.active = false
	s.monitor.records = map[string]Record{}
}

func (s *sandboxSubscription) endSnapshot() {
	s.service.streamMu.Lock()
	defer s.service.streamMu.Unlock()
	s.monitor.active = true
	s.monitor.lastSeen = s.service.now()
}
