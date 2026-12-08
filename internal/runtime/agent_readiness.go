package runtime

import (
	"context"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

type AgentLaunchReadiness interface {
	CheckLaunch(context.Context, string, string) error
}

type AgentLaunchError struct {
	Kind        string
	Unavailable bool
	Code        string
	Reason      string
	RetryAfter  time.Duration
}

func (e *AgentLaunchError) Error() string { return fmt.Sprintf("%s: %s", e.ErrorCode(), e.Reason) }
func (e *AgentLaunchError) ErrorCode() string {
	if e.Code != "" {
		return e.Code
	}
	suffix := "_connection_required"
	if e.Unavailable {
		suffix = "_connection_unavailable"
	}
	return e.Kind + suffix
}
func (e *AgentLaunchError) Temporary() bool {
	return e.Unavailable || e.Code == e.Kind+"_connection_unavailable"
}
func (e *AgentLaunchError) Message() string {
	agent, _ := agents.Lookup(e.Kind)
	return agent.Label + " connection is not ready"
}
