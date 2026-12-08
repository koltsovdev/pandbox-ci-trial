package sessionrecap

import (
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
)

type recapAgent struct{ prefix, history, generate, model string }

var recapAgents = map[string]recapAgent{
	agents.Codex:  {"", historyScript, generateScript, "gpt-6-luna"},
	agents.Claude: {"claude:", claudeHistoryScript, claudeGenerateScript, "haiku"},
}

func recapAgentForThread(thread string) (string, recapAgent) {
	for kind, agent := range recapAgents {
		if agent.prefix != "" && strings.HasPrefix(thread, agent.prefix) {
			return kind, agent
		}
	}
	return agents.Codex, recapAgents[agents.Codex]
}
