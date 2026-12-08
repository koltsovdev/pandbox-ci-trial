package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type controlledResultFixture struct {
	*pairServiceFixture
	reads int
}

func (f *controlledResultFixture) ControlledTurnResult(_ context.Context, owner, id, key string) ([]byte, error) {
	f.reads++
	if owner != auth.OwnerID || id != "p1" || key != strings.Repeat("a", 64) {
		return nil, conversation.ErrNotFound
	}
	return []byte("result bytes"), nil
}

func TestControlledResultRouteRequiresBothServiceScopes(t *testing.T) {
	for _, tc := range []struct {
		name, credential, key string
		scopes                []string
		status                int
	}{
		{"no service credential", "", strings.Repeat("a", 64), []string{"sessions:read", "executions:write"}, 401},
		{"missing execution scope", "fixture-token", strings.Repeat("a", 64), []string{"sessions:read"}, 401},
		{"missing session scope", "fixture-token", strings.Repeat("a", 64), []string{"executions:write"}, 401},
		{"invalid operation key", "fixture-token", "some-file.json", []string{"sessions:read", "executions:write"}, 400},
		{"access to bound result", "fixture-token", strings.Repeat("a", 64), []string{"sessions:read", "executions:write"}, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, err := auth.NewService(archiveTokenStore{scopes: tc.scopes})
			if err != nil {
				t.Fatal(err)
			}
			f := &controlledResultFixture{pairServiceFixture: newPairServiceFixture()}
			mux := http.NewServeMux()
			conversationAPI{service: f, sessions: sessionAPI{auth: authAPI{service: service}}}.register(mux)
			req := httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/controlled-turns/"+tc.key+"/result", nil)
			if tc.credential != "" {
				req.Header.Set("Authorization", "Bearer "+tc.credential)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("collection got %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if tc.status == http.StatusOK {
				if f.reads != 1 || w.Body.String() != "result bytes" || w.Header().Get("Content-Type") != "application/octet-stream" ||
					w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("authorized collection did not return a bounded file response")
				}
			} else if f.reads != 0 {
				t.Fatal("an unauthorized request triggered a file read")
			}
		})
	}
}
