package execution

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// ClaudeWindow is display-only evidence from an earlier execution. It is not
// part of the execution fingerprint or the provider's compaction settings.
type ClaudeWindow struct {
	Model  string `json:"model"`
	Window int64  `json:"window"`
}

// ClaudeWindowSource is an optional display-evidence capability of the store.
type ClaudeWindowSource interface {
	LatestClaudeWindow(context.Context, string, string) (*ClaudeWindow, error)
}

func (s *Service) claudeWindow(ctx context.Context, record Record) *ClaudeWindow {
	if s.claudeWindows == nil || record.Agent == nil || record.Agent.Kind != agents.Claude || record.Agent.Model == "" {
		return nil
	}
	window, err := s.claudeWindows.LatestClaudeWindow(ctx, record.OwnerID, record.Agent.Model)
	if err != nil {
		s.logger.Warn("Claude context window unavailable", "execution_id", record.ID, "error", err)
		return nil
	}
	return window
}

// ClaudeContext is a V1 projection of the latest main-conversation request.
// Unknown provider evidence stays null; clients only render these values.
type ClaudeContext struct {
	Model          string `json:"model,omitempty" bson:"model,omitempty"`
	Used           int64  `json:"used" bson:"used"`
	Window         *int64 `json:"window" bson:"window"`
	Threshold      *int64 `json:"threshold" bson:"threshold"`
	PercentageBase string `json:"percentage_base" bson:"percentage_base"`
	Limit          *int64 `json:"limit" bson:"limit"`
	Percentage     *int64 `json:"percentage" bson:"percentage"`
}
