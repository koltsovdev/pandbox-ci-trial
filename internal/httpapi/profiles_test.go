package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
)

type archiveProfileStore struct {
	ProfileRepository
	err       error
	called    bool
	owner, id string
	revision  int64
}

func (s *archiveProfileStore) ArchiveEnvironmentProfileCAS(_ context.Context, owner, id string, revision int64, _ time.Time) error {
	s.called, s.owner, s.id, s.revision = true, owner, id, revision
	return s.err
}

type archiveTokenStore struct {
	auth.Repository
	scopes []string
}

func (s archiveTokenStore) ServiceTokenByHash(context.Context, string) (auth.ServiceToken, error) {
	return auth.ServiceToken{ID: "profile-token", Scopes: s.scopes}, nil
}
func (archiveTokenStore) TouchServiceToken(context.Context, string, time.Time) error { return nil }

func TestProfileDeleteHTTPContract(t *testing.T) {
	for _, test := range []struct {
		name     string
		scope    string
		storeErr error
		status   int
		code     string
		called   bool
	}{
		{name: "archived", scope: "sessions:write", status: 204, called: true},
		{name: "unreviewed revision", scope: "sessions:write", storeErr: environment.ErrProfileConflict, status: 409, code: "profile_revision_conflict", called: true},
		{name: "missing exact ID", scope: "sessions:write", storeErr: environment.ErrProfileNotFound, status: 404, code: "profile_not_found", called: true},
		{name: "temporary store failure", scope: "sessions:write", storeErr: errors.New("temporary failure"), status: 503, code: "profiles_unavailable", called: true},
		{name: "read-only token", scope: "sessions:read", status: 401, code: "unauthorized"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &archiveProfileStore{err: test.storeErr}
			authentication, err := auth.NewService(archiveTokenStore{scopes: []string{test.scope}})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			profileAPI{store: store, sessions: sessionAPI{auth: authAPI{service: authentication}}}.register(mux)
			request := httptest.NewRequest(http.MethodDelete, "/v1/environment-profiles/exact-saved-id", strings.NewReader(`{"expected_revision":7}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer profile-test-token")
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, request)
			if response.Code != test.status || store.called != test.called {
				t.Fatalf("status=%d called=%t body=%s", response.Code, store.called, response.Body)
			}
			if store.called && (store.owner != "owner" || store.id != "exact-saved-id" || store.revision != 7) {
				t.Fatalf("archive changed the reviewed identity: %+v", store)
			}
			if test.code != "" {
				var body struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Error.Code != test.code {
					t.Fatalf("code=%q expected=%q body=%s", body.Error.Code, test.code, response.Body)
				}
			}
		})
	}
}
