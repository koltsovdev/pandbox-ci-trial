package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
)

type connectionChecks struct {
	started []string
	err     error
}

func (c *connectionChecks) RetryCodexConnection(_ context.Context, owner string) error {
	c.started = append(c.started, "codex "+owner)
	return c.err
}

func (c *connectionChecks) CheckClaudeConnection(_ context.Context, owner string) error {
	c.started = append(c.started, "claude "+owner)
	return c.err
}

// A device starts the same check as the browser and learns only that it was
// accepted. No other credential starts one.
func TestMobileConnectionCheck(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	checks := &connectionChecks{}
	mux := http.NewServeMux()
	connectionCheckAPI{service: checks, auth: f.authAPI()}.register(mux)
	handler := mobileGate{service: f.service, mux: mux, available: true, next: mux}
	token, revoked := f.signIn(), f.signIn()
	if result := f.serve(withBearer(httptest.NewRequest(http.MethodPost, mobileLogoutPath, nil), revoked)); result.Code != http.StatusNoContent {
		t.Fatalf("sign out = %d %s", result.Code, result.Body)
	}
	_, serviceToken, err := f.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read", "sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	request := func(agent string) *http.Request {
		return httptest.NewRequest(http.MethodPost, "/api/v1/integrations/"+agent+"/check", nil)
	}
	for _, test := range []struct{ agent, browserBody, golden string }{
		{"codex", "", "error_codex_check_unavailable.json"},
		{"claude", `{"accepted":true}`, "error_claude_check_not_ready.json"},
	} {
		checks.started, checks.err = nil, nil
		if device := serveWith(handler, withBearer(request(test.agent), token)); device.Code != http.StatusAccepted || device.Body.Len() != 0 {
			t.Fatalf("%s: device = %d %s", test.agent, device.Code, device.Body)
		}
		if browser := serveWith(handler, withBrowser(request(test.agent), f.browser, true)); browser.Code != http.StatusAccepted || strings.TrimSpace(browser.Body.String()) != test.browserBody {
			t.Fatalf("%s: browser = %d %s", test.agent, browser.Code, browser.Body)
		}
		want := test.agent + " " + auth.OwnerID
		if !slices.Equal(checks.started, []string{want, want}) {
			t.Fatalf("%s: started %q", test.agent, checks.started)
		}

		checks.err = errors.New("SENTINEL")
		goldenMobileError(t, test.golden, serveWith(handler, withBearer(request(test.agent), token)))

		checks.started, checks.err = nil, nil
		wantMobile401(t, serveWith(handler, withBearer(request(test.agent), revoked)), "revoked")
		if result := serveWith(handler, withBearer(request(test.agent), serviceToken)); result.Code != http.StatusBadRequest || !strings.Contains(result.Body.String(), `"code":"ambiguous_credentials"`) {
			t.Fatalf("%s: service token = %d %s", test.agent, result.Code, result.Body)
		}
		if result := serveWith(handler, request(test.agent)); result.Code != http.StatusUnauthorized {
			t.Fatalf("%s: nobody = %d %s", test.agent, result.Code, result.Body)
		}
		if len(checks.started) != 0 {
			t.Fatalf("%s: a refused caller started %q", test.agent, checks.started)
		}
	}
}
