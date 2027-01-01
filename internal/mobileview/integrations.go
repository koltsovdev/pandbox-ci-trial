package mobileview

import "time"

// Integrations is what a device sees of the owner's integrations. The
// account, the key's expiry, the sign-in's identity and the provider's text
// are not here.
type Integrations struct {
	GitLab Connected         `json:"gitlab"`
	GitHub Connected         `json:"github"`
	OpenAI Connected         `json:"openai"`
	Claude ClaudeIntegration `json:"claude"`
	Codex  CodexIntegration  `json:"codex"`
}

type Connected struct {
	Connected bool `json:"connected"`
}

// ClaudeIntegration is Claude's connection with the settings its page shows.
// Published says that the token was delivered: only then can it be checked.
type ClaudeIntegration struct {
	AgentConnection
	CheckedAt *time.Time    `json:"checked_at,omitempty"`
	Published bool          `json:"published"`
	Context   ClaudeContext `json:"context"`
}

type ClaudeContext struct {
	AutoCompact    bool   `json:"auto_compact"`
	Threshold      int    `json:"threshold"`
	PercentageBase string `json:"percentage_base"`
}

// CodexIntegration is Codex's connection. SignInRunning: a sign-in begun in
// the browser waits there to be continued; nil when that could not be read.
type CodexIntegration struct {
	AgentConnection
	CheckedAt     *time.Time `json:"checked_at,omitempty"`
	SignInRunning *bool      `json:"sign_in_running,omitempty"`
}

// WithoutTimes leaves what a change is told by: a check that only repeated
// its answer is not one.
func (i Integrations) WithoutTimes() Integrations {
	i.Claude.CheckedAt, i.Codex.CheckedAt = nil, nil
	return i
}
