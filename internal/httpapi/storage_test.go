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
	"github.com/koltsovdev/pandbox/internal/storage"
)

type storageFixture struct {
	refreshes int
	removals  []string
}

func (f *storageFixture) View(context.Context) (storage.View, error) {
	return storage.View{Freshness: storage.Freshness{State: storage.FreshnessNone}}, nil
}
func (*storageFixture) StatisticsView(context.Context) (storage.StatisticsView, error) {
	return storage.StatisticsView{}, nil
}
func (*storageFixture) StatisticsVersion(context.Context) (storage.StatisticsVersion, error) {
	return storage.StatisticsVersion{}, nil
}
func (f *storageFixture) Refresh(ctx context.Context) (storage.View, error) {
	f.refreshes++
	return f.View(ctx)
}
func (f *storageFixture) UpdateSettings(_ context.Context, revision int64, companions []string) (storage.Settings, error) {
	if revision != 0 {
		return storage.Settings{}, storage.ErrSettingsConflict
	}
	return storage.Settings{Revision: 1, CompanionProjects: companions}, nil
}
func (f *storageFixture) Images(context.Context, string) (storage.ImagePage, error) {
	return storage.ImagePage{Images: []storage.ImageEntry{}}, nil
}
func (f *storageFixture) RequestRemoval(_ context.Context, key string, generation int64, image string) error {
	if generation < 0 {
		return storage.ErrRemovalInvalid
	}
	if generation != 3 {
		return storage.ErrSelectionStale
	}
	f.removals = append(f.removals, key)
	return nil
}

// TestStorageIsOwnerOnlyAndQueuesWithoutWaiting checks that the Storage page
// needs the owner browser session, that service tokens and cross-origin
// mutations are refused, that a refresh and a removal are accepted and not
// waited for, and that a stale selection answers a conflict.
func TestStorageIsOwnerOnlyAndQueuesWithoutWaiting(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)}}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &storageFixture{}
	mux := http.NewServeMux()
	storageAPI{service: fixture, auth: authAPI{service: service, publicOrigin: "https://pandbox.example"}}.register(mux)
	request := func(method, path, body, credential, origin string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		if credential == "cookie" {
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			r.Header.Set("Authorization", credential)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s %s %s status=%d body=%s", method, path, body, w.Code, w.Body.String())
		}
		return w
	}
	const origin = "https://pandbox.example"
	for _, path := range []string{"/v1/settings/storage", "/v1/settings/storage/images"} {
		request("GET", path, "", "", origin, 401)
		request("GET", path, "", "Bearer service-token", origin, 403)
		request("GET", path, "", "cookie", origin, 200)
	}
	request("POST", "/v1/settings/storage/refresh", "", "Bearer service-token", origin, 400)
	request("POST", "/v1/settings/storage/refresh", "", "cookie", "https://foreign.example", 403)
	w := request("POST", "/v1/settings/storage/refresh", "", "cookie", origin, 202)
	var view storage.View
	if json.Unmarshal(w.Body.Bytes(), &view) != nil || view.Freshness.State != storage.FreshnessNone || fixture.refreshes != 1 {
		t.Fatalf("refresh body %s refreshes %d", w.Body.String(), fixture.refreshes)
	}
	removal := `{"build_key":"k","generation":%d,"image_id":"sha256:` + strings.Repeat("a", 64) + `"}`
	request("POST", "/v1/settings/storage/images/removals", strings.Replace(removal, "%d", "3", 1), "cookie", "https://foreign.example", 403)
	request("POST", "/v1/settings/storage/images/removals", strings.Replace(removal, "%d", "2", 1), "cookie", origin, 409)
	request("POST", "/v1/settings/storage/images/removals", strings.Replace(removal, "%d", "3", 1), "cookie", origin, 202)
	if len(fixture.removals) != 1 {
		t.Fatalf("removals %v", fixture.removals)
	}
	request("POST", "/v1/settings/storage/images/removals", strings.Replace(removal, "%d", "-1", 1), "cookie", origin, 400)
	request("PUT", "/v1/settings/storage", `{"expected_revision":0}`, "cookie", origin, 400)
	request("PUT", "/v1/settings/storage", `{"expected_revision":0,"companion_projects":["legacy"]}`, "cookie", origin, 200)
	request("PUT", "/v1/settings/storage", `{"expected_revision":5,"companion_projects":[]}`, "cookie", origin, 409)
}
