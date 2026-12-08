package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
)

type definitionRecordingStore struct {
	ProfileRepository
	created, updated *environment.Definition
}

func (s *definitionRecordingStore) CreateEnvironmentProfile(_ context.Context, p environment.Profile) error {
	s.created = &p.Definition
	return nil
}

func (s *definitionRecordingStore) UpdateEnvironmentProfileCAS(_ context.Context, _, id string, revision int64, name string, d environment.Definition, now time.Time) (environment.Profile, error) {
	s.updated = &d
	return environment.Profile{ID: id, Name: name, Revision: revision + 1, Definition: d, Status: "preparing", CreatedAt: now, UpdatedAt: now}, nil
}

func profileJSONRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer profile-test-token")
	return request
}

func serveProfileRequest(t *testing.T, store ProfileRepository, request *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	authentication, err := auth.NewService(archiveTokenStore{scopes: []string{"sessions:write"}})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	profileAPI{store: store, sessions: sessionAPI{auth: authAPI{service: authentication}}}.register(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	return response
}

func TestProfileRequestsIgnoreTheRetiredAdmissionPolicy(t *testing.T) {
	want := environment.Definition{Tools: []environment.ToolChoice{{ID: "codex", Selector: environment.Selector{Kind: environment.SelectLatest}}}, Services: []environment.ServiceChoice{}}
	const legacy = `"definition":{"admission_policy":"published","tools":[{"id":"codex","selector":{"kind":"latest"}}],"services":[]}`
	for _, tc := range []struct {
		method, path, body string
		recorded           func(*definitionRecordingStore) *environment.Definition
	}{
		{http.MethodPost, "/v1/environment-profiles", `{"name":"Old client",` + legacy + `}`, func(s *definitionRecordingStore) *environment.Definition { return s.created }},
		{http.MethodPut, "/v1/environment-profiles/profile-1", `{"expected_revision":3,"name":"Old client",` + legacy + `}`, func(s *definitionRecordingStore) *environment.Definition { return s.updated }},
	} {
		t.Run(tc.method, func(t *testing.T) {
			store := &definitionRecordingStore{}
			response := serveProfileRequest(t, store, profileJSONRequest(tc.method, tc.path, tc.body))
			if response.Code >= 400 {
				t.Fatalf("old-format request rejected: %d %s", response.Code, response.Body)
			}
			if got := tc.recorded(store); got == nil || !reflect.DeepEqual(*got, want) {
				t.Fatalf("stored definition=%+v", got)
			}
			if strings.Contains(response.Body.String(), "admission_policy") {
				t.Fatalf("retired field echoed: %s", response.Body)
			}
		})
	}
}

func TestProfileRequestsStillRejectOtherUnknownDefinitionFields(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/environment-profiles", `{"name":"Typo","definition":{"admission_polcy":"published","tools":[],"services":[]}}`},
		{http.MethodPut, "/v1/environment-profiles/profile-1", `{"expected_revision":3,"name":"Typo","definition":{"tools":[],"services":[],"unknown":true}}`},
	} {
		t.Run(tc.method, func(t *testing.T) {
			store := &definitionRecordingStore{}
			response := serveProfileRequest(t, store, profileJSONRequest(tc.method, tc.path, tc.body))
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "invalid_json") || store.created != nil || store.updated != nil {
				t.Fatalf("unknown field accepted: %d %s", response.Code, response.Body)
			}
		})
	}
}
