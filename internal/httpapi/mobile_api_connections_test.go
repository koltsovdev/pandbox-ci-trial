package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
)

// connectedProfiles is one profile of the owner whose connections change
// under their own revision.
type connectedProfiles struct {
	ProfileRepository
	store *apiConnectionStoreFixture
}

func (p connectedProfiles) UpdateProfileAPIConnectionsCAS(ctx context.Context, owner, id string, revision int64, ids []string) (environment.Profile, error) {
	return p.store.UpdateProfileAPIConnectionsCAS(ctx, owner, id, revision, ids)
}
func (p connectedProfiles) ListEnvironmentProfiles(ctx context.Context, owner string) ([]environment.Profile, error) {
	return p.store.ListEnvironmentProfiles(ctx, owner)
}
func (p connectedProfiles) EnvironmentProfile(ctx context.Context, owner, id string) (environment.Profile, error) {
	return p.store.EnvironmentProfile(ctx, owner, id)
}

// unreadableConnections fails like a store that names its address.
type unreadableConnections struct{ apiconnections.Repository }

func (unreadableConnections) ListAPIConnections(context.Context) ([]apiconnections.Connection, error) {
	return nil, errors.New("dial " + mobileSecret)
}

const assignPath = "/api/v1/environment-profiles/live/api-connections"

func assignRequest(path, body string) *http.Request {
	return jsonRequest(http.MethodPut, path, json.RawMessage(body))
}

// A device chooses connections by name for its owner's environments. Nothing
// it receives, and nothing logged for it, tells an address or a token.
func TestMobileAPIConnections(t *testing.T) {
	known, other, deleted := connectionID("1"), connectionID("2"), connectionID("3")
	record := func(id, name string) apiconnections.Connection {
		return apiconnections.Connection{ID: id, Name: name, BaseURL: "https://" + mobileSecret + ".example/", Documentation: mobileSecret,
			TokenCiphertext: []byte(mobileSecret), Revision: 4}
	}
	store := &apiConnectionStoreFixture{profile: secretProfile("live", false),
		records: map[string]apiconnections.Connection{known: record(known, "Billing"), other: record(other, "Search")}}
	store.profile.APIConnectionIDs = nil
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Logger, cfg.Profiles = logger, connectedProfiles{store: store}
		cfg.APIConnections = apiconnections.NewService(store, cipher, logger)
	})
	token := f.signIn()
	device := func(r *http.Request) *httptest.ResponseRecorder { return f.serve(withBearer(r, token)) }
	logs.Reset()

	list := device(httptest.NewRequest(http.MethodGet, "/api/v1/api-connections", nil))
	var body struct {
		Connections []map[string]string `json:"api_connections"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &body); err != nil || list.Code != http.StatusOK || len(body.Connections) != 2 {
		t.Fatalf("list = %d %s (%v)", list.Code, list.Body.String(), err)
	}
	for _, connection := range body.Connections {
		if len(connection) != 2 || connection["id"] == "" || connection["name"] == "" {
			t.Fatalf("a connection for a device = %v", connection)
		}
	}
	browser := f.serve(withBrowser(httptest.NewRequest(http.MethodGet, "/api/v1/api-connections", nil), f.browser, false))
	if !strings.Contains(browser.Body.String(), `"base_url"`) || !strings.Contains(browser.Body.String(), `"token_configured"`) {
		t.Fatalf("browser list changed: %s", browser.Body.String())
	}

	// A deleted connection is dropped, as in the browser.
	done := device(assignRequest(assignPath, `{"expected_revision":0,"api_connection_ids":["`+known+`","`+deleted+`"]}`))
	if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), `"api_connection_ids":["`+known+`"],"api_connections_revision":1`) {
		t.Fatalf("assign = %d %s", done.Code, done.Body.String())
	}
	if !slices.Equal(store.profile.APIConnectionIDs, []string{known}) || store.assignments != 1 {
		t.Fatalf("stored = %q after %d writes", store.profile.APIConnectionIDs, store.assignments)
	}
	wantMobileProfile(t, done.Body.Bytes(), done.Code)
	if logged := changes(t, bytes.NewBufferString(logs.String())); len(logged) != 1 || logged[0]["resource_id"] != "live" ||
		logged[0]["action"] != "PUT /api/v1/environment-profiles/{id}/api-connections" {
		t.Fatalf("journal = %v", logged)
	}

	// Every refusal leaves the assignment as it was.
	foreign := strings.Replace(assignPath, "live", "foreign", 1)
	fallback := strings.Replace(assignPath, "live", environment.DefaultProfileID, 1)
	valid := `{"expected_revision":1,"api_connection_ids":["` + other + `"]}`
	wantError(t, device(assignRequest(foreign, valid)), http.StatusConflict, "api_connection_conflict")
	wantError(t, device(assignRequest(assignPath, strings.Replace(valid, "1", "0", 1))), http.StatusConflict, "api_connection_conflict")
	wantError(t, device(assignRequest(assignPath, `{"expected_revision":1,"api_connection_ids":["billing"]}`)), http.StatusBadRequest, "invalid_api_connection")
	wantError(t, device(assignRequest(assignPath, `{"expected_revision":1,"api_connection_ids":[],"base_url":"https://other.example"}`)), http.StatusBadRequest, "invalid_json")
	wantError(t, device(assignRequest(fallback, valid)), http.StatusForbidden, "default_profile_read_only")
	wantError(t, device(assignRequest(fallback, `not read`)), http.StatusForbidden, "default_profile_read_only")
	if store.assignments != 1 {
		t.Fatalf("a refusal wrote: %d writes", store.assignments)
	}
	// The connections themselves are the browser's.
	for _, r := range []*http.Request{
		jsonRequest(http.MethodPost, "/api/v1/api-connections", map[string]string{"name": "New"}),
		jsonRequest(http.MethodPut, "/api/v1/api-connections/"+known, map[string]string{"name": "New"}),
		jsonRequest(http.MethodDelete, "/api/v1/api-connections/"+known, map[string]int{"expected_revision": 4}),
		jsonRequest(http.MethodDelete, "/api/v1/api-connections/"+known+"/token", map[string]int{"expected_revision": 4}),
	} {
		wantError(t, device(r), http.StatusForbidden, "mobile_route_forbidden")
	}
	if strings.Contains(logs.String(), mobileSecret) || strings.Contains(logs.String(), "Billing") || strings.Contains(list.Body.String(), mobileSecret) {
		t.Fatal("an address, a token or a name reached the device or the log")
	}
}

// revokingConnections ends a device's sign-in once its request was read.
type revokingConnections struct {
	*apiConnectionStoreFixture
	revoke func()
}

func (s revokingConnections) ListAPIConnections(ctx context.Context) ([]apiconnections.Connection, error) {
	s.revoke()
	return s.apiConnectionStoreFixture.ListAPIConnections(ctx)
}

func TestMobileAPIConnectionsOfARevokedDevice(t *testing.T) {
	store := &apiConnectionStoreFixture{profile: secretProfile("live", false), records: map[string]apiconnections.Connection{}}
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	var f *mobileHTTPFixture
	var token string
	revoking := revokingConnections{store, func() {
		if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
	}}
	f = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Profiles, cfg.APIConnections = connectedProfiles{store: store}, apiconnections.NewService(revoking, cipher, slog.New(slog.DiscardHandler))
	})
	token = f.signIn()
	wantMobile401(t, f.serve(withBearer(assignRequest(assignPath, `{"expected_revision":0,"api_connection_ids":[]}`), token)), "revoked")
	if store.assignments != 0 {
		t.Fatal("a revoked device changed the assignment")
	}
}

// The browser still assigns Default's connections, and a failed read tells a
// device nothing of the cause.
func TestMobileAPIConnectionsLeaveTheBrowserAlone(t *testing.T) {
	store := &apiConnectionStoreFixture{profile: environment.Profile{ID: environment.DefaultProfileID, OwnerID: "system", Name: "Default", Revision: 1,
		Status: "ready", Definition: environment.DefaultDefinition()}, records: map[string]apiconnections.Connection{}}
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Profiles, cfg.APIConnections = connectedProfiles{store: store}, apiconnections.NewService(store, cipher, slog.New(slog.DiscardHandler))
	})
	fallback := strings.Replace(assignPath, "live", environment.DefaultProfileID, 1)
	if done := f.serve(withBrowser(assignRequest(fallback, `{"expected_revision":0,"api_connection_ids":[]}`), f.browser, true)); done.Code != http.StatusOK || store.assignments != 1 {
		t.Fatalf("browser = %d %s", done.Code, done.Body.String())
	}
	api := apiConnectionAPI{service: apiconnections.NewService(unreadableConnections{}, cipher, slog.New(slog.DiscardHandler))}
	failed := httptest.NewRecorder()
	api.listForDevice(failed, httptest.NewRequest(http.MethodGet, "/api/v1/api-connections", nil), auth.OwnerID)
	wantError(t, failed, http.StatusServiceUnavailable, "api_connections_unavailable")
	if strings.Contains(failed.Body.String(), mobileSecret) {
		t.Fatalf("the cause reached the device: %s", failed.Body.String())
	}
}
