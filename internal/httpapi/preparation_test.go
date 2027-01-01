package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type preparationFixture struct {
	mu     sync.Mutex
	status tools.PreparationStatus
	err    error
}

func (f *preparationFixture) PreparationStatus(context.Context) (tools.PreparationStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.err
}

func (f *preparationFixture) set(status tools.PreparationStatus, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.err = status, err
}
func TestPreparationQueueRetainsCompatibilityFieldsAndRemovesMutation(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)}}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &preparationFixture{status: tools.PreparationStatus{ConfiguredRevision: 9, EffectiveRevision: 8, ConfiguredConcurrency: tools.PreparationConcurrency, EffectiveConcurrency: 5,
		QueuedCount: 1, Queue: &tools.PreparationQueue{Items: []tools.PreparationQueueItem{{BuildKey: "pending", Kind: "tool", Component: "codex", Version: "0.160.0", State: "queued", Position: 1}}}}}
	mux := http.NewServeMux()
	preparationAPI{store: fixture, sessions: sessionAPI{auth: authAPI{service: service, publicOrigin: "https://pandbox.example"}}}.register(mux)
	request := func(method, body, origin, credentials string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		path := "/v1/preparation"
		if method == "PUT" {
			path += "/config"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if credentials == "cookie" {
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credentials != "" {
			r.Header.Set("Authorization", credentials)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s %s: status=%d body=%s", method, body, w.Code, w.Body)
		}
		return w
	}
	const origin = "https://pandbox.example"
	request("GET", "", origin, "", 401)
	response := request("GET", "", origin, "cookie", 200)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{
		"configured_concurrency": "1", "effective_concurrency": "5",
		"configured_revision": "9", "effective_revision": "8",
	} {
		if string(fields[field]) != want {
			t.Errorf("%s = %s, want %s", field, fields[field], want)
		}
	}
	var queue tools.PreparationQueue
	if err := json.Unmarshal(fields["queue"], &queue); err != nil || queue.Omitted != 0 || len(queue.Items) != 1 || !reflect.DeepEqual(queue.Items[0], fixture.status.Queue.Items[0]) {
		t.Fatalf("queue display contract: %s (%v)", fields["queue"], err)
	}
	request("PUT", `{"expected_revision":9,"concurrent_builds":3}`, origin, "cookie", http.StatusNotFound)
	fixture.err = errors.New("private database error")
	response = request("GET", "", origin, "cookie", 503)
	if strings.Contains(response.Body.String(), "private database error") {
		t.Fatal("private error leaked")
	}
}

func TestPreparationQueueAllowsReadTokenButNotWriteOnlyToken(t *testing.T) {
	for _, scope := range []string{"sessions:read", "sessions:write"} {
		service, err := auth.NewService(archiveTokenStore{scopes: []string{scope}})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		preparationAPI{store: &preparationFixture{}, sessions: sessionAPI{auth: authAPI{service: service}}}.register(mux)
		request := httptest.NewRequest("GET", "/v1/preparation", nil)
		request.Header.Set("Authorization", "Bearer test-token")
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		want := 401
		if scope == "sessions:read" {
			want = 200
		}
		if response.Code != want {
			t.Fatalf("%s: %d %s", scope, response.Code, response.Body)
		}
	}
}
