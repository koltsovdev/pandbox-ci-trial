package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type outputPolicyFixture struct {
	policy  installation.OutputPolicy
	owner   string
	writes  int
	saveErr error
}

func (f *outputPolicyFixture) View(_ context.Context, owner string) (installation.OutputPolicy, error) {
	f.owner = owner
	return f.policy, nil
}
func (f *outputPolicyFixture) Update(ctx context.Context, owner string, revision, limit int64, mayWrite func(context.Context) error) (installation.OutputPolicy, error) {
	f.owner = owner
	if err := installation.ValidateOutputStorageLimit(limit); err != nil {
		return f.policy, err
	}
	if revision != f.policy.Revision {
		return f.policy, installation.ErrOutputPolicyConflict
	}
	if err := errors.Join(mayWrite(ctx), f.saveErr); err != nil {
		return f.policy, err
	}
	f.writes++
	f.policy.Revision++
	f.policy.Requested = limit
	f.policy.Status = "applying"
	return f.policy, nil
}
func TestOutputStorageOwnerAuthenticationValidationAndCAS(t *testing.T) {
	now := time.Now().UTC()
	factorAt := now.Add(-time.Minute)
	store := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factorAt, PasswordVerifiedAt: factorAt, MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)}}
	service, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	fixture := &outputPolicyFixture{policy: installation.OutputPolicy{Revision: 1, Requested: installation.DefaultExecutionOutputStorageLimit, Effective: installation.DefaultExecutionOutputStorageLimit, Status: "applied"}}
	mux := http.NewServeMux()
	outputStorageAPI{policy: fixture, auth: authAPI{service: service, publicOrigin: "https://pandbox.example"}}.register(mux)
	request := func(method, body, credential string, expected int) {
		t.Helper()
		r := httptest.NewRequest(method, "/v1/settings/execution-output", strings.NewReader(body))
		r.Header.Set("Origin", "https://pandbox.example")
		r.Header.Set("Content-Type", "application/json")
		if credential == "cookie" {
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		} else if credential != "" {
			r.Header.Set("Authorization", credential)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("%s %s status=%d body=%s", method, body, w.Code, w.Body.String())
		}
	}
	request("GET", "", "", 401)
	request("GET", "", "Bearer execution-token", 403)
	request("GET", "", "cookie", 200)
	if fixture.owner != auth.OwnerID {
		t.Fatal("server did not resolve authenticated owner")
	}
	for _, value := range []string{"0", "-1", "1", "9007199254740992", "9223372036854775808", "1.5", "\"invalid\""} {
		request("PUT", `{"expected_revision":1,"execution_output_storage_limit_bytes":`+value+`}`, "cookie", 400)
	}
	request("PUT", `{"expected_revision":1,"execution_output_storage_limit_bytes":2147483648,"owner_id":"foreign"}`, "cookie", 400)
	request("PUT", `{"expected_revision":1,"execution_output_storage_limit_bytes":2147483648}`, "Bearer execution-token", 400)
	request("PUT", `{"expected_revision":1,"execution_output_storage_limit_bytes":2147483648}`, "cookie", 200)
	request("PUT", `{"expected_revision":1,"execution_output_storage_limit_bytes":4294967296}`, "cookie", 409)
	if fixture.writes != 1 || fixture.policy.Requested != 2<<30 {
		t.Fatal("invalid or stale edit changed quota")
	}
}
