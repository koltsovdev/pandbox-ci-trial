package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/pquerna/otp/totp"
)

func testPasswordHash(password string) string {
	return "test$" + hashPurpose("test-password", password)
}

func useTestPasswords(s *Service) {
	s.hashPassword = func(password string) (string, error) {
		if err := validatePassword(password); err != nil {
			return "", err
		}
		return testPasswordHash(password), nil
	}
	s.verifyPasswordHash = func(hash, password string) bool {
		return equalHash(hash, testPasswordHash(password))
	}
	s.dummyHash = sync.OnceValues(func() (string, error) {
		return s.hashPassword("test password stand-in")
	})
}

func TestBootstrapPasswordLoginResetAndServiceToken(t *testing.T) {
	repository := newMemoryRepository()
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceWithCipher(repository, cipher)
	if err != nil {
		t.Fatal(err)
	}
	useTestPasswords(service)
	now := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }

	setup, err := service.Bootstrap(context.Background(), "owner")
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if setup.Username != "owner" || setup.TemporaryPassword == "" || setup.Generation != 1 {
		t.Fatalf("setup result = %+v", setup)
	}
	if _, err := service.Bootstrap(context.Background(), "other"); !errors.Is(err, ErrAlreadyConfigured) {
		t.Fatalf("second Bootstrap error = %v", err)
	}

	limited, err := service.Login(context.Background(), "owner", setup.TemporaryPassword)
	if err != nil {
		t.Fatalf("bootstrap login: %v", err)
	}
	if limited.NextAction != NextSetPassword || limited.Token != "" {
		t.Fatalf("bootstrap login result = %+v", limited)
	}
	login, err := service.SetInitialPassword(context.Background(), limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	if err != nil {
		t.Fatalf("SetInitialPassword: %v", err)
	}
	if _, err := service.SetInitialPassword(context.Background(), limited.GrantToken, "another correct horse battery staple", "another correct horse battery staple"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("password setup grant reused: %v", err)
	}
	if _, err := service.Login(context.Background(), "owner", setup.TemporaryPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("temporary password reused: %v", err)
	}
	request := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	request.AddCookie(sessionCookie(login.Token))
	gotOwner, err := service.AuthenticateRequest(context.Background(), request)
	if err != nil || gotOwner.Username != "owner" {
		t.Fatalf("AuthenticateRequest = %+v, %v", gotOwner, err)
	}
	staleSession := repository.sessions[hashToken(login.Token)]

	if err := service.ResetPassword(context.Background(), "new correct horse battery staple"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if _, err := service.AuthenticateRequest(context.Background(), request); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("old session survived password reset: %v", err)
	}
	// Model the worst reset race: a login verified the old password before the
	// atomic version bump and persisted its stale session after bulk cleanup.
	repository.sessions[staleSession.TokenHash] = staleSession
	if _, err := service.AuthenticateRequest(context.Background(), request); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("concurrently-created stale session survived password reset: %v", err)
	}
	if _, err := service.Login(context.Background(), "owner", "correct horse battery staple"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("old password login error = %v", err)
	}
	if _, err := service.Login(context.Background(), "owner", "new correct horse battery staple"); err != nil {
		t.Fatalf("new password login: %v", err)
	}

	record, raw, err := service.CreateServiceToken(context.Background(), "automation", []string{"sessions:write", "repositories:read", "sessions:write"})
	if err != nil {
		t.Fatalf("CreateServiceToken: %v", err)
	}
	if len(record.Scopes) != 2 || raw == "" || record.TokenHash == raw {
		t.Fatalf("unsafe service token result: %+v", record)
	}
	if _, err := service.AuthenticateService(context.Background(), raw, "sessions:write"); err != nil {
		t.Fatalf("AuthenticateService: %v", err)
	}
	if err := service.RevokeServiceToken(context.Background(), record.ID); err != nil {
		t.Fatal(err)
	}
}

func TestMFAEnrollmentLoginReplayAndRecoveryCode(t *testing.T) {
	repository := newMemoryRepository()
	cipher, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewServiceWithCipher(repository, cipher)
	useTestPasswords(service)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	bootstrap, _ := service.Bootstrap(context.Background(), "alice")
	limited, _ := service.Login(context.Background(), "alice", bootstrap.TemporaryPassword)
	login, err := service.SetInitialPassword(context.Background(), limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(sessionCookie(login.Token))
	principal, err := service.AuthenticatePrincipal(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := service.BeginMFASetup(context.Background(), principal)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := totp.GenerateCode(setup.ManualKey, now)
	activation, err := service.ConfirmMFASetup(context.Background(), principal, code)
	if err != nil {
		t.Fatal(err)
	}
	if len(activation.RecoveryCodes) != 10 || activation.Token == "" {
		t.Fatalf("activation = %+v", activation)
	}
	if activation.Owner.MFA == nil || !activation.Owner.MFA.EnabledAt.Equal(now) || !activation.Owner.MFA.RecoveryCodesGeneratedAt.Equal(now) || activation.Owner.MFA.LastUsedAt != nil {
		t.Fatalf("activation metadata = %+v", activation.Owner.MFA)
	}
	encoded, err := json.Marshal(activation.Owner)
	if err != nil {
		t.Fatal(err)
	}
	response := string(encoded)
	if !strings.Contains(response, `"mfa":{"type":"totp","enabled_at":"2026-09-11T12:00:00Z","recovery_codes_remaining":10`) || strings.Contains(response, "ciphertext") || strings.Contains(response, "recovery_hashes") || strings.Contains(response, "last_accepted_step") {
		t.Fatalf("unsafe or incomplete owner response: %s", response)
	}
	request = httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(sessionCookie(activation.Token))
	activePrincipal, err := service.AuthenticatePrincipal(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	reconfiguration, err := service.BeginMFASetup(context.Background(), activePrincipal)
	if err != nil {
		t.Fatalf("BeginMFASetup reconfiguration: %v", err)
	}
	if reconfiguration.ManualKey == setup.ManualKey {
		t.Fatal("reconfiguration reused the active TOTP secret")
	}
	current, _ := repository.OwnerByID(context.Background(), activation.Owner.ID)
	if current.MFA == nil || current.MFA.Generation != 1 || current.PendingMFA == nil || current.PendingMFA.Generation != 2 {
		t.Fatalf("reconfiguration did not preserve the active factor: %+v", current)
	}
	challenge, err := service.Login(context.Background(), "alice", "correct horse battery staple")
	if err != nil || challenge.NextAction != NextVerifyMFA {
		t.Fatalf("challenge = %+v err=%v", challenge, err)
	}
	now = now.Add(30 * time.Second)
	code, _ = totp.GenerateCode(setup.ManualKey, now)
	if _, err := service.CompleteLoginMFA(context.Background(), challenge.GrantToken, code); err != nil {
		t.Fatal(err)
	}
	current, _ = repository.OwnerByID(context.Background(), activation.Owner.ID)
	if current.MFA.LastUsedAt == nil || !current.MFA.LastUsedAt.Equal(now) || len(current.MFA.RecoveryHashes) != 10 {
		t.Fatalf("TOTP use metadata = %+v", current.MFA)
	}
	if _, err := service.CompleteLoginMFA(context.Background(), challenge.GrantToken, code); !errors.Is(err, ErrLoginChallengeExpired) {
		t.Fatalf("replayed challenge = %v", err)
	}
	challenge, _ = service.Login(context.Background(), "alice", "correct horse battery staple")
	recoveryLogin, err := service.CompleteLoginMFA(context.Background(), challenge.GrantToken, activation.RecoveryCodes[0])
	if err != nil {
		t.Fatal(err)
	}
	current, _ = repository.OwnerByID(context.Background(), activation.Owner.ID)
	if len(current.MFA.RecoveryHashes) != 9 || current.MFA.LastUsedAt == nil || !current.MFA.LastUsedAt.Equal(now) {
		t.Fatalf("recovery use metadata = %+v", current.MFA)
	}
	now = now.Add(time.Minute)
	request = httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(sessionCookie(recoveryLogin.Token))
	recoveryPrincipal, err := service.AuthenticatePrincipal(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	regenerated, err := service.RegenerateRecoveryCodes(context.Background(), recoveryPrincipal)
	if err != nil {
		t.Fatal(err)
	}
	if len(regenerated.RecoveryCodes) != 10 || regenerated.Owner.MFA == nil || len(regenerated.Owner.MFA.RecoveryHashes) != 10 || !regenerated.Owner.MFA.RecoveryCodesGeneratedAt.Equal(now) {
		t.Fatalf("regenerated recovery metadata = %+v", regenerated)
	}
	if _, err := service.CompleteLoginMFA(context.Background(), challenge.GrantToken, activation.RecoveryCodes[1]); !errors.Is(err, ErrLoginChallengeExpired) {
		t.Fatalf("login challenge reused with another valid factor = %v", err)
	}
	challenge, _ = service.Login(context.Background(), "alice", "correct horse battery staple")
	if _, err := service.CompleteLoginMFA(context.Background(), challenge.GrantToken, activation.RecoveryCodes[0]); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replayed recovery code = %v", err)
	}
}

func TestMFARecheckRotatesTokenWithoutExtendingAbsoluteLifetime(t *testing.T) {
	repository := newMemoryRepository()
	cipher, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewServiceWithCipher(repository, cipher)
	useTestPasswords(service)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	bootstrap, _ := service.Bootstrap(context.Background(), "alice")
	limited, _ := service.Login(context.Background(), "alice", bootstrap.TemporaryPassword)
	login, _ := service.SetInitialPassword(context.Background(), limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(sessionCookie(login.Token))
	principal, _ := service.AuthenticatePrincipal(context.Background(), request)
	setup, _ := service.BeginMFASetup(context.Background(), principal)
	code, _ := totp.GenerateCode(setup.ManualKey, now)
	activation, err := service.ConfirmMFASetup(context.Background(), principal, code)
	if err != nil {
		t.Fatal(err)
	}
	originalExpiry := activation.Expires
	now = now.Add(MFARecheckTTL + time.Second)
	request = httptest.NewRequest(http.MethodPost, "/", nil)
	request.AddCookie(sessionCookie(activation.Token))
	code, _ = totp.GenerateCode(setup.ManualKey, now)
	rechecked, err := service.Recheck(context.Background(), request, code)
	if err != nil {
		t.Fatal(err)
	}
	if !rechecked.Expires.Equal(originalExpiry) {
		t.Fatalf("recheck extended absolute expiry from %s to %s", originalExpiry, rechecked.Expires)
	}
}

func TestPasswordValidation(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatal("unexpected password hash parameters")
	}
	if VerifyPassword(testPasswordHash("correct horse battery staple"), "correct horse battery staple") {
		t.Fatal("production verifier accepted a test hash")
	}
	if !VerifyPassword(hash, "correct horse battery staple") || VerifyPassword(hash, "wrong password") {
		t.Fatal("password verification mismatch")
	}
	if _, err := HashPassword("too short"); err == nil {
		t.Fatal("short password accepted")
	}
}

func TestExpiredBootstrapCanOnlyUseReissuedCredential(t *testing.T) {
	repository := newMemoryRepository()
	service, _ := NewService(repository)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return now }
	first, err := service.Bootstrap(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(BootstrapTTL)
	if _, err := service.Login(context.Background(), "owner", first.TemporaryPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expired bootstrap login = %v", err)
	}
	second, err := service.ReissueBootstrap(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Generation != first.Generation+1 {
		t.Fatalf("reissued bootstrap generation = %d, want %d", second.Generation, first.Generation+1)
	}
	if _, err := service.Login(context.Background(), "owner", first.TemporaryPassword); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("superseded bootstrap login = %v", err)
	}
	if result, err := service.Login(context.Background(), "owner", second.TemporaryPassword); err != nil || result.NextAction != NextSetPassword {
		t.Fatalf("reissued bootstrap result=%+v err=%v", result, err)
	}
}

func TestPasswordFailureBudgetIsDurableAcrossServices(t *testing.T) {
	repository := newMemoryRepository()
	first, _ := NewService(repository)
	second, _ := NewService(repository)
	useTestPasswords(first)
	useTestPasswords(second)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	first.now = func() time.Time { return now }
	second.now = func() time.Time { return now }
	bootstrap, _ := first.Bootstrap(context.Background(), "owner")
	limited, _ := first.Login(context.Background(), "owner", bootstrap.TemporaryPassword)
	if _, err := first.SetInitialPassword(context.Background(), limited.GrantToken, "correct horse battery staple", "correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < factorFailureLimit; attempt++ {
		if _, err := first.Login(context.Background(), "owner", "wrong password"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("attempt %d = %v", attempt, err)
		}
	}
	if _, err := second.Login(context.Background(), "owner", "correct horse battery staple"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("separate service bypassed durable budget: %v", err)
	}
	now = now.Add(factorFailureWindow + time.Second)
	if _, err := second.Login(context.Background(), "owner", "correct horse battery staple"); err != nil {
		t.Fatalf("expired failure window: %v", err)
	}
}

func TestAuditEventsContainMetadataOnly(t *testing.T) {
	repository := newMemoryRepository()
	service, _ := NewService(repository)
	useTestPasswords(service)
	var events []AuditEvent
	service.SetAuditRecorder(func(event AuditEvent) { events = append(events, event) })
	bootstrap, _ := service.Bootstrap(context.Background(), "audit-owner")
	_, _ = service.Login(context.Background(), "audit-owner", "intentionally wrong password")
	limited, _ := service.Login(context.Background(), "audit-owner", bootstrap.TemporaryPassword)
	_, _ = service.SetInitialPassword(context.Background(), limited.GrantToken, "correct horse battery staple", "correct horse battery staple")
	encoded := fmt.Sprintf("%+v", events)
	for _, secret := range []string{bootstrap.TemporaryPassword, limited.GrantToken, "correct horse battery staple"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("audit leaked authentication secret: %s", encoded)
		}
	}
	if !strings.Contains(encoded, "owner_bootstrapped") || !strings.Contains(encoded, "invalid_password") || !strings.Contains(encoded, "password_activated") {
		t.Fatalf("missing audit lifecycle events: %s", encoded)
	}
}

func TestSessionVersionDistinguishesStorageFailureFromInvalidSession(t *testing.T) {
	repository := newMemoryRepository()
	repository.owner = &Owner{ID: OwnerID, SetupState: SetupActive, SessionVersion: 7}
	service, err := NewService(repository)
	if err != nil {
		t.Fatal(err)
	}
	storageErr := errors.New("temporary storage failure")
	repository.ownerReadErr = storageErr
	if _, err := service.SessionVersion(context.Background(), OwnerID); !errors.Is(err, storageErr) || errors.Is(err, ErrInvalidSession) {
		t.Fatalf("storage error was not preserved: %v", err)
	}
	repository.ownerReadErr = nil
	repository.owner.SetupState = SetupPasswordRequired
	if _, err := service.SessionVersion(context.Background(), OwnerID); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("inactive owner error=%v, want ErrInvalidSession", err)
	}
}

func sessionCookie(token string) *http.Cookie {
	return &http.Cookie{Name: SessionCookieName, Value: token}
}

type memoryRepository struct {
	mu           sync.Mutex
	owner        *Owner
	ownerReadErr error
	sessions     map[string]WebSession
	tokens       map[string]ServiceToken
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{sessions: map[string]WebSession{}, tokens: map[string]ServiceToken{}}
}
func (m *memoryRepository) OwnerCount(context.Context) (int64, error) {
	if m.owner == nil {
		return 0, nil
	}
	return 1, nil
}
func (m *memoryRepository) CreateOwner(_ context.Context, owner Owner) error {
	if m.owner != nil {
		return ErrAlreadyConfigured
	}
	m.owner = &owner
	return nil
}
func (m *memoryRepository) OwnerByUsername(_ context.Context, username string) (Owner, error) {
	if m.owner == nil || m.owner.Username != username {
		return Owner{}, errors.New("not found")
	}
	return *m.owner, nil
}
func (m *memoryRepository) OwnerByID(_ context.Context, id string) (Owner, error) {
	if m.ownerReadErr != nil {
		return Owner{}, m.ownerReadErr
	}
	if m.owner == nil || m.owner.ID != id {
		return Owner{}, errors.New("not found")
	}
	return *m.owner, nil
}
func (m *memoryRepository) ResetOwnerPassword(_ context.Context, id, hash string, now time.Time) error {
	if m.owner == nil || m.owner.ID != id {
		return errors.New("not found")
	}
	m.owner.PasswordHash = hash
	m.owner.SetupState = SetupActive
	m.owner.SessionVersion++
	m.owner.Revision++
	m.owner.UpdatedAt = now
	return nil
}
func (m *memoryRepository) CreateWebSession(_ context.Context, session WebSession) error {
	m.sessions[session.TokenHash] = session
	return nil
}
func (m *memoryRepository) WebSessionByTokenHash(_ context.Context, hash string, now time.Time) (WebSession, error) {
	session, ok := m.sessions[hash]
	if !ok || !session.ExpiresAt.After(now) {
		return WebSession{}, errors.New("not found")
	}
	return session, nil
}
func (m *memoryRepository) DeleteWebSession(_ context.Context, hash string) error {
	delete(m.sessions, hash)
	return nil
}
func (m *memoryRepository) DeleteWebSessionsForOwner(_ context.Context, ownerID string) error {
	for hash, session := range m.sessions {
		if session.OwnerID == ownerID {
			delete(m.sessions, hash)
		}
	}
	return nil
}
func (m *memoryRepository) CreateServiceToken(_ context.Context, token ServiceToken) error {
	m.tokens[token.TokenHash] = token
	return nil
}
func (m *memoryRepository) ServiceTokenByHash(_ context.Context, hash string) (ServiceToken, error) {
	token, ok := m.tokens[hash]
	if !ok {
		return ServiceToken{}, errors.New("not found")
	}
	return token, nil
}
func (m *memoryRepository) TouchServiceToken(_ context.Context, id string, now time.Time) error {
	for hash, token := range m.tokens {
		if token.ID == id {
			token.LastUsedAt = &now
			m.tokens[hash] = token
			return nil
		}
	}
	return errors.New("not found")
}
func (m *memoryRepository) ListServiceTokens(context.Context) ([]ServiceToken, error) {
	result := make([]ServiceToken, 0, len(m.tokens))
	for _, token := range m.tokens {
		result = append(result, token)
	}
	return result, nil
}
func (m *memoryRepository) RevokeServiceToken(_ context.Context, id string, now time.Time) error {
	for hash, token := range m.tokens {
		if token.ID == id {
			token.RevokedAt = &now
			m.tokens[hash] = token
			return nil
		}
	}
	return fmt.Errorf("not found")
}

func (m *memoryRepository) ReplaceOwnerCAS(_ context.Context, expected int64, owner Owner) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner == nil || m.owner.Revision != expected {
		return ErrConflict
	}
	copy := owner
	if owner.MFA != nil {
		factor := *owner.MFA
		factor.RecoveryHashes = append([]string(nil), owner.MFA.RecoveryHashes...)
		copy.MFA = &factor
	}
	m.owner = &copy
	return nil
}

func (m *memoryRepository) RotateWebSession(_ context.Context, oldTokenHash string, session WebSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.sessions[oldTokenHash]; !ok {
		return ErrInvalidSession
	}
	delete(m.sessions, oldTokenHash)
	m.sessions[session.TokenHash] = session
	return nil
}
