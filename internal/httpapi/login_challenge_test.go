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
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type loginChallengeStore struct{ tokenActionStore }

func (s *loginChallengeStore) CreateWebSession(_ context.Context, value auth.WebSession) error {
	s.session = value
	return nil
}
func loginChallengeHandler(t *testing.T, expires time.Time) (http.Handler, *loginChallengeStore) {
	t.Helper()
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := cipher.Seal([]byte("JBSWY3DPEHPK3PXP"), []byte("pandbox:mfa:owner:active:1"))
	if err != nil {
		t.Fatal(err)
	}
	owner := auth.Owner{ID: auth.OwnerID, Revision: 1, SessionVersion: 1, SetupState: auth.SetupActive,
		MFA:   &auth.ActiveMFA{Generation: 1, Ciphertext: encrypted, RecoveryHashes: []string{tokenTestHash("recovery", "usablecode")}},
		Grant: &auth.Grant{Purpose: auth.GrantLoginMFA, Hash: tokenTestHash("login_mfa", "challenge"), ExpiresAt: expires, SecurityVersion: 1, Generation: 1}}
	store := &loginChallengeStore{tokenActionStore: tokenActionStore{owner: owner}}
	service, err := auth.NewServiceWithCipher(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	authAPI{service: service, publicOrigin: "https://pandbox.example"}.register(mux)
	return mux, store
}
func submitLoginFactor(handler http.Handler, grant, factor string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"recovery_code": factor})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/auth/two-factor", strings.NewReader(string(body)))
	request.Header.Set("Origin", "https://pandbox.example")
	request.Header.Set("Content-Type", "application/json")
	if grant != "" {
		request.AddCookie(&http.Cookie{Name: auth.MFAChallengeCookieName, Value: grant})
	}
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, request)
	return result
}
func requireLoginError(t *testing.T, result *httptest.ResponseRecorder, code string) {
	t.Helper()
	if result.Code != 401 || !strings.Contains(result.Body.String(), `"code":"`+code+`"`) {
		t.Fatalf("login result=%d %s; expected %s", result.Code, result.Body.String(), code)
	}
}
func TestLoginChallengeHTTPKeepsInvalidFactorRetryable(t *testing.T) {
	handler, store := loginChallengeHandler(t, time.Now().Add(time.Hour))
	requireLoginError(t, submitLoginFactor(handler, "challenge", "wrong-code"), "invalid_credentials")
	if store.owner.Grant == nil {
		t.Fatal("wrong factor consumed the challenge")
	}
	accepted := submitLoginFactor(handler, "challenge", "usable-code")
	if accepted.Code != 200 || store.owner.Grant != nil || store.session.TokenHash == "" {
		t.Fatalf("valid retry was not accepted: %d %s", accepted.Code, accepted.Body.String())
	}
	requireLoginError(t, submitLoginFactor(handler, "challenge", "usable-code"), "login_challenge_expired")
}
func TestLoginChallengeHTTPSeparatesMissingAndExpiredGrants(t *testing.T) {
	for _, grant := range []string{"", "challenge", "unknown-grant"} {
		t.Run(grant, func(t *testing.T) {
			handler, _ := loginChallengeHandler(t, time.Now().Add(-time.Minute))
			requireLoginError(t, submitLoginFactor(handler, grant, "usable-code"), "login_challenge_expired")
		})
	}
}
