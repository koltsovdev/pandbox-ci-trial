package session

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type failedAPIContextFixture struct {
	controller  *Controller
	repository  *sessionRepo
	runtime     *projectRuntime
	connections *sessionAPIStore
	failed      projectsetup.Preparation
	id          string
}

func newFailedAPIContextFixture(t *testing.T) failedAPIContextFixture {
	t.Helper()
	c, repo, rt, _ := projectFixture(t)
	id := "api-" + strings.Repeat("a", 32)
	store := &sessionAPIStore{records: map[string]apiconnections.Connection{id: {ID: id, Name: "API", BaseURL: "https://api.example/", Documentation: "Original documentation", Revision: 1}}}
	c.SetAPIConnections(apiconnections.NewService(store, nil, c.logger), nil)
	record, _ := repo.SessionByID(t.Context(), "project")
	record.APIConnectionIDs = []string{id}
	repo.records[record.ID] = record
	if err := c.projectFailed(record, record.Lifecycle.ProjectPreparation.Clone(), "npm_lock_inconsistent"); err != nil {
		t.Fatal(err)
	}
	record, _ = repo.SessionByID(t.Context(), record.ID)
	return failedAPIContextFixture{c, repo, rt, store, record.Lifecycle.ProjectPreparation.Clone(), id}
}

func (f failedAPIContextFixture) checkFailure(t *testing.T, record Record) {
	t.Helper()
	actual, expected := record.Lifecycle.ProjectPreparation.Clone(), f.failed.Clone()
	actual.ContextPayload, expected.ContextPayload = nil, nil
	actual.ContextRevision, expected.ContextRevision = 0, 0
	actual.ContextConfirmed, expected.ContextConfirmed = false, false
	actual.APIRefreshRevision, expected.APIRefreshRevision = 0, 0
	if !reflect.DeepEqual(actual, expected) || record.IsReadyForWork() {
		t.Fatal("API publication changed terminal preparation facts", actual)
	}
	for _, request := range f.runtime.requests {
		if request != "environment.context" {
			t.Fatalf("failed preparation issued %s", request)
		}
	}
	if f.runtime.starts != 0 || f.runtime.cancels != 0 {
		t.Fatal("failed setup execution resumed")
	}
}

func (f failedAPIContextFixture) publish(t *testing.T) appRuntime.EnvironmentContext {
	t.Helper()
	staged := projectTick(t, f.controller, f.repository)
	f.checkFailure(t, staged)
	revision := staged.Lifecycle.ProjectPreparation.ContextRevision
	if staged.Lifecycle.ProjectPreparation.ContextConfirmed || len(staged.Lifecycle.ProjectPreparation.ContextPayload) == 0 {
		t.Fatal("context was not staged durably")
	}
	confirmed := projectTick(t, f.controller, f.repository)
	f.checkFailure(t, confirmed)
	if !confirmed.Lifecycle.ProjectPreparation.ContextConfirmed {
		t.Fatal("materialization acknowledgement was not persisted")
	}
	var dto appRuntime.EnvironmentContext
	if err := json.Unmarshal([]byte(f.runtime.contexts[revision]), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Preparation.State != "failed" || dto.Revision != revision {
		t.Fatal("published context lost failure state or revision", dto)
	}
	return dto
}

func TestFailedProjectWithoutAPIConnectionsRemainsTerminal(t *testing.T) {
	f := newFailedAPIContextFixture(t)
	record, _ := f.repository.SessionByID(t.Context(), "project")
	record.APIConnectionIDs = nil
	f.repository.records[record.ID] = record
	f.runtime.openError = errors.New("failed preparation must not probe the runtime")
	after := projectTick(t, f.controller, f.repository)
	f.checkFailure(t, after)
	if !reflect.DeepEqual(after.Lifecycle, record.Lifecycle) || len(f.runtime.requests) != 0 {
		t.Fatal("failed preparation continued without assigned APIs")
	}
}

func TestFailedProjectRefreshesOnlyAssignedAPIContext(t *testing.T) {
	f := newFailedAPIContextFixture(t)
	initial := f.publish(t)
	if len(initial.APIConnections) != 1 || string(initial.APIConnections[0].Documentation) != "Original documentation" {
		t.Fatal("initial failed context omitted API documentation")
	}
	f.runtime.openError = errors.New("unchanged failed context must not probe the runtime")
	f.checkFailure(t, projectTick(t, f.controller, f.repository))
	f.runtime.openError = nil
	connection := f.connections.records[f.id]
	connection.Documentation, connection.BaseURL, connection.Revision = "Updated documentation", "https://changed.example/api/", 2
	f.connections.records[f.id] = connection
	updated := f.publish(t)
	if updated.Revision != initial.Revision+1 || len(updated.APIConnections) != 1 || string(updated.APIConnections[0].Documentation) != connection.Documentation || updated.APIConnections[0].BaseURL != connection.BaseURL {
		t.Fatal("failed Sandbox retained stale API context", updated)
	}
	delete(f.connections.records, f.id)
	removed := f.publish(t)
	if removed.Revision != updated.Revision+1 || len(removed.APIConnections) != 0 {
		t.Fatal("failed Sandbox retained deleted API documentation")
	}
	f.runtime.openError = errors.New("unchanged failed context must not probe the runtime")
	unchanged := projectTick(t, f.controller, f.repository)
	f.checkFailure(t, unchanged)
	if len(f.runtime.requests) != 3 || !reflect.DeepEqual(unchanged.APIConnectionIDs, []string{f.id}) {
		t.Fatal("context refresh changed grants or repeated materialization")
	}
}

func TestFailedProjectRetriesContextWithoutRetryingPreparation(t *testing.T) {
	f := newFailedAPIContextFixture(t)
	staged := projectTick(t, f.controller, f.repository)
	expected := staged.Lifecycle.ProjectPreparation.Clone()
	failure := errors.New("context temporarily unavailable")
	f.runtime.contextError = failure
	if err := f.controller.advanceProject(staged); !errors.Is(err, failure) {
		t.Fatal("materialization failure was not exercised", err)
	}
	retained, _ := f.repository.SessionByID(t.Context(), staged.ID)
	f.checkFailure(t, retained)
	if !reflect.DeepEqual(*retained.Lifecycle.ProjectPreparation, expected) {
		t.Fatal("failed publication changed the durable context attempt")
	}
	f.runtime.contextError = nil
	confirmed := projectTick(t, f.controller, f.repository)
	f.checkFailure(t, confirmed)
	if !confirmed.Lifecycle.ProjectPreparation.ContextConfirmed || confirmed.Lifecycle.ProjectPreparation.ContextRevision != expected.ContextRevision {
		t.Fatal("retry did not confirm the same context revision")
	}
}
