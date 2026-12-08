package runtime

import "context"

const ClaudeTokenPath = "/var/lib/pandbox-claude-auth/current/token"
const ClaudeLauncher = "/opt/pandbox/runtime/bin/pandbox-claude-launch"

// Projection revisions must round-trip through the Linux helper's JSON number.
const ClaudeMaxProjectionRevision = 1<<53 - 1

type ClaudeAuthPublisher interface {
	PublishClaudeAuth(context.Context, string, string, int64, []byte, ClaudeContextSettings) error
}

// ClaudeContextSettings applies to the next Claude process, including resumed turns.
type ClaudeContextSettings struct {
	AutoCompact    bool   `json:"auto_compact"`
	Threshold      int    `json:"threshold"`
	PercentageBase string `json:"percentage_base"`
}

// The managed context policy bounds, defined once for the Go component.
const (
	ClaudeThresholdMin       = 100000
	ClaudeThresholdMax       = 1000000
	ClaudeThresholdDefault   = 400000
	ClaudePercentOfThreshold = "threshold"
	ClaudePercentOfWindow    = "window"
)

func DefaultClaudeContextSettings() ClaudeContextSettings {
	return ClaudeContextSettings{AutoCompact: true, Threshold: ClaudeThresholdDefault, PercentageBase: ClaudePercentOfThreshold}
}
func (s ClaudeContextSettings) Valid() bool {
	return s.Threshold >= ClaudeThresholdMin && s.Threshold <= ClaudeThresholdMax && (s.PercentageBase == ClaudePercentOfThreshold || s.PercentageBase == ClaudePercentOfWindow)
}
