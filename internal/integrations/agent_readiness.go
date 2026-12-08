package integrations

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const launchObservationTimeout = 10 * time.Second

func (s *Service) CheckLaunch(ctx context.Context, owner, kind string) error {
	switch kind {
	case agents.Codex:
		return s.CheckCodexLaunch(ctx, owner)
	case agents.Claude:
		return s.CheckClaudeLaunch(ctx, owner)
	default:
		return &appRuntime.AgentLaunchError{Kind: kind, Reason: "unsupported_agent"}
	}
}

// A restart may precede the coordinator's first observation. Wake that owner and
// wait for its authoritative projection before deciding a new launch.
func (s *Service) launchStatus(ctx context.Context, owner string) (Status, error) {
	changed, unsubscribe := s.watchWorkspaceChanges(owner)
	defer unsubscribe()
	status, err := s.Status(ctx, owner)
	s.mu.Lock()
	started := s.coordinatorStarted && !s.stopping
	s.mu.Unlock()
	if err != nil || !started || !pendingLaunchObservation(status.Codex) {
		return status, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, launchObservationTimeout)
	defer cancel()
	s.wakeCodexConnectionCoordinator()
	for {
		select {
		case <-waitCtx.Done():
			return status, waitCtx.Err()
		case <-s.ctx.Done():
			return status, s.ctx.Err()
		case <-changed:
			status, err = s.Status(waitCtx, owner)
			if err != nil || !pendingLaunchObservation(status.Codex) {
				return status, err
			}
		}
	}
}
func pendingLaunchObservation(status CodexConnectionStatus) bool {
	switch status.Reason {
	case "owner_check_pending", "owner_recovering", "verification_stale":
		return true
	default:
		return false
	}
}
