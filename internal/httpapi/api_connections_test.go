package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type apiConnectionStoreFixture struct {
	apiconnections.Repository
	records     map[string]apiconnections.Connection
	profile     environment.Profile
	assignments int
	listReads   int
}

type assignmentProfileViewFixture struct {
	ProfileRepository
	membership *apiConnectionStoreFixture
	current    artifact.ToolUnit
}

func (f *assignmentProfileViewFixture) EnvironmentProfile(ctx context.Context, owner, id string) (environment.Profile, error) {
	return f.membership.EnvironmentProfile(ctx, owner, id)
}

func (f *assignmentProfileViewFixture) ProjectEnvironmentProfiles(_ context.Context, profiles []environment.Profile, _ tools.ServiceConfig, _ time.Time) ([]environment.Profile, error) {
	for i := range profiles {
		publication := profiles[i].PublishedComposition()
		if publication != nil && !publication.Composition.Units[0].SameToolGeneration(f.current) {
			profiles[i].UnitReady, profiles[i].Ready = nil, nil
		}
	}
	return profiles, nil
}

func TestAPIConnectionAssignmentReturnsTheSameAdmissionAsProfileGet(t *testing.T) {
	base := artifact.LocalImage{EngineID: "fixture", Platform: "linux/amd64", ImageID: "sha256:" + strings.Repeat("a", 64)}
	verification := artifact.ToolUnitVerification{Base: base, Runtime: "fixture", Policy: "fixture"}
	unit := artifact.ToolUnit{QueueKey: strings.Repeat("b", 64), InstallKey: strings.Repeat("c", 64), EngineID: base.EngineID,
		AttemptID: "original-attempt", Volume: "pandbox-fixture-go", ManifestSHA256: strings.Repeat("d", 64),
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"go"}}}
	unit.Verification = verification.Key(unit.InstallKey)
	profile := environment.Profile{ID: environment.DefaultProfileID, OwnerID: "system", Revision: 1, Status: "ready"}
	release := environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform,
		Composition: &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(),
			Verification: verification, Keys: []string{unit.QueueKey}, Units: []artifact.ToolUnit{unit}}}
	var err error
	release.WorkspaceBuildKey, release.EnvironmentFingerprint, err = release.Identity()
	if err != nil {
		t.Fatal(err)
	}
	profile.UnitReady = &release
	id := connectionID("8")
	store := &apiConnectionStoreFixture{profile: profile, records: map[string]apiconnections.Connection{id: {ID: id}}}
	fixture := &assignmentProfileViewFixture{membership: store, current: unit}
	view := profileAPI{store: fixture}
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	service := apiconnections.NewService(store, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	var invalidated string
	api := apiConnectionAPI{service: service, profiles: store, profileView: view, invalidate: func(owner string) { invalidated = owner }}
	read := func() environment.Profile {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/environment-profiles/default", nil)
		req.SetPathValue("id", profile.ID)
		response := httptest.NewRecorder()
		view.get(response, req, auth.OwnerID)
		return decodeAssignmentProfile(t, response)
	}
	if before := read(); before.Admission == nil || before.Admission.ReleaseID != release.ReleaseID() {
		t.Fatalf("initial release was not admitted: %+v", before.Admission)
	}
	fixture.current.AttemptID = "replacement-attempt"
	req := httptest.NewRequest(http.MethodPut, "/api/v1/environment-profiles/default/api-connections",
		strings.NewReader(`{"expected_revision":0,"api_connection_ids":["`+id+`"]}`))
	req.SetPathValue("id", profile.ID)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	api.assign(response, req, auth.Principal{Owner: auth.Owner{ID: auth.OwnerID}})
	put, get := decodeAssignmentProfile(t, response), read()
	if put.Admission == nil || get.Admission == nil || put.Admission.State != environment.AdmissionWaiting ||
		*put.Admission != *get.Admission || put.Ready != nil {
		t.Fatalf("PUT admission differs from GET: %+v, %+v", put.Admission, get.Admission)
	}
	if store.assignments != 1 || len(store.profile.APIConnectionIDs) != 1 || store.profile.APIConnectionIDs[0] != id ||
		store.profile.APIConnectionsRevision != 1 || invalidated != auth.OwnerID {
		t.Fatalf("assignment or owner notification was lost: %+v, %q", store.profile, invalidated)
	}
}

func decodeAssignmentProfile(t *testing.T, response *httptest.ResponseRecorder) environment.Profile {
	t.Helper()
	var body struct{ Profile environment.Profile }
	if response.Code != http.StatusOK {
		t.Fatalf("profile response: %d %s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Profile
}

func (s *apiConnectionStoreFixture) CreateAPIConnection(_ context.Context, c apiconnections.Connection) error {
	s.records[c.ID] = c
	return nil
}
func (s *apiConnectionStoreFixture) ListAPIConnections(context.Context) ([]apiconnections.Connection, error) {
	s.listReads++
	all := []apiconnections.Connection{}
	for _, c := range s.records {
		all = append(all, c)
	}
	return all, nil
}
func (s *apiConnectionStoreFixture) UpdateProfileAPIConnectionsCAS(_ context.Context, owner, id string, revision int64, ids []string) (environment.Profile, error) {
	if owner != auth.OwnerID || id != s.profile.ID || revision != s.profile.APIConnectionsRevision {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	s.assignments++
	s.profile.APIConnectionIDs = ids
	s.profile.APIConnectionsRevision++
	return s.profile, nil
}
func TestAPIConnectionOwnerSessionWithoutRecentAuthCSRFAndPublicDTO(t *testing.T) {
	now := time.Now().UTC()
	factor := now.Add(-time.Minute)
	ownerStore := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "owner", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factor, PasswordVerifiedAt: factor, MFAVerifiedAt: &factor, ExpiresAt: now.Add(time.Hour)}}
	ownerAuth, err := auth.NewService(ownerStore)
	if err != nil {
		t.Fatal(err)
	}
	store := &apiConnectionStoreFixture{records: map[string]apiconnections.Connection{}, profile: environment.Profile{ID: "default", OwnerID: "system", Name: "Default", Revision: 1, Status: "ready", Definition: environment.DefaultDefinition()}}
	cipher, _ := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	service := apiconnections.NewService(store, cipher, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	apiConnectionAPI{service: service, profiles: store, auth: authAPI{service: ownerAuth, publicOrigin: "https://pandbox.example"}}.register(mux)
	call := func(method, path, origin, credential string, input any) *httptest.ResponseRecorder {
		t.Helper()
		payload, _ := json.Marshal(input)
		request := httptest.NewRequest(method, path, bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", origin)
		if credential == "cookie" {
			request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			request.Header.Set("Authorization", credential)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		return response
	}
	if r := call("GET", "/api/v1/api-connections", "", "", nil); r.Code != 401 {
		t.Fatal("unauthenticated read admitted", r.Code)
	}
	token := "test-token-canary"
	input := apiconnections.Input{Name: "Private API", BaseURL: "https://api.internal/api/", Token: &token, Documentation: strings.Repeat("<", apiconnections.MaxDocumentationBytes)}
	if r := call("POST", "/api/v1/api-connections", "https://evil.example", "cookie", input); r.Code != 403 || len(store.records) != 0 {
		t.Fatal("CSRF admitted", r.Code)
	}
	if r := call("POST", "/api/v1/api-connections", "https://pandbox.example", "Bearer token", input); r.Code != 403 || len(store.records) != 0 {
		t.Fatal("service token admitted", r.Code)
	}
	ownerStore.session.PasswordVerifiedAt = now.Add(-time.Hour)
	oldFactor := now.Add(-time.Hour)
	ownerStore.session.MFAVerifiedAt = &oldFactor
	r := call("POST", "/api/v1/api-connections", "https://pandbox.example", "cookie", map[string]any{"name": input.Name, "base_url": input.BaseURL, "token": token, "documentation": input.Documentation, "profile_ids": []string{"default"}})
	if r.Code != 201 || len(store.records) != 1 || store.assignments != 1 {
		t.Fatalf("save without Sandbox failed: %d", r.Code)
	}
	if strings.Contains(r.Body.String(), token) || strings.Contains(r.Body.String(), "ciphertext") || !strings.Contains(r.Body.String(), "token_configured") {
		t.Fatal("unsafe DTO")
	}
	var id string
	for key := range store.records {
		id = key
	}
	assignment := map[string]any{"expected_revision": 1, "api_connection_ids": []string{id}}
	r = call("PUT", "/api/v1/environment-profiles/default/api-connections", "https://pandbox.example", "cookie", assignment)
	if r.Code != 200 || store.assignments != 2 || store.profile.Revision != 1 || store.profile.Status != "ready" {
		t.Fatal("assignment changed environment", r.Code)
	}
	r = call("PUT", "/api/v1/environment-profiles/default/api-connections", "https://pandbox.example", "cookie", assignment)
	if r.Code != 409 || store.assignments != 2 {
		t.Fatal("stale CAS admitted", r.Code)
	}
	r = call("GET", "/api/v1/api-connections", "", "cookie", nil)
	if r.Code != 200 || strings.Contains(r.Body.String(), token) || strings.Contains(r.Body.String(), "ciphertext") {
		t.Fatal("unsafe connection list")
	}
	for _, origin := range []string{"", "https://evil.example"} {
		for _, operation := range []struct{ method, path string }{{"POST", "/api/v1/api-connections"}, {"PUT", "/api/v1/api-connections/" + id}, {"DELETE", "/api/v1/api-connections/" + id}, {"DELETE", "/api/v1/api-connections/" + id + "/token"}, {"PUT", "/api/v1/environment-profiles/default/api-connections"}} {
			if response := call(operation.method, operation.path, origin, "cookie", input); response.Code != 403 {
				t.Fatal("untrusted mutation admitted", operation, response.Code)
			}
			if response := call(operation.method, operation.path, "https://pandbox.example", "Bearer token", input); response.Code != 403 {
				t.Fatal("non-browser mutation admitted", operation, response.Code)
			}
		}
	}
	input.ExpectedRevision = 1
	if response := call("PUT", "/api/v1/api-connections/"+id, "https://pandbox.example", "cookie", input); response.Code != 200 {
		t.Fatal("edit required fresh auth", response.Code, response.Body.String())
	}
	path := "/api/v1/api-connections/" + id
	disconnect := map[string]any{"expected_revision": 2}
	r = call("DELETE", path+"/token", "https://pandbox.example", "cookie", disconnect)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"state":"disconnected"`) ||
		strings.Contains(r.Body.String(), token) || len(store.records[id].TokenCiphertext) != 0 {
		t.Fatalf("could not clear the saved token: HTTP %d", r.Code)
	}
	if store.assignments != 2 || len(store.profile.APIConnectionIDs) != 1 || store.profile.APIConnectionIDs[0] != id ||
		store.records[id].Name != input.Name || store.records[id].Documentation != input.Documentation {
		t.Fatal("disconnect changed the connection or its assignments")
	}
	if stale := call("DELETE", path+"/token", "https://pandbox.example", "cookie", disconnect); stale.Code != 409 {
		t.Fatalf("stale disconnect returned HTTP %d", stale.Code)
	}
	secondToken := "new-token-canary"
	input.Token = &secondToken
	input.ExpectedRevision = 3
	r = call("PUT", path, "https://pandbox.example", "cookie", input)
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"state":"connected"`) ||
		strings.Contains(r.Body.String(), secondToken) || store.assignments != 2 || len(store.records) != 1 || store.records[id].Revision != 4 {
		t.Fatalf("could not reconnect under the same ID: HTTP %d", r.Code)
	}
	if response := call("DELETE", "/api/v1/api-connections/"+id, "https://pandbox.example", "cookie", map[string]any{"expected_revision": 4}); response.Code != 204 {
		t.Fatal("delete required fresh auth", response.Code)
	}

}

func (s *apiConnectionStoreFixture) EnvironmentProfile(_ context.Context, owner, id string) (environment.Profile, error) {
	if id != s.profile.ID {
		return environment.Profile{}, environment.ErrProfileNotFound
	}
	return s.profile, nil
}
func (s *apiConnectionStoreFixture) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return []environment.Profile{s.profile}, nil
}
func (s *apiConnectionStoreFixture) APIConnection(_ context.Context, id string) (apiconnections.Connection, error) {
	c, ok := s.records[id]
	if !ok {
		return c, apiconnections.ErrNotFound
	}
	return c, nil
}
func (s *apiConnectionStoreFixture) UpdateAPIConnectionCAS(_ context.Context, c apiconnections.Connection, revision int64) error {
	if s.records[c.ID].Revision != revision {
		return apiconnections.ErrConflict
	}
	s.records[c.ID] = c
	return nil
}
func (s *apiConnectionStoreFixture) DeleteAPIConnectionCAS(_ context.Context, id string, revision int64) error {
	if s.records[id].Revision != revision {
		return apiconnections.ErrConflict
	}
	delete(s.records, id)
	return nil
}
