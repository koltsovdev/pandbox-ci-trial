package chatintegrations

import (
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

// ReadyAgents returns the configured providers installed in this profile's
// admitted release, in catalog order. Create still validates admission.
func ReadyAgents(profile environment.Profile, status integrations.Status) []agents.Agent {
	_, release := profile.Admit(time.Now())
	if release == nil {
		return nil
	}
	var result []agents.Agent
	for _, agent := range agents.All() {
		available, _ := status.AgentLaunch(agent.Kind)
		installed := slices.ContainsFunc(release.Tools, func(tool environment.Tool) bool { return tool.ID == agent.ToolID })
		if available && installed {
			result = append(result, agent)
		}
	}
	return result
}

// AnswerAgentSpec uses the event's recorded author when replay spans changes
// to the model or effort. ShortView normalizes the stored selection document.
func AnswerAgentSpec(current conversation.Conversation, event conversation.Event) conversation.AgentSpec {
	spec := current.View(event.Role).Spec
	if event.Agent != "" && event.Agent != spec.Kind {
		spec = conversation.AgentSpec{Kind: event.Agent}
	}
	if _, recorded := event.Data["author_selection"]; recorded {
		if selection, ok := event.ShortView().Data["author_selection"].(map[string]any); ok {
			spec.Model, _ = selection["model"].(string)
			spec.Effort, _ = selection["effort"].(string)
		}
	}
	return spec
}
