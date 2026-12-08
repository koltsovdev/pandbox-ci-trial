package httpapi

import (
	"context"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

type agentAPI struct {
	status   func(context.Context, string) (integrations.Status, error)
	sessions sessionAPI
}

// agentEntry is one agent in GET /v1/agents: its launch verdict and the
// catalog of models and effort levels V1 accepts for new selections.
type agentEntry struct {
	CanLaunch bool          `json:"can_launch"`
	Reason    string        `json:"reason"`
	Label     string        `json:"label"`
	Models    []agentModel  `json:"models"`
	Efforts   []agentEffort `json:"efforts"`
}

type agentModel struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	SupportsEffort bool   `json:"supports_effort"`
}

type agentEffort struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func (api agentAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/agents", api.sessions.authorize("sessions:read", api.list))
}

func (api agentAPI) list(w http.ResponseWriter, r *http.Request, owner string) {
	status, err := api.status(r.Context(), owner)
	if err != nil {
		logRequestError(r, "read agent launch availability", err)
		writeAPIError(w, http.StatusServiceUnavailable, "agents_unavailable", "Agent connection status is unavailable")
		return
	}
	entries := map[string]agentEntry{}
	for _, agent := range agents.All() {
		entry := agentEntry{Label: agent.Label, Models: []agentModel{}, Efforts: []agentEffort{}}
		entry.CanLaunch, entry.Reason = status.AgentLaunch(agent.Kind)
		for _, model := range agent.Models {
			entry.Models = append(entry.Models, agentModel{model.ID, model.Label, model.SupportsEffort})
		}
		for _, effort := range agent.Efforts {
			entry.Efforts = append(entry.Efforts, agentEffort{effort.ID, effort.Label})
		}
		entries[agent.Kind] = entry
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": entries})
}
