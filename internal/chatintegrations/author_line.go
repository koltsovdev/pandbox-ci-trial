package chatintegrations

import (
	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// AuthorLabel uses the recorded selection so a replay or a delayed update
// cannot label output with the next model.
func AuthorLabel(current conversation.Conversation, event conversation.Event) string {
	spec := AnswerAgentSpec(current, event)
	agent, known := agents.Lookup(spec.Kind)
	var label string
	if known {
		label = agent.Label
		if spec.Kind == agents.Claude {
			label = "Claude Code"
		}
		if model, ok := agent.Model(spec.Model); ok {
			label += " · " + model.Label
		}
	}
	if current.Paired() {
		role := "Primary"
		if event.Role == conversation.Peer {
			role = "Peer"
		}
		if label == "" {
			return role
		}
		return role + " · " + label
	}
	return label
}
