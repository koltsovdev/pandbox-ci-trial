package integrations

import "github.com/koltsovdev/pandbox/internal/agents"

// AgentLaunch reports the owner connection's launch verdict for a catalog agent.
func (s Status) AgentLaunch(kind string) (bool, string) {
	switch kind {
	case agents.Codex:
		return s.Codex.CanLaunch, s.Codex.Reason
	case agents.Claude:
		return s.Claude.CanLaunch, s.Claude.Reason
	default:
		return false, ""
	}
}
