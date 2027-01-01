package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

type bulkAssignmentFixture struct {
	*apiConnectionStoreFixture
	profiles []environment.Profile
	conflict bool
	added    string
	fail     string
	failure  error
}

func (s *bulkAssignmentFixture) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return slices.Clone(s.profiles), nil
}
func (s *bulkAssignmentFixture) EnvironmentProfile(_ context.Context, _, id string) (environment.Profile, error) {
	for _, p := range s.profiles {
		if p.ID == id {
			return p, nil
		}
	}
	return environment.Profile{}, environment.ErrProfileNotFound
}
func (s *bulkAssignmentFixture) UpdateProfileAPIConnectionsCAS(_ context.Context, _, id string, revision int64, ids []string) (environment.Profile, error) {
	for i := range s.profiles {
		p := &s.profiles[i]
		if p.ID != id {
			continue
		}
		if id == s.fail {
			return environment.Profile{}, cmp.Or(s.failure, errors.New("unavailable"))
		}
		if s.conflict {
			s.conflict = false
			p.APIConnectionsRevision++
			p.APIConnectionIDs = append(p.APIConnectionIDs, s.added)
			return environment.Profile{}, environment.ErrProfileConflict
		}
		if p.APIConnectionsRevision != revision {
			return environment.Profile{}, environment.ErrProfileConflict
		}
		p.APIConnectionIDs = ids
		p.APIConnectionsRevision++
		s.assignments++
		return *p, nil
	}
	return environment.Profile{}, environment.ErrProfileConflict
}
func bulkAPI(t *testing.T) (apiConnectionAPI, *bulkAssignmentFixture) {
	t.Helper()
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	store := &bulkAssignmentFixture{apiConnectionStoreFixture: &apiConnectionStoreFixture{records: map[string]apiconnections.Connection{}}}
	service := apiconnections.NewService(store, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	return apiConnectionAPI{service: service, profiles: store}, store
}
func browserMayWrite(context.Context) error                   { return nil }
func connectionID(ch string) string                           { return "api-" + strings.Repeat(ch, 32) }
func profileChoice(id string, selected bool) profileSelection { return profileSelection{id, &selected} }
func TestConnectionBulkAssignmentsRetryPreservesOtherIDsAndPrunesDeleted(t *testing.T) {
	api, store := bulkAPI(t)
	id, other, concurrent, deleted := connectionID("1"), connectionID("2"), connectionID("3"), connectionID("4")
	for _, id := range []string{id, other, concurrent} {
		store.records[id] = apiconnections.Connection{ID: id}
	}
	store.profiles = []environment.Profile{{ID: "default", Name: "Default", Revision: 7, Status: "ready", APIConnectionIDs: []string{other, deleted}}, {ID: "custom", Name: "Custom", Revision: 4, Status: "ready", APIConnectionIDs: []string{id}}}
	chosen := []string{"default"}
	plan, err := api.planAssignments(t.Context(), "owner", id, connectionMembership{ProfileIDs: &chosen})
	if err != nil {
		t.Fatal(err)
	}
	store.conflict = true
	store.added = concurrent
	// A profile created after preflight receives no implicit assignment.
	store.profiles = append(store.profiles, environment.Profile{ID: "later", Name: "Later"})
	if err := api.applyAssignments(t.Context(), "owner", id, plan, browserMayWrite); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.profiles[0].APIConnectionIDs, []string{other, concurrent, id}) || len(store.profiles[1].APIConnectionIDs) != 0 || len(store.profiles[2].APIConnectionIDs) != 0 {
		t.Fatalf("bad assignments: %+v", store.profiles)
	}
	if store.profiles[0].Revision != 7 || store.profiles[0].Status != "ready" || store.profiles[1].Revision != 4 || store.assignments != 2 {
		t.Fatal("assignment changed preparation or missed writes")
	}
}
func TestConnectionAssignmentLimitPreflightCountsOnlyLiveIDs(t *testing.T) {
	api, store := bulkAPI(t)
	ids := []string{}
	for _, ch := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
		id := connectionID(ch)
		ids = append(ids, id)
		store.records[id] = apiconnections.Connection{ID: id}
	}
	store.profiles = []environment.Profile{{ID: "full", Name: "Full profile", APIConnectionIDs: ids}}
	chosen := []string{"full"}
	if _, err := api.planAssignments(t.Context(), "owner", "", connectionMembership{ProfileIDs: &chosen}); !errors.Is(err, apiconnections.ErrInvalid) || !strings.Contains(err.Error(), "Full profile") {
		t.Fatalf("limit was not named: %v", err)
	}
	if store.assignments != 0 {
		t.Fatal("preflight wrote assignments")
	}
	delete(store.records, ids[0])
	if _, err := api.planAssignments(t.Context(), "owner", "", connectionMembership{ProfileIDs: &chosen}); err != nil {
		t.Fatal("deleted ID counted", err)
	}
	live, err := api.liveAssignments(context.Background(), append(ids, connectionID("9")))
	if err != nil || len(live) != 7 {
		t.Fatal("deleted IDs were retained or counted", live, err)
	}
}
func TestConnectionBulkPartialFailureNamesProfileAndInvalidates(t *testing.T) {
	api, store := bulkAPI(t)
	id := connectionID("1")
	store.records[id] = apiconnections.Connection{ID: id}
	store.profiles = []environment.Profile{{ID: "one", Name: "One"}, {ID: "two", Name: "Two"}}
	chosen := []string{"one", "two"}
	plan, err := api.planAssignments(t.Context(), "owner", id, connectionMembership{ProfileIDs: &chosen})
	if err != nil {
		t.Fatal(err)
	}
	store.fail = "two"
	invalidated := false
	api.invalidate = func(string) { invalidated = true }
	err = api.applyAssignments(t.Context(), "owner", id, plan, browserMayWrite)
	if err == nil || !strings.Contains(err.Error(), `"Two"`) || !invalidated || store.assignments != 1 {
		t.Fatal("partial failure was hidden", err)
	}
}

func TestConnectionUnchangedMembershipPreservesOrderAndRevision(t *testing.T) {
	a, store := bulkAPI(t)
	id, other := connectionID("1"), connectionID("2")
	for _, id := range []string{id, other} {
		store.records[id] = apiconnections.Connection{ID: id}
	}
	store.profiles = []environment.Profile{{ID: "one", APIConnectionIDs: []string{id, other}, APIConnectionsRevision: 3}, {ID: "two", APIConnectionIDs: []string{other, id}, APIConnectionsRevision: 4}}
	selected := []string{"one", "two"}
	plan, err := a.planAssignments(t.Context(), "owner", id, connectionMembership{ProfileIDs: &selected})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.applyAssignments(t.Context(), "owner", id, plan, browserMayWrite); err != nil {
		t.Fatal(err)
	}
	if store.assignments != 0 || store.listReads != 1 || store.profiles[0].APIConnectionsRevision != 3 || store.profiles[1].APIConnectionsRevision != 4 || !slices.Equal(store.profiles[0].APIConnectionIDs, []string{id, other}) {
		t.Fatalf("unchanged membership was rewritten or list repeated: %+v", store)
	}
}

func TestConnectionMembershipChangesLeaveUnmentionedProfilesAlone(t *testing.T) {
	a, store := bulkAPI(t)
	id := connectionID("1")
	store.records[id] = apiconnections.Connection{ID: id}
	store.profiles = []environment.Profile{{ID: "one"}, {ID: "two"}}
	changes := []profileSelection{profileChoice("two", true)}
	plan, err := a.planAssignments(t.Context(), "owner", id, connectionMembership{ProfileChanges: &changes})
	if err != nil {
		t.Fatal(err)
	}
	// Another tab assigns the unmentioned profile after the editor snapshot.
	store.profiles[0].APIConnectionIDs = []string{id}
	store.profiles[0].APIConnectionsRevision = 4
	if err := a.applyAssignments(t.Context(), "owner", id, plan, browserMayWrite); err != nil {
		t.Fatal(err)
	}
	if store.assignments != 1 || store.profiles[0].APIConnectionsRevision != 4 || !slices.Equal(store.profiles[0].APIConnectionIDs, []string{id}) || !slices.Equal(store.profiles[1].APIConnectionIDs, []string{id}) {
		t.Fatalf("concurrent membership overwritten: %+v", store.profiles)
	}
}

func TestConnectionRetryPreservesNewlyCreatedConcurrentConnection(t *testing.T) {
	a, store := bulkAPI(t)
	id, concurrent := connectionID("1"), connectionID("2")
	store.records[id] = apiconnections.Connection{ID: id}
	store.profiles = []environment.Profile{{ID: "one"}}
	changes := []profileSelection{profileChoice("one", true)}
	plan, err := a.planAssignments(t.Context(), "owner", id, connectionMembership{ProfileChanges: &changes})
	if err != nil {
		t.Fatal(err)
	}
	store.records[concurrent] = apiconnections.Connection{ID: concurrent}
	store.conflict, store.added = true, concurrent
	if err := a.applyAssignments(t.Context(), "owner", id, plan, browserMayWrite); err != nil {
		t.Fatal(err)
	}
	if store.listReads != 1 || !slices.Equal(store.profiles[0].APIConnectionIDs, []string{concurrent, id}) {
		t.Fatalf("new concurrent ID was pruned: %+v", store.profiles)
	}
}

func TestConnectionPreflightRejectionDoesNotSaveOrReportPartialCommit(t *testing.T) {
	a, store := bulkAPI(t)
	ids := []string{}
	for _, ch := range []string{"1", "2", "3", "4", "5", "6", "7", "8"} {
		id := connectionID(ch)
		ids = append(ids, id)
		store.records[id] = apiconnections.Connection{ID: id}
	}
	store.profiles = []environment.Profile{{ID: "full", Name: "Full profile", APIConnectionIDs: ids}}
	r := httptest.NewRequest("POST", "/api/v1/api-connections", strings.NewReader(`{"name":"New","base_url":"https://service.example/","token":"secret","documentation":"Docs","profile_ids":["full"]}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.save(w, r, auth.Principal{Owner: auth.Owner{ID: "owner"}})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "api_assignment_rejected") || !strings.Contains(w.Body.String(), "Nothing was saved") || !strings.Contains(w.Body.String(), "Full profile") || store.assignments != 0 || len(store.records) != 8 {
		t.Fatalf("preflight was treated as partial commit: %d %s", w.Code, w.Body.String())
	}
}

func TestConnectionCreateLeavesUnselectedProfileWithDeletedIDUntouched(t *testing.T) {
	a, store := bulkAPI(t)
	deleted := connectionID("4")
	store.profiles = []environment.Profile{{ID: "stale", Name: "Stale", APIConnectionIDs: []string{deleted}, APIConnectionsRevision: 6}, {ID: "chosen", Name: "Chosen"}}
	r := httptest.NewRequest("POST", "/api/v1/api-connections", strings.NewReader(`{"name":"New","base_url":"https://service.example/","token":"secret","documentation":"Docs","profile_ids":["chosen"]}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.save(w, r, auth.Principal{Owner: auth.Owner{ID: "owner"}})
	if w.Code != 201 || len(store.profiles[1].APIConnectionIDs) != 1 {
		t.Fatalf("create failed: %d %s %+v", w.Code, w.Body.String(), store.profiles)
	}
	if store.assignments != 1 || store.profiles[0].APIConnectionsRevision != 6 || !slices.Equal(store.profiles[0].APIConnectionIDs, []string{deleted}) {
		t.Fatalf("unselected profile was rewritten: writes=%d %+v", store.assignments, store.profiles[0])
	}
}

func TestConnectionMembershipChangeWireContract(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		status       int
		selected     bool
	}{
		{"add", `"profile_changes":[{"profile_id":"two","selected":true}]`, 200, true},
		{"remove", `"profile_changes":[{"profile_id":"two","selected":false}]`, 200, false},
		{"missing selection", `"profile_changes":[{"profile_id":"two"}]`, 400, false},
		{"duplicate", `"profile_changes":[{"profile_id":"two","selected":true},{"profile_id":"two","selected":false}]`, 400, false},
		{"unknown profile", `"profile_changes":[{"profile_id":"missing","selected":true}]`, 400, false},
		{"mixed modes", `"profile_ids":[],"profile_changes":[{"profile_id":"two","selected":true}]`, 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, store := bulkAPI(t)
			id := connectionID("1")
			store.records[id] = apiconnections.Connection{ID: id, Revision: 1}
			store.profiles = []environment.Profile{{ID: "one", APIConnectionIDs: []string{id}}, {ID: "two"}}
			if tc.name == "remove" {
				store.profiles[1].APIConnectionIDs = []string{id}
			}
			r := httptest.NewRequest("PUT", "/api/v1/api-connections/"+id, strings.NewReader(`{"name":"Renamed","base_url":"https://service.example/","documentation":"Docs","expected_revision":1,`+tc.fields+`}`))
			r.Header.Set("Content-Type", "application/json")
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			a.save(w, r, auth.Principal{Owner: auth.Owner{ID: "owner"}})
			if w.Code != tc.status || !slices.Equal(store.profiles[0].APIConnectionIDs, []string{id}) {
				t.Fatalf("unexpected save: %d %s", w.Code, w.Body.String())
			}
			if tc.status == 200 && (slices.Contains(store.profiles[1].APIConnectionIDs, id) != tc.selected || store.assignments != 1) {
				t.Fatalf("wrong membership: %+v", store.profiles)
			}
			if tc.status != 200 && (store.assignments != 0 || store.records[id].Revision != 1) {
				t.Fatal("invalid request wrote settings")
			}
		})
	}
}

// An assignment whose result is unknown asks every page to read again; a
// refused one does not.
func TestConnectionAssignmentTellsOfAnUnconfirmedWrite(t *testing.T) {
	api, store := bulkAPI(t)
	id := connectionID("1")
	store.records[id] = apiconnections.Connection{ID: id}
	store.profiles = []environment.Profile{{ID: "custom", Name: "Custom"}}
	told := 0
	api.invalidate = func(string) { told++ }
	store.fail = "custom"
	for name, test := range map[string]struct {
		err    error
		status int
		told   int
	}{
		"unconfirmed": {&writeoutcome.UnconfirmedError{Err: errors.New("the answer never came")}, http.StatusServiceUnavailable, 1},
		"conflict":    {environment.ErrProfileConflict, http.StatusConflict, 0},
		"failed":      {errors.New("unavailable"), http.StatusServiceUnavailable, 0},
	} {
		told, store.failure = 0, test.err
		request := httptest.NewRequest(http.MethodPut, "/api/v1/environment-profiles/custom/api-connections", strings.NewReader(`{"expected_revision":0,"api_connection_ids":["`+id+`"]}`))
		request.SetPathValue("id", "custom")
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		api.assign(response, request, auth.Principal{Owner: auth.Owner{ID: auth.OwnerID}})
		if response.Code != test.status || told != test.told {
			t.Errorf("%s = %d %s, told %d times", name, response.Code, response.Body.String(), told)
		}
	}
}
