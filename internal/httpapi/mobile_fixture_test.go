package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/pquerna/otp/totp"
)

// mobileAuthStore is an in-memory auth store with durable owner CAS and
// mobile devices. Every owner read returns its own copy, as decoding does.
type mobileAuthStore struct {
	mu               sync.Mutex
	owner            *auth.Owner
	sessions         map[string]auth.WebSession
	tokens           map[string]auth.ServiceToken
	devices          map[string]auth.MobileDevice
	deviceReadErr    error
	ownerWriteErr    error
	tokenErr         error  // of every read and write of service tokens
	beforeOwnerWrite func() // runs once, outside the lock, before an owner write
	// stallDeviceReads makes a device read wait for its context to end, as
	// a store that does not answer.
	stallDeviceReads bool
	onTouch          func(context.Context) // runs once, outside the lock, before a touch
}

func newMobileAuthStore() *mobileAuthStore {
	return &mobileAuthStore{sessions: map[string]auth.WebSession{}, tokens: map[string]auth.ServiceToken{}, devices: map[string]auth.MobileDevice{}}
}

func copyOwner(owner auth.Owner) auth.Owner {
	if owner.MFA != nil {
		factor := *owner.MFA
		factor.RecoveryHashes = append([]string(nil), owner.MFA.RecoveryHashes...)
		owner.MFA = &factor
	}
	owner.PasswordFailures = append([]time.Time(nil), owner.PasswordFailures...)
	owner.FactorFailures = append([]time.Time(nil), owner.FactorFailures...)
	return owner
}

func (s *mobileAuthStore) OwnerCount(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner == nil {
		return 0, nil
	}
	return 1, nil
}
func (s *mobileAuthStore) CreateOwner(_ context.Context, owner auth.Owner) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner != nil {
		return auth.ErrAlreadyConfigured
	}
	stored := copyOwner(owner)
	s.owner = &stored
	return nil
}
func (s *mobileAuthStore) ownerWhere(match func(auth.Owner) bool) (auth.Owner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner == nil || !match(*s.owner) {
		return auth.Owner{}, auth.ErrNotFound
	}
	return copyOwner(*s.owner), nil
}
func (s *mobileAuthStore) OwnerByUsername(_ context.Context, name string) (auth.Owner, error) {
	return s.ownerWhere(func(o auth.Owner) bool { return o.Username == name })
}
func (s *mobileAuthStore) OwnerByID(_ context.Context, id string) (auth.Owner, error) {
	return s.ownerWhere(func(o auth.Owner) bool { return o.ID == id })
}
func (s *mobileAuthStore) ResetOwnerPassword(_ context.Context, id, hash string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owner.PasswordHash, s.owner.SetupState, s.owner.UpdatedAt = hash, auth.SetupActive, now
	s.owner.SessionVersion++
	s.owner.Revision++
	return nil
}
func (s *mobileAuthStore) ReplaceOwnerCAS(_ context.Context, expected int64, owner auth.Owner) error {
	if hook := s.beforeOwnerWrite; hook != nil {
		s.beforeOwnerWrite = nil
		hook()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ownerWriteErr != nil {
		return s.ownerWriteErr
	}
	if s.owner == nil || s.owner.Revision != expected {
		return auth.ErrConflict
	}
	stored := copyOwner(owner)
	s.owner = &stored
	return nil
}
func (s *mobileAuthStore) CreateWebSession(_ context.Context, session auth.WebSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[session.TokenHash] = session
	return nil
}
func (s *mobileAuthStore) WebSessionByTokenHash(_ context.Context, hash string, now time.Time) (auth.WebSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[hash]
	if !ok || !session.ExpiresAt.After(now) {
		return auth.WebSession{}, auth.ErrInvalidSession
	}
	return session, nil
}
func (s *mobileAuthStore) RotateWebSession(_ context.Context, old string, session auth.WebSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[old]; !ok {
		return auth.ErrInvalidSession
	}
	delete(s.sessions, old)
	s.sessions[session.TokenHash] = session
	return nil
}
func (s *mobileAuthStore) DeleteWebSession(_ context.Context, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, hash)
	return nil
}
func (s *mobileAuthStore) DeleteWebSessionsForOwner(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions = map[string]auth.WebSession{}
	return nil
}
func (s *mobileAuthStore) CreateServiceToken(_ context.Context, token auth.ServiceToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokenErr != nil {
		return s.tokenErr
	}
	s.tokens[token.TokenHash] = token
	return nil
}
func (s *mobileAuthStore) ServiceTokenByHash(_ context.Context, hash string) (auth.ServiceToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.tokens[hash]
	if !ok {
		return auth.ServiceToken{}, errors.New("not found")
	}
	return token, nil
}
func (s *mobileAuthStore) TouchServiceToken(context.Context, string, time.Time) error { return nil }
func (s *mobileAuthStore) ListServiceTokens(context.Context) ([]auth.ServiceToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.SortedFunc(maps.Values(s.tokens), func(a, b auth.ServiceToken) int { return strings.Compare(a.Name, b.Name) }), s.tokenErr
}
func (s *mobileAuthStore) RevokeServiceToken(_ context.Context, id string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokenErr != nil {
		return s.tokenErr
	}
	for hash, token := range s.tokens {
		if token.ID == id && token.RevokedAt == nil {
			token.RevokedAt = &now
			s.tokens[hash] = token
		}
	}
	return nil
}
func (s *mobileAuthStore) CreateMobileDevice(_ context.Context, device auth.MobileDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.devices[device.ID] = device
	return nil
}
func (s *mobileAuthStore) MobileDeviceByID(ctx context.Context, id string) (auth.MobileDevice, error) {
	s.mu.Lock()
	if s.stallDeviceReads {
		s.mu.Unlock()
		<-ctx.Done()
		return auth.MobileDevice{}, ctx.Err()
	}
	defer s.mu.Unlock()
	if s.deviceReadErr != nil {
		return auth.MobileDevice{}, s.deviceReadErr
	}
	device, ok := s.devices[id]
	if !ok {
		return auth.MobileDevice{}, auth.ErrNotFound
	}
	return device, nil
}
func (s *mobileAuthStore) MobileDevicesForOwner(_ context.Context, ownerID string, now time.Time) ([]auth.MobileDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []auth.MobileDevice
	for _, device := range s.devices {
		if device.OwnerID == ownerID && device.RevokedAt == nil && device.ExpiresAt.After(now) {
			result = append(result, device)
		}
	}
	return result, nil
}
func (s *mobileAuthStore) RevokeMobileDevice(_ context.Context, ownerID, id string, at time.Time, reason auth.MobileRevocation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	device, ok := s.devices[id]
	if ok && device.OwnerID == ownerID && device.RevokedAt == nil {
		device.RevokedAt, device.RevokedReason = &at, reason
		s.devices[id] = device
	}
	return nil
}
func (s *mobileAuthStore) TouchMobileDevice(ctx context.Context, id string, now, staleBefore time.Time) error {
	s.mu.Lock()
	hook := s.onTouch
	s.onTouch = nil
	s.mu.Unlock()
	if hook != nil {
		hook(ctx)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	device, ok := s.devices[id]
	if ok && device.RevokedAt == nil && (device.LastUsedAt == nil || device.LastUsedAt.Before(staleBefore)) {
		device.LastUsedAt = &now
		s.devices[id] = device
	}
	return nil
}

const (
	mobileHTTPPassword = "correct horse battery staple"
	mobileHTTPOrigin   = "https://pandbox.example"
)

type mobileHTTPFixture struct {
	t        *testing.T
	store    *mobileAuthStore
	service  *auth.Service
	handler  http.Handler
	registry *routeRegistry
	totpKey  string
	recovery []string
	browser  string // browser session cookie value
	used     int    // recovery codes spent
}

// Only the immutable password hash is shared. Each fixture owns its store,
// browser session and MFA credentials, even when a test changes the password.
var mobileHTTPPasswordHash = sync.OnceValues(func() (string, error) {
	return auth.HashPassword(mobileHTTPPassword)
})

func newMobileHTTPFixture(t *testing.T, withMFA bool, configure func(*HandlerConfig)) *mobileHTTPFixture {
	t.Helper()
	store := newMobileAuthStore()
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewServiceWithCipher(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	hash, err := mobileHTTPPasswordHash()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	store.owner = &auth.Owner{
		ID: auth.OwnerID, Username: "owner", SetupState: auth.SetupActive, PasswordHash: hash,
		SessionVersion: 2, Revision: 3, BootstrapGeneration: 1, CreatedAt: now, UpdatedAt: now,
	}
	f := &mobileHTTPFixture{t: t, store: store, service: service, browser: rand.Text()}
	sessionHash := tokenTestHash("web-session", f.browser)
	store.sessions[sessionHash] = auth.WebSession{
		ID: "browser", OwnerID: auth.OwnerID, TokenHash: sessionHash, SessionVersion: store.owner.SessionVersion,
		CreatedAt: now, FullLoginAt: now, PasswordVerifiedAt: now, ExpiresAt: now.Add(auth.PasswordSessionTTL),
	}
	if withMFA {
		principal := f.browserPrincipal()
		setup, err := service.BeginMFASetup(ctx, principal)
		if err != nil {
			t.Fatal(err)
		}
		code, _ := totp.GenerateCode(setup.ManualKey, time.Now())
		activation, err := service.ConfirmMFASetup(ctx, principal, code)
		if err != nil {
			t.Fatal(err)
		}
		f.totpKey, f.recovery, f.browser = setup.ManualKey, activation.RecoveryCodes, activation.Token
	}
	cfg := minimalHandlerConfig(t, service)
	if configure != nil {
		configure(&cfg)
	}
	f.handler, f.registry, err = newRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *mobileHTTPFixture) browserPrincipal() auth.Principal {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: f.browser})
	principal, err := f.service.AuthenticatePrincipal(context.Background(), request)
	if err != nil {
		f.t.Fatal(err)
	}
	return principal
}

// nextRecovery returns an unused recovery code.
func (f *mobileHTTPFixture) nextRecovery() string {
	f.t.Helper()
	if f.used == len(f.recovery) {
		f.t.Fatal("fixture ran out of recovery codes")
	}
	f.used++
	return f.recovery[f.used-1]
}

func (f *mobileHTTPFixture) serve(request *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)
	return recorder
}

func jsonRequest(method, target string, body any) *http.Request {
	encoded, _ := json.Marshal(body)
	request := httptest.NewRequest(method, target, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	return request
}

func (f *mobileHTTPFixture) loginBody(recovery string) map[string]string {
	return map[string]string{"username": "owner", "password": mobileHTTPPassword, "recovery_code": recovery, "device_name": "Owner's iPhone", "device_platform": "ios"}
}

// signIn seeds a device for tests of authenticated routes. The service
// still parses and verifies its bearer on every request.
func (f *mobileHTTPFixture) signIn() string {
	f.t.Helper()
	var idBytes [16]byte
	var secretBytes [32]byte
	rand.Read(idBytes[:])
	rand.Read(secretBytes[:])
	id := hex.EncodeToString(idBytes[:])
	secret := base64.RawURLEncoding.EncodeToString(secretBytes[:])
	now := time.Now().UTC().Truncate(time.Millisecond)

	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	owner := f.store.owner
	if owner.MobileDeviceEpoch == "" {
		var epoch [16]byte
		rand.Read(epoch[:])
		owner.MobileDeviceEpoch = hex.EncodeToString(epoch[:])
	}
	f.store.devices[id] = auth.MobileDevice{
		ID: id, OwnerID: owner.ID, Name: "Owner's iPhone", Platform: auth.MobilePlatformIOS,
		TokenHash: tokenTestHash("mobile-device", id+":"+secret), SessionVersion: owner.SessionVersion,
		FactorGeneration: owner.MFA.Generation, DeviceEpoch: owner.MobileDeviceEpoch, FactorKind: auth.MobileFactorRecovery,
		CreatedAt: now, ExpiresAt: now.Add(auth.MobileDeviceTTL),
	}
	return auth.MobileTokenPrefix + id + "." + secret
}

func TestMobileFixtureMatchesHTTPLogin(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	seeded := f.signIn()
	result := f.serve(jsonRequest(http.MethodPost, mobileLoginPath, f.loginBody(f.nextRecovery())))
	if result.Code != http.StatusOK {
		t.Fatalf("sign-in = %d %s", result.Code, result.Body.String())
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil || body.Token == "" {
		t.Fatalf("sign-in body %s: %v", result.Body.String(), err)
	}
	device := func(token string) auth.MobileDevice {
		t.Helper()
		principal, err := f.service.AuthenticateMobile(t.Context(), token)
		if err != nil {
			t.Fatal(err)
		}
		return *principal.Device
	}
	got, want := device(seeded), device(body.Token)
	// Each issuance has its own credentials and start time. Compare the
	// entire record with those differences removed, including its lifetime.
	if got.ID == want.ID || got.TokenHash == want.TokenHash || got.CreatedAt != got.CreatedAt.Truncate(time.Millisecond) {
		t.Fatal("expected distinct credentials and millisecond precision")
	}
	got.ID, got.TokenHash = want.ID, want.TokenHash
	got.ExpiresAt = want.CreatedAt.Add(got.ExpiresAt.Sub(got.CreatedAt))
	got.CreatedAt = want.CreatedAt
	if got != want {
		t.Fatalf("seeded device = %+v, HTTP login device = %+v", got, want)
	}
}

func withBearer(request *http.Request, token string) *http.Request {
	request.Header.Set("Authorization", "Bearer "+token)
	return request
}

func withBrowser(request *http.Request, cookie string, origin bool) *http.Request {
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: cookie})
	if origin {
		request.Header.Set("Origin", mobileHTTPOrigin)
	}
	return request
}

func wantError(t *testing.T, result *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body struct {
		Error struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal(result.Body.Bytes(), &body)
	if result.Code != status || body.Error.Code != code {
		t.Fatalf("response = %d %s, want %d %s", result.Code, result.Body.String(), status, code)
	}
}

func wantMobile401(t *testing.T, result *httptest.ResponseRecorder, reason string) {
	t.Helper()
	wantError(t, result, http.StatusUnauthorized, "unauthorized")
	if got := result.Header().Get("WWW-Authenticate"); got != `Bearer error="invalid_token"` {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	var body struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	_ = json.Unmarshal(result.Body.Bytes(), &body)
	if body.Error.Reason != reason {
		t.Fatalf("reason = %q, want %q (%s)", body.Error.Reason, reason, result.Body.String())
	}
}
