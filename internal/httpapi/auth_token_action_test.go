package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
)

type tokenActionStore struct {
	auth.DurableRepository
	owner   auth.Owner
	session auth.WebSession
	tokens  map[string]auth.ServiceToken
}

func (s *tokenActionStore) OwnerByID(context.Context, string) (auth.Owner, error) {
	owner := s.owner
	factor := *owner.MFA
	factor.RecoveryHashes = append([]string(nil), factor.RecoveryHashes...)
	owner.MFA = &factor
	owner.FactorFailures = append([]time.Time(nil), owner.FactorFailures...)
	return owner, nil
}
func (s *tokenActionStore) WebSessionByTokenHash(_ context.Context, hash string, now time.Time) (auth.WebSession, error) {
	if hash != s.session.TokenHash || !s.session.ExpiresAt.After(now) {
		return auth.WebSession{}, auth.ErrInvalidSession
	}
	return s.session, nil
}
func (s *tokenActionStore) ReplaceOwnerCAS(_ context.Context, revision int64, owner auth.Owner) error {
	if revision != s.owner.Revision {
		return auth.ErrConflict
	}
	s.owner = owner
	return nil
}
func (s *tokenActionStore) RotateWebSession(_ context.Context, old string, session auth.WebSession) error {
	if old != s.session.TokenHash {
		return auth.ErrConflict
	}
	s.session = session
	return nil
}
func (s *tokenActionStore) CreateServiceToken(_ context.Context, token auth.ServiceToken) error {
	s.tokens[token.ID] = token
	return nil
}
func (s *tokenActionStore) ListServiceTokens(context.Context) ([]auth.ServiceToken, error) {
	result := []auth.ServiceToken{}
	for _, token := range s.tokens {
		result = append(result, token)
	}
	return result, nil
}
func (s *tokenActionStore) RevokeServiceToken(_ context.Context, id string, now time.Time) error {
	token, ok := s.tokens[id]
	if !ok {
		return errors.New("not found")
	}
	token.RevokedAt = &now
	s.tokens[id] = token
	return nil
}
func tokenTestHash(purpose, raw string) string {
	sum := sha256.Sum256([]byte("pandbox:" + purpose + ":" + raw))
	return hex.EncodeToString(sum[:])
}

func TestTokenActionHTTPFactorOnlyIssueAndOwnerRevoke(t *testing.T) {
	now := time.Now().UTC()
	cipher, _ := cryptoutil.NewAEAD(make([]byte, 32))
	encrypted, err := cipher.Seal([]byte("JBSWY3DPEHPK3PXP"), []byte("pandbox:mfa:owner:active:1"))
	if err != nil {
		t.Fatal(err)
	}
	factorAt := now.Add(-time.Hour)
	store := &tokenActionStore{
		owner:   auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Ciphertext: encrypted, Generation: 1, RecoveryHashes: []string{tokenTestHash("recovery", "confirmationcode")}}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: now.Add(-2 * time.Hour), PasswordVerifiedAt: now.Add(-2 * time.Hour), MFAVerifiedAt: &factorAt, ExpiresAt: now.Add(time.Hour)},
		tokens:  map[string]auth.ServiceToken{},
	}
	service, _ := auth.NewServiceWithCipher(store, cipher)
	mux := http.NewServeMux()
	authAPI{service: service, publicOrigin: "https://pandbox.example"}.register(mux)
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"}
	send := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", "https://pandbox.example")
		request.AddCookie(cookie)
		result := httptest.NewRecorder()
		mux.ServeHTTP(result, request)
		return result
	}
	issue := `{"name":"integration","scopes":["sessions:read"]}`
	if result := send("POST", "/api/v1/service-tokens", issue); result.Code != 403 || !strings.Contains(result.Body.String(), "recent_auth_required") {
		t.Fatalf("stale factor: %d %s", result.Code, result.Body.String())
	}
	if result := send("POST", "/api/v1/auth/recheck", `{"recovery_code":"wrong"}`); result.Code != 401 {
		t.Fatalf("wrong factor: %d", result.Code)
	}
	result := send("POST", "/api/v1/auth/recheck", `{"recovery_code":"confirmation-code"}`)
	if result.Code != 200 {
		t.Fatalf("factor-only confirmation: %d %s", result.Code, result.Body.String())
	}
	for _, value := range result.Result().Cookies() {
		if value.Name == auth.SessionCookieName {
			cookie = value
		}
	}
	result = send("POST", "/api/v1/service-tokens", issue)
	if result.Code != 201 || len(store.tokens) != 1 {
		t.Fatalf("issue: %d %s", result.Code, result.Body.String())
	}
	var issued struct {
		Record auth.ServiceToken `json:"service_token"`
		Secret string            `json:"token"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	if issued.Secret == "" {
		t.Fatal("missing one-time secret")
	}
	if result := send("POST", "/api/v1/auth/mfa/recovery-codes", `{}`); result.Code != 403 || !strings.Contains(result.Body.String(), "recent_auth_required") {
		t.Fatalf("unrelated password freshness weakened: %d %s", result.Code, result.Body.String())
	}
	if result := send("POST", "/api/v1/auth/recheck", `{"recovery_code":"confirmation-code"}`); result.Code != 401 {
		t.Fatalf("replayed factor: %d", result.Code)
	}
	other := auth.ServiceToken{ID: "other", Name: "unrelated", Scopes: []string{"sessions:read"}}
	store.tokens[other.ID] = other
	if result := send("DELETE", "/api/v1/service-tokens/"+issued.Record.ID, ""); result.Code != 204 {
		t.Fatalf("revoke: %d %s", result.Code, result.Body.String())
	}
	if store.tokens[issued.Record.ID].RevokedAt == nil || store.tokens[other.ID].RevokedAt != nil {
		t.Fatal("revoke affected wrong token")
	}
	store.session.ExpiresAt = now.Add(-time.Second)
	if result := send("POST", "/api/v1/auth/recheck", `{"recovery_code":"confirmation-code"}`); result.Code != 401 || !strings.Contains(result.Body.String(), "unauthorized") {
		t.Fatalf("expired confirmation: %d %s", result.Code, result.Body.String())
	}
	if result := send("POST", "/api/v1/auth/fresh", `{"password":"does-not-matter"}`); result.Code != 401 || !strings.Contains(result.Body.String(), "unauthorized") {
		t.Fatalf("expired password confirmation: %d %s", result.Code, result.Body.String())
	}
	if result := send("POST", "/api/v1/service-tokens", issue); result.Code != 401 {
		t.Fatalf("expired session issued token: %d", result.Code)
	}
	if result := send("DELETE", "/api/v1/service-tokens/other", ""); result.Code != 401 {
		t.Fatalf("expired session revoked token: %d", result.Code)
	}
}
