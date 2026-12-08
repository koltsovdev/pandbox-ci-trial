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
