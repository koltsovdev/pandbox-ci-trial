package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

func TestAgentLaunchAvailabilityHTTPContract(t *testing.T) {
	for _, tc := range []struct {
		name, scope string
		authorized  bool
		readErr     error
		want        int
	}{
		{"read token", "sessions:read", true, nil, 200},
		{"wrong scope", "sessions:write", true, nil, 401},
		{"no credentials", "sessions:read", false, nil, 401},
		{"status unavailable", "sessions:read", true, errors.New("PRIVATE_DIAGNOSTIC"), 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authentication, err := auth.NewService(archiveTokenStore{scopes: []string{tc.scope}})
			if err != nil {
				t.Fatal(err)
			}
			reads := 0
			api := agentAPI{sessions: sessionAPI{auth: authAPI{service: authentication}}, status: func(_ context.Context, owner string) (integrations.Status, error) {
				reads++
				if owner != "owner" {
					t.Error("wrong owner", owner)
				}
				return integrations.Status{Codex: integrations.CodexConnectionStatus{CanLaunch: true, State: "connected", Generation: "PRIVATE_DIAGNOSTIC"}, Claude: integrations.ClaudeConnectionStatus{CanLaunch: false, State: "reconnect_required", Reason: "provider_authentication_failed", Diagnostic: "PRIVATE_DIAGNOSTIC"}}, tc.readErr
			}}
			mux := http.NewServeMux()
			api.register(mux)
			request := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
			if tc.authorized {
				request.Header.Set("Authorization", "Bearer fixture")
			}
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != tc.want || strings.Contains(response.Body.String(), "PRIVATE_DIAGNOSTIC") {
				t.Fatal(response.Code, response.Body)
			}
			if tc.want == 401 {
				if reads != 0 {
					t.Fatal("unauthorized status read")
				}
				return
			}
			if reads != 1 {
				t.Fatal("expected exactly one integrations status read", reads)
			}
			if tc.want != 200 {
				return
			}
			var body struct {
				Agents map[string]struct {
					CanLaunch *bool  `json:"can_launch"`
					Reason    string `json:"reason"`
					Label     string `json:"label"`
					Models    []struct {
						ID, Label      string
						SupportsEffort bool `json:"supports_effort"`
					} `json:"models"`
					Efforts []struct{ ID, Label string } `json:"efforts"`
				} `json:"agents"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			codex, claude := body.Agents["codex"], body.Agents["claude"]
			if len(body.Agents) != 2 || codex.CanLaunch == nil || !*codex.CanLaunch || claude.CanLaunch == nil || *claude.CanLaunch || claude.Reason != "provider_authentication_failed" || codex.Label != "Codex" || claude.Label != "Claude" {
				t.Fatal("unexpected public verdicts", response.Body)
			}
			// The catalog is exactly the V1 registry, in its order.
			for kind, entry := range body.Agents {
				agent, _ := agents.Lookup(kind)
				if len(entry.Models) != len(agent.Models) || len(entry.Efforts) != len(agent.Efforts) {
					t.Fatalf("%s catalog = %+v", kind, entry)
				}
				for i, model := range agent.Models {
					if got := entry.Models[i]; got.ID != model.ID || got.Label != model.Label || got.SupportsEffort != model.SupportsEffort {
						t.Fatalf("%s model %d = %+v", kind, i, got)
					}
				}
				for i, effort := range agent.Efforts {
					if got := entry.Efforts[i]; got.ID != effort.ID || got.Label != effort.Label {
						t.Fatalf("%s effort %d = %+v", kind, i, got)
					}
				}
			}
		})
	}
}
