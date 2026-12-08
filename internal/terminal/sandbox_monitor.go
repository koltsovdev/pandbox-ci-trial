package terminal

import (
	"context"
	"errors"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type sandboxMonitor struct {
	cancel   context.CancelFunc
	active   bool
	lastSeen time.Time
	records  map[string]Record
}

func (s *Service) startSandboxMonitor(target RuntimeTarget, record Record) {
	if record.EffectivePurpose() != PurposeWorkspace || target.Sandbox.ContainerID == "" {
		return
	}
	key := sandboxMonitorKey(target)
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.streamStopping {
		return
	}
	if s.streams == nil {
		s.streams = map[string]*sandboxMonitor{}
	}
	if s.streams[key] != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.mutationCtx)
	monitor := &sandboxMonitor{cancel: cancel, records: map[string]Record{}}
	s.streams[key] = monitor
	s.streamWG.Add(1)
	go func() { defer s.streamWG.Done(); s.runSandboxMonitor(ctx, target, record, monitor) }()
}

func (s *Service) sandboxStreamCurrent(target RuntimeTarget, record Record) bool {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	monitor := s.streams[sandboxMonitorKey(target)]
	if monitor == nil || !monitor.active || s.now().Sub(monitor.lastSeen) >= observerFreshness {
		return false
	}
	known, ok := monitor.records[record.ID]
	return ok && known.Generation == record.Generation && record.State != StateStarting && record.State != StateStopping
}

func (s *Service) runSandboxMonitor(ctx context.Context, target RuntimeTarget, owner Record, monitor *sandboxMonitor) {
	defer func() {
		s.streamMu.Lock()
		defer s.streamMu.Unlock()
		if s.streams[sandboxMonitorKey(target)] == monitor {
			delete(s.streams, sandboxMonitorKey(target))
		}
	}()
	for ctx.Err() == nil {
		done, err := s.consumeSandbox(ctx, target, owner, monitor)
		s.streamMu.Lock()
		monitor.active = false
		s.streamMu.Unlock()
		var incompatible *appRuntime.RuntimeIncompatibility
		if done || errors.Is(err, context.Canceled) || errors.As(err, &incompatible) {
			return
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		current, loadErr := s.sessions.Get(ctx, owner.OwnerID, owner.SessionID)
		if loadErr == nil && (current.Status == "deleted" || current.RuntimeIncarnation != target.Sandbox.RuntimeIncarnation) {
			return
		}
	}
}

func (s *Service) consumeSandbox(ctx context.Context, target RuntimeTarget, owner Record, monitor *sandboxMonitor) (bool, error) {
	bridge, err := s.runtime.OpenAgent(appRuntime.MetadataContext(ctx), target.Sandbox)
	if err != nil {
		return false, err
	}
	defer bridge.Close()
	subscription := sandboxSubscription{service: s, target: target, owner: owner, monitor: monitor, bridge: bridge}
	return false, subscription.consume(ctx)
}

func (s *Service) confirmSandboxAgents(monitor *sandboxMonitor, ids []string) {
	s.streamMu.Lock()
	monitor.lastSeen = s.now()
	records := make([]Record, 0, len(ids))
	for _, id := range ids {
		if record, ok := monitor.records[id]; ok {
			records = append(records, record)
		}
	}
	s.streamMu.Unlock()
	for _, record := range records {
		s.observationMu.Lock()
		observation, ok := s.observations[record.ID]
		wasStale := observation.stale
		if ok {
			observation.confirmed = s.now()
			observation.stale = false
			s.observations[record.ID] = observation
		}
		s.observationMu.Unlock()
		if wasStale {
			s.notifySession(record)
		}
	}
	// Confirmations are per observer; a healthy neighbor cannot renew a missing ID.
	s.streamMu.Lock()
	all := make([]Record, 0, len(monitor.records))
	for _, record := range monitor.records {
		all = append(all, record)
	}
	s.streamMu.Unlock()
	for _, record := range all {
		s.expireAgent(record)
	}
}

func (s *Service) closeSandboxMonitors() {
	s.streamMu.Lock()
	s.streamStopping = true
	for _, monitor := range s.streams {
		monitor.cancel()
	}
	s.streamMu.Unlock()
	s.streamWG.Wait()
}

func sandboxMonitorKey(target RuntimeTarget) string {
	return target.Sandbox.ContainerID + "/" + target.Sandbox.RuntimeIncarnation
}
