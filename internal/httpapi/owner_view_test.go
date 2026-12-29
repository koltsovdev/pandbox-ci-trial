package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type viewFixture struct {
	settings installation.OwnerViewSettings
}

func (f *viewFixture) LoadOwnerView(_ context.Context, _ string) (installation.OwnerViewSettings, error) {
	return f.settings, nil
}

func (f *viewFixture) SaveOwnerView(_ context.Context, _ string, expected int64, view installation.OwnerView) (installation.OwnerViewSettings, error) {
	if expected != f.settings.Revision {
		return installation.OwnerViewSettings{}, installation.ErrOwnerViewConflict
	}
	f.settings = installation.OwnerViewSettings{Revision: expected + 1, View: &view}
	return f.settings, nil
}

const ownerViewSite = "https://pandbox.example"

type ownerViewCall func(method, body, credential, origin string, status int) installation.OwnerViewSettings

func ownerViewServer(t *testing.T, store OwnerViewSettingsStore) ownerViewCall {
	t.Helper()
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	service, err := auth.NewService(&tokenActionStore{
		owner:   auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerOwnerView(mux, authAPI{service: service, publicOrigin: ownerViewSite}, store)
	return func(method, body, credential, origin string, status int) installation.OwnerViewSettings {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/settings/view", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		if credential == "owner" {
			req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s status = %d, want %d: %s", method, response.Code, status, response.Body)
		}
		var saved installation.OwnerViewSettings
		if status == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &saved); err != nil {
				t.Fatal(err)
			}
		}
		return saved
	}
}

func TestOwnerViewOwnerOriginAndRevision(t *testing.T) {
	const site = ownerViewSite
	call := ownerViewServer(t, &viewFixture{})
	const valid = `{"expected_revision":0,"view":{"hidden_feed_sources":["peers"],"group_by_repository":false,"session_show":"pairs","session_sort":"name"}}`
	call("GET", "", "", site, http.StatusUnauthorized)
	call("GET", "", "Bearer execution-token", site, http.StatusForbidden)
	call("PUT", valid, "Bearer execution-token", site, http.StatusBadRequest)
	if saved := call("GET", "", "owner", site, http.StatusOK); saved.Revision != 0 || saved.View != nil {
		t.Fatalf("initial view = %+v", saved)
	}
	call("PUT", valid, "owner", "https://other.example", http.StatusForbidden)
	for _, bad := range []string{
		strings.Replace(valid, `"peers"`, `"peers","peers"`, 1),
		strings.Replace(valid, `"peers"`, `"other"`, 1),
		strings.Replace(valid, `"group_by_repository":false,`, "", 1),
		strings.Replace(valid, `"pairs"`, `"unknown"`, 1),
		strings.Replace(valid, `"name"`, `"unknown"`, 1),
	} {
		call("PUT", bad, "owner", site, http.StatusBadRequest)
	}
	saved := call("PUT", valid, "owner", site, http.StatusOK)
	if saved.Revision != 1 || saved.View == nil || saved.View.GroupByRepository || saved.View.SessionSort != "name" || saved.View.SessionShow != "pairs" || len(saved.View.HiddenFeedSources) != 1 || saved.View.HiddenFeedSources[0] != "peers" {
		t.Fatalf("saved view = %+v", saved)
	}
	call("PUT", valid, "owner", site, http.StatusConflict)
}

func TestOwnerViewSavesAndReadsGroupingByRepository(t *testing.T) {
	store := &viewFixture{settings: installation.OwnerViewSettings{Revision: 3, View: &installation.OwnerView{
		HiddenFeedSources: []string{}, GroupByRepository: false, SessionSort: "name", SessionShow: "all",
	}}}
	call := ownerViewServer(t, store)
	const grouped = `{"expected_revision":3,"view":{"hidden_feed_sources":[],"group_by_repository":true,"session_show":"all"}}`
	saved := call("PUT", grouped, "owner", ownerViewSite, http.StatusOK)
	if saved.Revision != 4 || saved.View == nil || !saved.View.GroupByRepository || saved.View.SessionSort != "" {
		t.Fatalf("saved view = %+v", saved.View)
	}
	if stored := store.settings.View; stored == nil || !stored.GroupByRepository {
		t.Fatalf("stored view = %+v", stored)
	}
	if read := call("GET", "", "owner", ownerViewSite, http.StatusOK); read.Revision != 4 || read.View == nil || !read.View.GroupByRepository {
		t.Fatalf("read view = %+v", read)
	}
	call("PUT", grouped, "owner", ownerViewSite, http.StatusConflict)
}

type mobileViewFixture struct {
	viewFixture
	afterRead func()
}

func (s *mobileViewFixture) LoadOwnerView(ctx context.Context, owner string) (installation.OwnerViewSettings, error) {
	current, err := s.viewFixture.LoadOwnerView(ctx, owner)
	if s.afterRead != nil {
		s.afterRead()
	}
	return current, err
}

func TestMobileOwnerView(t *testing.T) {
	store := &mobileViewFixture{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.OwnerViewSettings = store })
	token := f.signIn()
	call := func(method, body string) *httptest.ResponseRecorder {
		req := withBearer(httptest.NewRequest(method, "/v1/settings/view", strings.NewReader(body)), token)
		req.Header.Set("Content-Type", "application/json")
		return f.serve(req)
	}
	check := func(method, body, want string) {
		t.Helper()
		got := call(method, body)
		if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != want {
			t.Fatalf("%s got %d %s, want %s", method, got.Code, got.Body, want)
		}
	}
	check("GET", "", `{"revision":0}`)
	const initial = `{"expected_revision":0,"view":{"group_by_repository":false,"session_show":"all"}}`
	check("PUT", initial, `{"revision":1,"view":{"group_by_repository":false,"session_show":"all"}}`)
	if !store.settings.View.Valid() {
		t.Fatal("first mobile save must initialize browser filters")
	}
	web := ownerViewServer(t, store)
	web("PUT", `{"expected_revision":1,"view":{"hidden_feed_sources":["tools"],"group_by_repository":true,"session_sort":"name","session_show":"pairs"}}`, "owner", ownerViewSite, 200)
	check("GET", "", `{"revision":2,"view":{"group_by_repository":true,"session_sort":"name","session_show":"pairs"}}`)
	wantError(t, call("PUT", initial), 409, "revision_conflict")
	const update = `{"expected_revision":2,"view":{"group_by_repository":false,"session_sort":"activity","session_show":"solo"}}`
	wantError(t, call("PUT", strings.Replace(update, `"view":{`, `"view":{"hidden_feed_sources":[],`, 1)), 400, "invalid_json")
	for _, bad := range []string{
		strings.Replace(update, `"group_by_repository":false,`, "", 1),
		strings.Replace(update, "activity", "unknown", 1),
		strings.Replace(update, "solo", "unknown", 1),
	} {
		wantError(t, call("PUT", bad), 400, "invalid_view")
	}
	check("PUT", update, `{"revision":3,"view":{"group_by_repository":false,"session_sort":"activity","session_show":"solo"}}`)
	saved := web("GET", "", "owner", ownerViewSite, 200)
	if saved.Revision != 3 || saved.View.SessionShow != "solo" || len(saved.View.HiddenFeedSources) != 1 || saved.View.HiddenFeedSources[0] != "tools" {
		t.Fatalf("browser view after mobile write = %+v", saved)
	}

	store.afterRead = func() {
		store.afterRead = nil
		web("PUT", `{"expected_revision":3,"view":{"hidden_feed_sources":["input"],"group_by_repository":true,"session_show":"all"}}`, "owner", ownerViewSite, 200)
	}
	wantError(t, call("PUT", strings.Replace(initial, ":0", ":3", 1)), 409, "revision_conflict")
	store.afterRead = func() {
		if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
	}
	wantMobile401(t, call("PUT", strings.Replace(initial, ":0", ":4", 1)), "revoked")
	if store.settings.Revision != 4 || store.settings.View.HiddenFeedSources[0] != "input" {
		t.Fatalf("lost concurrent browser write: %+v", store.settings)
	}
}
