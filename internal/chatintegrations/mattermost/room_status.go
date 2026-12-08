package mattermost

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

func publicAgentName(spec conversation.AgentSpec) string {
	agent, ok := agents.Lookup(spec.Kind)
	if !ok {
		return "Agent"
	}
	if _, ok := agent.Model(spec.Model); !ok {
		spec.Model = ""
	}
	if _, ok := agent.Effort(spec.Effort); !ok {
		spec.Effort = ""
	}
	label := agentDisplayName(spec)
	if spec.Kind == agents.Codex && spec.ServiceTier == conversation.ServiceTierFast {
		label += " · Fast"
	}
	return label
}

func statusCards(snapshot conversation.Snapshot, sandbox string, now time.Time) []outputCard {
	cards := make([]outputCard, 0, len(snapshot.Participants))
	for _, p := range snapshot.Participants {
		agent, _ := agents.Lookup(p.Agent.Kind)
		name := agent.Label
		if name == "" {
			name = "Agent"
		}
		title := name + " Session Info"
		if len(snapshot.Participants) == 2 {
			title = roleLabel(p.Role) + " · " + name
		}
		card := newOutputCard(title, "#5865F2")
		chatintegrations.ParticipantStatusFields(p, sandbox, now, cardPlainText.Replace, card.addField)
		cards = append(cards, card)
	}
	return cards
}
