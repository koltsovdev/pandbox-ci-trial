package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/integrations"
)

// brokenCredentials fails every write, as a store that is down.
type brokenCredentials struct{ *credentialRecords }

var errCredentialsDown = errors.New("the store is down " + mobileSecret)

func (brokenCredentials) UpsertCredential(context.Context, credentials.Record) error {
	return errCredentialsDown
}
func (brokenCredentials) InsertCredential(context.Context, credentials.Record) (bool, error) {
	return false, errCredentialsDown
}
func (brokenCredentials) DeleteCredential(context.Context, string, string) error {
	return errCredentialsDown
}

type tokenVerdict struct{ err error }

func (v *tokenVerdict) ValidateToken(context.Context, string) error { return v.err }

type gitHubVerdict struct{ *tokenVerdict }

func (v gitHubVerdict) ValidateToken(context.Context, string) (github.TokenKind, error) {
	return github.TokenClassic, v.err
}

// 400 is a token that failed its check or an unknown integration. A failure of
// Pandbox's own store is 503 and does not claim that nothing was saved.
func TestIntegrationWritesTellAPandboxFailureFromABadToken(t *testing.T) {
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(brokenCredentials{&credentialRecords{records: map[string]credentials.Record{}}}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	verdict := &tokenVerdict{}
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		service, err := integrations.NewServiceWithCatalog(t.Context(), t.Context(), vault, verdict, cfg.Auth, unusedAgentRuntime{}, unusedCodexCatalog{},
			slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		service.SetGitHub(gitHubVerdict{verdict})
		cfg.Integrations = service
	})
	send := func(method, kind, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, "/api/v1/integrations/"+kind, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		return f.serve(withBrowser(request, f.browser, true))
	}
	const token = `{"token":"` + mobileSecret + `"}`
	unconfirmed := func(name string, result *httptest.ResponseRecorder) {
		t.Helper()
		wantError(t, result, http.StatusServiceUnavailable, "dependency_unavailable")
		if body := result.Body.String(); !strings.Contains(body, "Could not confirm") || strings.Contains(body, mobileSecret) {
			t.Fatalf("%s = %s", name, body)
		}
	}
	for _, kind := range []string{"github", "gitlab", "claude"} {
		unconfirmed("save "+kind, send(http.MethodPut, kind, token))
	}
	unconfirmed("save context", send(http.MethodPut, "claude/context", `{"auto_compact":true,"threshold":400000,"percentage_base":"window"}`))
	for _, kind := range []string{"github", "gitlab", "openai", "claude"} {
		unconfirmed("disconnect "+kind, send(http.MethodDelete, kind, ""))
	}
	wantError(t, send(http.MethodDelete, "unknown", ""), http.StatusBadRequest, "invalid_request")
	wantError(t, send(http.MethodPut, "claude", `{"token":"two words"}`), http.StatusBadRequest, "invalid_claude_token")

	verdict.err = errors.New("the provider answered 500 " + mobileSecret)
	for _, kind := range []string{"github", "gitlab"} {
		result := send(http.MethodPut, kind, token)
		wantError(t, result, http.StatusBadRequest, "invalid_"+kind+"_token")
		if strings.Contains(result.Body.String(), mobileSecret) {
			t.Fatalf("%s = %s", kind, result.Body)
		}
	}
	verdict.err = github.ErrTokenScope
	if result := send(http.MethodPut, "github", token); !strings.Contains(result.Body.String(), "needs the repo scope") {
		t.Fatalf("scope = %s", result.Body)
	}
}
