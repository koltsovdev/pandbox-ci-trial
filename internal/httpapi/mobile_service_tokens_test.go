package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const serviceTokensPath = "/api/v1/service-tokens"

type serviceTokenFixture struct {
	*mobileHTTPFixture
	t     *testing.T
	token string
	phone *workspace.Subscription
	logs  bytes.Buffer
}

// newServiceTokenFixture runs inside a synctest bubble.
func newServiceTokenFixture(t *testing.T) *serviceTokenFixture {
	t.Helper()
	manager, err := workspace.NewManager(t.Context(), &mobileWorkspaceSource{}, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	s := &serviceTokenFixture{t: t}
	s.mobileHTTPFixture = newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.Workspace, cfg.Logger = manager, slog.New(slog.NewJSONHandler(&s.logs, nil))
	})
	s.service.SetServiceTokenNotifier(func() { manager.NotifySettings(auth.OwnerID, workspace.SettingsServiceTokens) })
	s.token = s.signIn()
	s.phone, err = manager.SubscribeMobile(t.Context(), auth.OwnerID, deviceID(s.token))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.phone.Close)
	s.heard()
	return s
}

func (s *serviceTokenFixture) heard() []string {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var ids []string
	for {
		frame, err := s.phone.NextFrame(ctx)
		if err != nil {
			return ids
		}
		var got deviceFrame
		if json.Unmarshal(frame.Payload, &got) == nil && got.Kind == "settings" {
			ids = append(ids, got.ID)
		}
	}
}

func (s *serviceTokenFixture) wantHeard(what string, count int) {
	s.t.Helper()
	if got := s.heard(); !slices.Equal(got, slices.Repeat([]string{"service_tokens"}, count)) {
		s.t.Fatalf("%s sent %q, want %d events", what, got, count)
	}
}

func (s *serviceTokenFixture) device(method, path string) *httptest.ResponseRecorder {
	return s.serve(withBearer(httptest.NewRequest(method, path, nil), s.token))
}

func (s *serviceTokenFixture) browserSends(method, path string) *httptest.ResponseRecorder {
	return s.serve(withBrowser(httptest.NewRequest(method, path, nil), s.browser, true))
}

// uses reports whether the Pandbox API still accepts the token.
func (s *serviceTokenFixture) uses(raw string) bool {
	_, err := s.service.AuthenticateService(s.t.Context(), raw, "sessions:read")
	return err == nil
}

func (s *serviceTokenFixture) failTokens(err error) {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	s.store.tokenErr = err
}

// wantJournal checks the one line of a revocation, or its absence for outcome
// "none".
func (s *serviceTokenFixture) wantJournal(id, outcome string) {
	s.t.Helper()
	lines := changes(s.t, &s.logs)
	if outcome == "none" {
		if len(lines) != 0 {
			s.t.Fatalf("journal = %v", lines)
		}
		return
	}
	got := ""
	if len(lines) == 1 && lines[0]["outcome"] != nil {
		got = lines[0]["outcome"].(string)
	}
	if len(lines) != 1 || lines[0]["device_id"] != deviceID(s.token) || lines[0]["action"] != "DELETE "+serviceTokensPath+"/{id}" ||
		lines[0]["resource_type"] != "service-tokens" || lines[0]["resource_id"] != id || got != outcome {
		s.t.Fatalf("journal = %v, want %s with outcome %q", lines, id, outcome)
	}
}

// A device lists the tokens that work and revokes one. Neither an answer nor
// the log has anything of a token, its hash or its name.
func TestMobileServiceTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServiceTokenFixture(t)
		if empty := s.device(http.MethodGet, serviceTokensPath); empty.Code != http.StatusOK || strings.TrimSpace(empty.Body.String()) != `{"service_tokens":[]}` {
			t.Fatalf("no tokens = %d %s", empty.Code, empty.Body)
		}
		first, firstRaw, err := s.service.CreateServiceToken(t.Context(), "SECRET-FIRST", []string{"sessions:read", "sessions:write"})
		if err != nil {
			t.Fatal(err)
		}
		s.wantHeard("an issued token", 1)
		second, secondRaw, err := s.service.CreateServiceToken(t.Context(), "SECRET-SECOND", []string{"sessions:read"})
		if err != nil {
			t.Fatal(err)
		}
		used := time.Now().UTC()
		second.LastUsedAt = &used
		s.store.mu.Lock()
		s.store.tokens[second.TokenHash] = second
		s.store.mu.Unlock()
		s.heard()
		s.logs.Reset()

		view := func(token auth.ServiceToken) map[string]any {
			want := map[string]any{"id": token.ID, "name": token.Name, "created_at": token.CreatedAt.Format(time.RFC3339Nano), "scopes": []any{}}
			for _, scope := range token.Scopes {
				want["scopes"] = append(want["scopes"].([]any), scope)
			}
			if token.LastUsedAt != nil {
				want["last_used_at"] = token.LastUsedAt.Format(time.RFC3339Nano)
			}
			return want
		}
		wantList := func(step string, tokens ...auth.ServiceToken) {
			t.Helper()
			list := s.device(http.MethodGet, serviceTokensPath)
			var body struct {
				Tokens []map[string]any `json:"service_tokens"`
			}
			if err := json.Unmarshal(list.Body.Bytes(), &body); err != nil || list.Code != http.StatusOK || len(body.Tokens) != len(tokens) {
				t.Fatalf("%s: list = %d %s (%v)", step, list.Code, list.Body, err)
			}
			for i, token := range tokens {
				if !reflect.DeepEqual(body.Tokens[i], view(token)) {
					t.Fatalf("%s: token = %v, want %v", step, body.Tokens[i], view(token))
				}
			}
			for _, secret := range []string{firstRaw, secondRaw, first.TokenHash, second.TokenHash} {
				if strings.Contains(list.Body.String(), secret[:12]) {
					t.Fatalf("%s: a part of a token or its hash reached the device", step)
				}
			}
		}
		wantList("issued", first, second)
		s.wantHeard("a list", 0)
		s.wantJournal("", "none")

		if revoked := s.device(http.MethodDelete, serviceTokensPath+"/"+first.ID); revoked.Code != http.StatusNoContent || revoked.Body.Len() != 0 {
			t.Fatalf("revoke = %d %s", revoked.Code, revoked.Body)
		}
		if s.uses(firstRaw) || !s.uses(secondRaw) {
			t.Fatal("the wrong token works")
		}
		s.wantHeard("a device's revocation", 1)
		logged := s.logs.String()
		s.wantJournal(first.ID, "")
		if strings.Contains(logged, "SECRET") || strings.Contains(logged, firstRaw[:12]) || strings.Contains(logged, first.TokenHash[:12]) {
			t.Fatalf("the log names the token: %s", logged)
		}
		wantList("revoked", second)
		if again := s.device(http.MethodDelete, serviceTokensPath+"/"+first.ID); again.Code != http.StatusNoContent {
			t.Fatalf("revoked again = %d %s", again.Code, again.Body)
		}
		s.heard()

		// The browser still gets the revoked ones, and its change is told too.
		if list := s.browserSends(http.MethodGet, serviceTokensPath); list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"revoked_at"`) || !strings.Contains(list.Body.String(), first.ID) {
			t.Fatalf("browser list = %d %s", list.Code, list.Body)
		}
		if revoked := s.browserSends(http.MethodDelete, serviceTokensPath+"/"+second.ID); revoked.Code != http.StatusNoContent || s.uses(secondRaw) {
			t.Fatalf("browser revocation = %d %s", revoked.Code, revoked.Body)
		}
		s.wantHeard("the browser's revocation", 1)
		wantList("all revoked")

		// Only a browser issues a token.
		issue := jsonRequest(http.MethodPost, serviceTokensPath, map[string]any{"name": "new", "scopes": []string{"sessions:read"}})
		wantError(t, s.serve(withBearer(issue, s.token)), http.StatusForbidden, "mobile_route_forbidden")
		s.wantHeard("a refused issue", 0)
	})
}

// A revocation whose result is unknown is told of; one that was not attempted
// is not. The cause stays in neither the answer nor the log.
func TestMobileServiceTokenWithAnUnknownResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newServiceTokenFixture(t)
		token, _, err := s.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read"})
		if err != nil {
			t.Fatal(err)
		}
		s.heard()
		path := serviceTokensPath + "/" + token.ID
		cause := errors.New("lost " + mobileSecret)
		for name, test := range map[string]struct {
			err   error
			heard int
		}{
			"unconfirmed":   {&writeoutcome.UnconfirmedError{Err: cause}, 1},
			"not attempted": {cause, 0},
		} {
			s.failTokens(test.err)
			s.logs.Reset()
			result := s.device(http.MethodDelete, path)
			wantError(t, result, http.StatusInternalServerError, "internal_error")
			s.wantHeard(name+" from a device", test.heard)
			logged := s.logs.String()
			if strings.Contains(result.Body.String()+logged, mobileSecret) || strings.Count(logged, `"event":"api_operation_failed"`) != 1 {
				t.Fatalf("%s: answer %s, log %s", name, result.Body, logged)
			}
			s.wantJournal(token.ID, "unconfirmed")

			wantError(t, s.browserSends(http.MethodDelete, path), http.StatusInternalServerError, "internal_error")
			s.wantHeard(name+" from the browser", test.heard)
			if _, raw, err := s.service.CreateServiceToken(t.Context(), "new", []string{"sessions:read"}); err == nil || raw != "" {
				t.Fatalf("%s: issued %q, %v", name, raw, err)
			}
			s.wantHeard(name+" issue", test.heard)
		}
		wantError(t, s.device(http.MethodGet, serviceTokensPath), http.StatusInternalServerError, "internal_error")
		s.failTokens(nil)
	})
}

// A device that is revoked after the gate admitted it revokes nothing.
func TestMobileServiceTokenOfARevokedDevice(t *testing.T) {
	for _, unavailable := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			s := newServiceTokenFixture(t)
			token, raw, err := s.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read"})
			if err != nil {
				t.Fatal(err)
			}
			s.heard()
			s.store.mu.Lock()
			s.store.onTouch = func(ctx context.Context) {
				if unavailable {
					s.store.mu.Lock()
					s.store.deviceReadErr = errors.New("the store is down")
					s.store.mu.Unlock()
				} else if err := s.service.RevokeMobileDevice(ctx, auth.OwnerID, deviceID(s.token)); err != nil {
					t.Error(err)
				}
			}
			s.store.mu.Unlock()
			result := s.device(http.MethodDelete, serviceTokensPath+"/"+token.ID)
			if unavailable {
				if result.Code != http.StatusServiceUnavailable {
					t.Fatalf("answer = %d %s", result.Code, result.Body)
				}
			} else {
				wantMobile401(t, result, "revoked")
			}
			if !s.uses(raw) {
				t.Fatal("the token was revoked")
			}
			s.wantHeard("a refused revocation", 0)
		})
	}
}
