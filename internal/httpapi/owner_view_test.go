package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/workspace"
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
	registerOwnerView(mux, authAPI{service: service, publicOrigin: ownerViewSite}, store, nil)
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
	if saved.Revision != 4 || saved.View == nil || !saved.View.GroupByRepository || saved.View.SessionSort != "activity" {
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
	check("PUT", initial, `{"revision":1,"view":{"hidden_feed_sources":[],"group_by_repository":false,"session_sort":"activity","session_show":"all","session_group":"none","session_order":"activity","show_automatic":false,"collapsed_sections":[]}}`)
	if !store.settings.View.Valid() {
		t.Fatal("first mobile save must initialize feed filters")
	}
	web := ownerViewServer(t, store)
	web("PUT", `{"expected_revision":1,"view":{"hidden_feed_sources":["tools"],"group_by_repository":true,"session_sort":"name","session_show":"pairs"}}`, "owner", ownerViewSite, 200)
	check("GET", "", `{"revision":2,"view":{"hidden_feed_sources":["tools"],"group_by_repository":true,"session_sort":"name","session_show":"pairs","session_group":"repository","session_order":"name","show_automatic":false,"collapsed_sections":[]}}`)
	wantError(t, call("PUT", initial), 409, "revision_conflict")
	const update = `{"expected_revision":2,"view":{"group_by_repository":false,"session_sort":"activity","session_show":"solo"}}`
	for _, sources := range []string{`null`, `"tools"`, `["unknown"]`, `["tools","tools"]`} {
		bad := strings.Replace(update, `"view":{`, `"view":{"hidden_feed_sources":`+sources+`,`, 1)
		wantError(t, call("PUT", bad), 400, "invalid_view")
	}
	for _, bad := range []string{
		strings.Replace(update, `"group_by_repository":false,`, "", 1),
		strings.Replace(update, "activity", "unknown", 1),
		strings.Replace(update, "solo", "unknown", 1),
	} {
		wantError(t, call("PUT", bad), 400, "invalid_view")
	}
	check("PUT", update, `{"revision":3,"view":{"hidden_feed_sources":["tools"],"group_by_repository":false,"session_sort":"activity","session_show":"solo","session_group":"none","session_order":"activity","show_automatic":false,"collapsed_sections":[]}}`)
	saved := web("GET", "", "owner", ownerViewSite, 200)
	if saved.Revision != 3 || saved.View.SessionShow != "solo" || len(saved.View.HiddenFeedSources) != 1 || saved.View.HiddenFeedSources[0] != "tools" {
		t.Fatalf("browser view after mobile write = %+v", saved)
	}

	store.afterRead = func() {
		store.afterRead = nil
		web("PUT", `{"expected_revision":3,"view":{"hidden_feed_sources":["input"],"group_by_repository":true,"session_show":"all"}}`, "owner", ownerViewSite, 200)
	}
	wantError(t, call("PUT", strings.Replace(initial, ":0", ":3", 1)), 409, "revision_conflict")
	if store.settings.Revision != 4 || len(store.settings.View.HiddenFeedSources) != 1 || store.settings.View.HiddenFeedSources[0] != "input" {
		t.Fatalf("lost concurrent browser write: %+v", store.settings)
	}
	const replace = `{"expected_revision":4,"view":{"hidden_feed_sources":["primary","peers"],"group_by_repository":true,"session_show":"all"}}`
	check("PUT", replace, `{"revision":5,"view":{"hidden_feed_sources":["primary","peers"],"group_by_repository":true,"session_sort":"activity","session_show":"all","session_group":"repository","session_order":"activity","show_automatic":false,"collapsed_sections":[]}}`)
	wantError(t, call("PUT", replace), 409, "revision_conflict")
	check("PUT", `{"expected_revision":5,"view":{"hidden_feed_sources":[],"group_by_repository":true,"session_show":"all"}}`,
		`{"revision":6,"view":{"hidden_feed_sources":[],"group_by_repository":true,"session_sort":"activity","session_show":"all","session_group":"repository","session_order":"activity","show_automatic":false,"collapsed_sections":[]}}`)
	if read := web("GET", "", "owner", ownerViewSite, 200); read.Revision != 6 || read.View.HiddenFeedSources == nil || len(read.View.HiddenFeedSources) != 0 {
		t.Fatalf("device did not clear filters: %+v", read.View)
	}
	const extended = `{"expected_revision":6,"view":{"group_by_repository":false,"session_show":"all","session_group":"groups","session_order":"created","show_automatic":true,"collapsed_sections":["other"]}}`
	check("PUT", extended, `{"revision":7,"view":{"hidden_feed_sources":[],"group_by_repository":false,"session_sort":"activity","session_show":"all","session_group":"groups","session_order":"created","show_automatic":true,"collapsed_sections":["other"]}}`)
	check("PUT", strings.Replace(initial, ":0", ":7", 1), `{"revision":8,"view":{"hidden_feed_sources":[],"group_by_repository":false,"session_sort":"activity","session_show":"all","session_group":"groups","session_order":"created","show_automatic":true,"collapsed_sections":["other"]}}`)
	if view := web("GET", "", "owner", ownerViewSite, 200).View; view.SessionGroup != "groups" || view.SessionOrder != "created" || !view.ShowAutomatic || !slices.Equal(view.CollapsedSections, []string{"other"}) {
		t.Fatal(view)
	}
	store.afterRead = func() {
		if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
	}
	wantMobile401(t, call("PUT", strings.Replace(initial, ":0", ":8", 1)), "revoked")
	if store.settings.Revision != 8 || len(store.settings.View.HiddenFeedSources) != 0 {
		t.Fatalf("revoked device changed settings: %+v", store.settings)
	}
}

func TestOwnerViewSignalsOnlyTheSavingOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
			cfg.OwnerViewSettings, cfg.Workspace = &viewFixture{}, manager
		})
		token := f.signIn()
		browser, err := manager.Subscribe(t.Context(), auth.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		defer browser.Close()
		device, err := manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(token))
		if err != nil {
			t.Fatal(err)
		}
		defer device.Close()
		other, err := manager.Subscribe(t.Context(), "other")
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()

		// Drain the snapshots and any already queued signals without waiting.
		check := func(want string) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			for _, sub := range []*workspace.Subscription{browser, device, other} {
				expected := want
				if sub == other {
					expected = ""
				}
				for {
					frame, err := sub.NextFrame(ctx)
					if err != nil {
						break
					}
					if frame.Kind != "owner_view" {
						continue
					}
					var got deviceFrame
					if json.Unmarshal(frame.Payload, &got) != nil || got.Type != "resource.upsert" || got.Kind != "owner_view" || got.ID != "owner" ||
						expected == "" || string(got.Data) != expected {
						t.Fatalf("unexpected view signal %s, want %q", frame.Payload, expected)
					}
					expected = ""
				}
				if expected != "" {
					t.Fatalf("missing view signal %s", expected)
				}
			}
		}
		check("")
		put := func(revision int) *http.Request {
			return jsonRequest(http.MethodPut, "/v1/settings/view", map[string]any{"expected_revision": revision,
				"view": map[string]any{"group_by_repository": false, "session_show": "all", "hidden_feed_sources": []string{"tools"}}})
		}
		if response := f.serve(withBrowser(put(0), f.browser, true)); response.Code != 200 {
			t.Fatal(response.Body)
		}
		check(`{"revision":1}`)
		wantError(t, f.serve(withBearer(put(0), token)), 409, "revision_conflict")
		check("")
		if response := f.serve(withBearer(put(1), token)); response.Code != 200 {
			t.Fatal(response.Body)
		}
		check(`{"revision":2}`)
	})
}

func TestOwnerViewSessionModes(t *testing.T) {
	// The same saved revision looks like an ungrouped list sorted by activity
	// to a client that only knows the legacy fields.
	for _, tc := range []struct {
		name         string
		fields       string
		group, order string
	}{
		{"legacy unchanged", `"group_by_repository":false`, "groups", "created"},
		{"legacy changes both", `"group_by_repository":true,"session_sort":"name"`, "repository", "name"},
		{"echo with changed grouping", `"group_by_repository":true,"session_sort":"activity","session_group":"groups","session_order":"created"`, "repository", "created"},
		{"echo with changed order", `"group_by_repository":false,"session_sort":"name","session_group":"groups","session_order":"created"`, "groups", "name"},
		{"new modes win", `"group_by_repository":true,"session_sort":"name","session_group":"none","session_order":"activity"`, "none", "activity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &viewFixture{}
			web := ownerViewServer(t, store)
			initial := web("PUT", `{"expected_revision":0,"view":{"hidden_feed_sources":["tools"],"group_by_repository":false,"session_sort":"activity","session_show":"pairs","session_group":"groups","session_order":"created","show_automatic":true,"collapsed_sections":["other","repository:team/repo"]}}`, "owner", ownerViewSite, 200)
			if initial.View.SessionOrder != "created" || initial.View.SessionSort != "activity" || initial.View.GroupByRepository {
				t.Fatal(initial.View)
			}
			body := `{"expected_revision":1,"view":{"hidden_feed_sources":["tools"],"session_show":"pairs",` + tc.fields + `}}`
			reply := web("PUT", body, "owner", ownerViewSite, 200)
			wantSort := "activity"
			if tc.order == "name" {
				wantSort = "name"
			}
			for _, v := range []*installation.OwnerView{reply.View, store.settings.View} {
				if v.SessionGroup != tc.group || v.SessionOrder != tc.order || v.GroupByRepository != (tc.group == "repository") ||
					v.SessionSort != wantSort ||
					!v.ShowAutomatic || !slices.Equal(v.CollapsedSections, initial.View.CollapsedSections) || !slices.Equal(v.HiddenFeedSources, []string{"tools"}) {
					t.Fatalf("unexpected view: %+v", v)
				}
			}
		})
	}
}

func TestOwnerViewCollapsedSections(t *testing.T) {
	call := ownerViewServer(t, &viewFixture{})
	put := func(revision int, fields string, status int) *installation.OwnerView {
		t.Helper()
		body := fmt.Sprintf(`{"expected_revision":%d,"view":{"group_by_repository":true,"session_show":"all","hidden_feed_sources":[],%s}}`, revision, fields)
		return call("PUT", body, "owner", ownerViewSite, status).View
	}
	for _, bad := range []string{
		`"session_group":"other"`, `"session_order":"other"`, `"session_sort":"created"`,
		`"show_automatic":null`, `"collapsed_sections":null`, `"collapsed_sections":["other","other"]`,
		`"collapsed_sections":["group:bad"]`, `"collapsed_sections":["repository:"]`, `"collapsed_sections":["unknown"]`,
		`"collapsed_sections":["repository:` + strings.Repeat("a", 290) + `"]`,
	} {
		put(0, bad, 400)
	}
	keys := []string{"other", "repository_unavailable", "no_repository", "group:0b8f6c1e-5a57-4d0c-9d0e-0f5f3d1c2a11"}
	for i := 0; i < 197; i++ {
		keys = append(keys, fmt.Sprintf("repository:%03d%s", i, strings.Repeat("a", 286)))
	}
	data, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	saved := put(0, `"show_automatic":true,"collapsed_sections":`+string(data), 200)
	if !slices.Equal(saved.CollapsedSections, keys[1:]) {
		t.Fatal("expected the last 200 keys in order")
	}
	put(0, `"show_automatic":false,"collapsed_sections":[]`, 409)
	kept := put(1, `"session_order":"created"`, 200)
	if !kept.ShowAutomatic || !slices.Equal(kept.CollapsedSections, keys[1:]) {
		t.Fatal("omitted values were lost")
	}
	cleared := put(2, `"show_automatic":false,"collapsed_sections":[]`, 200)
	if cleared.ShowAutomatic || cleared.CollapsedSections == nil || len(cleared.CollapsedSections) != 0 {
		t.Fatal("explicit false and empty list must clear the previous values")
	}
}
