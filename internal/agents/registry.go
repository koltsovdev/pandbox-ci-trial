// Package agents defines the agents supported by V1. Persisted kinds and runtime
// capabilities are wire identities; changing a display name must not change them.
package agents

// Agent is one supported agent. Models and Efforts are the release-managed
// catalog V1 offers for new selections; it changes only with a V1 release.
type Agent struct {
	Kind               string
	ToolID             string
	Capability         string
	Launcher           string
	ObserverCapability string
	Label              string
	Models             []Model
	Efforts            []Effort
}

// Model is one selectable model. ID is passed to the agent unchanged.
// SupportsEffort reports whether the model accepts the agent's effort levels.
type Model struct {
	ID             string
	Label          string
	SupportsEffort bool
}

// Effort is one selectable reasoning effort level of an agent.
type Effort struct {
	ID    string
	Label string
}

const Codex = "codex"
const Claude = "claude"

// Clients that preselect a model start with the first one of a list (a new
// external callers), so a new model goes after it unless that default is
// meant to change.
// The effort list belongs to the agent: every model of one agent shares it.
// A model retired from these lists is no longer offered; sessions and pairs
// that already run with it keep working because only admission checks them.
var catalog = []Agent{
	{
		Kind: Codex, ToolID: Codex, Capability: Codex, Launcher: "/opt/pandbox/runtime/bin/pandbox-codex-launch",
		ObserverCapability: "codex_app_server_observer_v1", Label: "Codex",
		Models: []Model{
			{"gpt-6.1-sol", "GPT-6.1 Sol", true},
			{"gpt-6.3-astra", "GPT-6.3 Astra", true},
			{"gpt-6.2-astra", "GPT-6.2 Astra", true},
			{"gpt-6.2-sol", "GPT-6.2 Sol", true},
			{"gpt-6-astra", "GPT-6 Astra", true},
			{"gpt-6-sol", "GPT-6 Sol", true},
			{"gpt-6-luna", "GPT-6 Luna", true},
			{"gpt-5.6-sol", "GPT-5.6 Sol", true},
			{"gpt-5.6-terra", "GPT-5.6 Terra", true},
			{"gpt-5.6-luna", "GPT-5.6 Luna", true},
			{"gpt-5.5", "GPT-5.5", true},
			{"gpt-5.4", "GPT-5.4", true},
			{"gpt-5.4-mini", "GPT-5.4 Mini", true},
			{"gpt-5.3-codex-spark", "GPT-5.3 Codex Spark", true},
		},
		Efforts: []Effort{
			{"low", "Low"}, {"medium", "Medium"}, {"high", "High"}, {"xhigh", "Extra High"}, {"max", "Max"}, {"ultra", "Ultra"},
		},
	},
	{
		Kind: Claude, ToolID: Claude, Capability: Claude, Launcher: "/opt/pandbox/runtime/bin/pandbox-claude-launch",
		ObserverCapability: "claude_hooks_observer_v1", Label: "Claude",
		Models: []Model{
			{"claude-opus-5-5", "Opus 5.5", true},
			{"claude-opus-5-6", "Opus 5.6", true},
			{"claude-sonnet-5-6", "Sonnet 5.6", true},
			{"claude-haiku-5-5", "Haiku 5.5", true},
			{"claude-fable-5-2", "Fable 5.2", true},
			{"claude-sonnet-5-5", "Sonnet 5.5", true},
		},
		Efforts: []Effort{
			{"low", "Low"}, {"medium", "Medium"}, {"high", "High"}, {"xhigh", "Extra High"}, {"max", "Max"},
		},
	},
}

func Lookup(kind string) (Agent, bool) {
	for _, agent := range catalog {
		if agent.Kind == kind {
			return agent.clone(), true
		}
	}
	return Agent{}, false
}

// All returns every supported agent in catalog order.
func All() []Agent {
	result := make([]Agent, 0, len(catalog))
	for _, agent := range catalog {
		result = append(result, agent.clone())
	}
	return result
}

func (a Agent) clone() Agent {
	a.Models = append([]Model(nil), a.Models...)
	a.Efforts = append([]Effort(nil), a.Efforts...)
	return a
}

func Kinds() []string {
	kinds := make([]string, 0, len(catalog))
	for _, agent := range catalog {
		kinds = append(kinds, agent.Kind)
	}
	return kinds
}
func IsAgent(kind string) bool { _, ok := Lookup(kind); return ok }

// Model returns the offered model with the given ID.
func (a Agent) Model(id string) (Model, bool) {
	for _, model := range a.Models {
		if model.ID == id {
			return model, true
		}
	}
	return Model{}, false
}

// Effort returns the offered effort level with the given ID.
func (a Agent) Effort(id string) (Effort, bool) {
	for _, effort := range a.Efforts {
		if effort.ID == id {
			return effort, true
		}
	}
	return Effort{}, false
}
