package session

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Editing an assigned API connection republishes the context of Sandboxes that
// were prepared long ago. The creation-time attempt deadline must not turn that
// refresh into setup_deadline_exceeded or withdraw readiness meanwhile.
func TestAPIConnectionEditAfterDeadlineKeepsPreparedSandboxReady(t *testing.T) {
	c, repo, rt, now := projectFixture(t)
	rt.guide = "first guide"
	id := "api-" + strings.Repeat("a", 32)
	store := &sessionAPIStore{records: map[string]apiconnections.Connection{id: {ID: id, Name: "API", BaseURL: "https://api.example/", Documentation: "Original documentation", Revision: 1}}}
	c.SetAPIConnections(apiconnections.NewService(store, nil, c.logger), nil)
	record, _ := repo.SessionByID(t.Context(), "project")
	record.APIConnectionIDs = []string{id}
	repo.records[record.ID] = record
	for range 4 {
		record = projectTick(t, c, repo)
	}
	execution := rt.executions[record.Lifecycle.ProjectPreparation.ExecutionID]
	execution["status"], execution["output_complete"], execution["exit_code"], execution["finished_at"] = "succeeded", true, 0, now.Format(time.RFC3339Nano)
	for range 3 {
		record = projectTick(t, c, repo)
	}
	prepared := record.Lifecycle.ProjectPreparation.Clone()
	if prepared.State != "succeeded" || !prepared.ContextConfirmed || !record.IsReadyForWork() {
		t.Fatal("fixture did not prepare the Sandbox", prepared)
	}
	if prepared.EnvironmentGuide != "first guide" {
		t.Fatalf("stored guide = %q", prepared.EnvironmentGuide)
	}

	*now = prepared.Deadline.Add(24 * time.Hour)
	connection := store.records[id]
	connection.Documentation, connection.Revision = "Updated documentation", 2
	store.records[id] = connection
	staged := projectTick(t, c, repo)
	p := staged.Lifecycle.ProjectPreparation
	if p.State != "succeeded" || p.ContextConfirmed || len(p.ContextPayload) == 0 || p.ContextRevision != prepared.ContextRevision+1 || !staged.IsReadyForWork() {
		t.Fatal("API edit did not stage a ready refresh", p)
	}
	if p.EnvironmentGuide != "first guide" {
		t.Fatalf("the staged refresh lost the guide the agents still have: %q", p.EnvironmentGuide)
	}

	failure := errors.New("context temporarily unavailable")
	rt.contextError = failure
	if err := c.advanceProject(staged); !errors.Is(err, failure) {
		t.Fatal("refresh publication failure was not exercised", err)
	}
	retained, _ := repo.SessionByID(t.Context(), staged.ID)
	if retained.Lifecycle.ProjectPreparation.State != "succeeded" || !retained.IsReadyForWork() {
		t.Fatal("unpublished refresh withdrew readiness", retained.Lifecycle.ProjectPreparation)
	}

	rt.contextError, rt.guide = nil, "second guide"
	confirmed := projectTick(t, c, repo)
	p = confirmed.Lifecycle.ProjectPreparation
	if p.State != "succeeded" || p.ReasonCode != "" || !p.ContextConfirmed || p.ContextRevision != prepared.ContextRevision+1 || !confirmed.IsReadyForWork() || rt.starts != 1 {
		t.Fatal("API edit failed a prepared Sandbox", p)
	}
	if p.EnvironmentGuide != "second guide" {
		t.Fatalf("guide after the refresh = %q", p.EnvironmentGuide)
	}
	var dto appRuntime.EnvironmentContext
	if err := json.Unmarshal([]byte(rt.contexts[p.ContextRevision]), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Preparation.State != "succeeded" || len(dto.APIConnections) != 1 || string(dto.APIConnections[0].Documentation) != connection.Documentation {
		t.Fatal("refresh did not publish the edited documentation", dto.Preparation.State, dto.APIConnections)
	}
}

// The guide is kept whole or not at all, and never decides the preparation.
func TestEnvironmentGuideIsOptionalAndBounded(t *testing.T) {
	whole := strings.Repeat("g", 1536)
	for _, test := range []struct{ name, guide, want string }{
		{"an older runtime returns none", "", ""},
		{"at the limit", whole, whole},
		{"beyond the limit", whole + "g", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, rt, _ := projectFixture(t)
			rt.guide = test.guide
			guide, err := appRuntime.MaterializeEnvironmentContext(t.Context(), rt, appRuntime.Sandbox{SessionID: "project", Role: appRuntime.RoleWorkspace},
				appRuntime.EnvironmentContext{Version: 1, Revision: 1})
			if err != nil || guide != test.want {
				t.Fatalf("guide of %d bytes, %v; want %d bytes", len(guide), err, len(test.want))
			}
		})
	}
}
