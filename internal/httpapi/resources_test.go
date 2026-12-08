package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
)

func TestStatisticsRequiresOwnerBrowserSession(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{
		owner: auth.Owner{
			ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1,
			MFA: &auth.ActiveMFA{Generation: 1},
		},
		session: auth.WebSession{
			ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"),
			SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour),
		},
	}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	resourceAPI{sessions: sessionAPI{auth: authAPI{service: service}}}.register(mux)
	for _, test := range []struct {
		path, bearer string
		cookie       bool
		want         int
	}{
		{path: "/v1/settings/statistics", want: http.StatusUnauthorized},
		{path: "/v1/settings/statistics", bearer: "Bearer service-token", want: http.StatusForbidden},
		{path: "/v1/settings/statistics?range=not-a-range", cookie: true, want: http.StatusBadRequest},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		if test.bearer != "" {
			request.Header.Set("Authorization", test.bearer)
		}
		if test.cookie {
			request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		}
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, request)
		if result.Code != test.want {
			t.Fatalf("GET %s = %d, want %d, body %s", test.path, result.Code, test.want, result.Body)
		}
		if test.want == http.StatusForbidden {
			body := result.Body.String()
			if !strings.Contains(body, "browser_owner_required") || !strings.Contains(body, "Statistics require an owner browser session") {
				t.Fatalf("unexpected Statistics authorization error: %s", body)
			}
		}
	}
}
