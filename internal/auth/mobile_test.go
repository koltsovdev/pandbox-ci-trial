package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/pquerna/otp/totp"
)

const mobileTestPassword = "correct horse battery staple"

// mobileRepository adds device storage and fault hooks to memoryRepository.
type mobileRepository struct {
	*memoryRepository
	devices       map[string]MobileDevice
	writes        int
	casCalls      int
	touches       int
	beforeCAS     func() error
	beforeCreate  func()
	createErr     error
	deviceReadErr error
	usernameErr   error
	onOwnerRead   func()
}

// cloneOwner gives every read its own MFA state, as decoding a stored
// document does; memoryRepository shares the pointer between reads.
func cloneOwner(owner Owner) Owner {
	if owner.MFA != nil {
		factor := *owner.MFA
		factor.RecoveryHashes = append([]string(nil), owner.MFA.RecoveryHashes...)
		owner.MFA = &factor
	}
	owner.PasswordFailures = append([]time.Time(nil), owner.PasswordFailures...)
	owner.FactorFailures = append([]time.Time(nil), owner.FactorFailures...)
	return owner
}

func (m *mobileRepository) OwnerByUsername(ctx context.Context, username string) (Owner, error) {
	if m.usernameErr != nil {
		return Owner{}, m.usernameErr
	}
	owner, err := m.memoryRepository.OwnerByUsername(ctx, username)
	if err != nil {
		return Owner{}, fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return cloneOwner(owner), nil
}

func (m *mobileRepository) OwnerByID(ctx context.Context, id string) (Owner, error) {
	if hook := m.onOwnerRead; hook != nil {
		m.onOwnerRead = nil
		hook()
	}
	owner, err := m.memoryRepository.OwnerByID(ctx, id)
	if err != nil && m.ownerReadErr == nil {
		return Owner{}, fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return cloneOwner(owner), err
}

func (m *mobileRepository) ReplaceOwnerCAS(ctx context.Context, expected int64, owner Owner) error {
	m.casCalls++
	m.writes++
	if hook := m.beforeCAS; hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	return m.memoryRepository.ReplaceOwnerCAS(ctx, expected, owner)
}

func (m *mobileRepository) CreateMobileDevice(_ context.Context, device MobileDevice) error {
	m.writes++
	if hook := m.beforeCreate; hook != nil {
		m.beforeCreate = nil
		hook()
	}
	if m.createErr != nil {
		return m.createErr
	}
	m.devices[device.ID] = device
	return nil
}

func (m *mobileRepository) MobileDeviceByID(_ context.Context, id string) (MobileDevice, error) {
	if m.deviceReadErr != nil {
		return MobileDevice{}, m.deviceReadErr
	}
	device, ok := m.devices[id]
	if !ok {
		return MobileDevice{}, ErrNotFound
	}
	return device, nil
}

func (m *mobileRepository) MobileDevicesForOwner(_ context.Context, ownerID string, now time.Time) ([]MobileDevice, error) {
	var result []MobileDevice
	for _, device := range m.devices {
		if device.OwnerID == ownerID && device.RevokedAt == nil && device.ExpiresAt.After(now) {
			result = append(result, device)
		}
	}
	return result, nil
}

func (m *mobileRepository) RevokeMobileDevice(_ context.Context, ownerID, id string, at time.Time, reason MobileRevocation) error {
	m.writes++
	device, ok := m.devices[id]
	if !ok || device.OwnerID != ownerID || device.RevokedAt != nil {
		return nil
	}
	device.RevokedAt, device.RevokedReason = &at, reason
	m.devices[id] = device
	return nil
}

func (m *mobileRepository) TouchMobileDevice(_ context.Context, id string, now, staleBefore time.Time) error {
	m.writes++
	m.touches++
	device, ok := m.devices[id]
	if !ok || device.RevokedAt != nil || !device.ExpiresAt.After(now) || (device.LastUsedAt != nil && !device.LastUsedAt.Before(staleBefore)) {
		return nil
	}
	device.LastUsedAt = &now
	m.devices[id] = device
	return nil
}

// plainRepository hides the durable and device interfaces, like the
// offline reset-password command's store would without them.
type plainRepository struct{ Repository }

type mobileFixture struct {
	t             *testing.T
	ctx           context.Context
	repo          *mobileRepository
	service       *Service
	now           time.Time
	totpSecret    string
	recovery      []string
	browser       *http.Request
	verifications int
	events        []AuditEvent
}

func newMobileFixture(t *testing.T, withMFA bool) *mobileFixture {
	t.Helper()
	return mobileFixtureWithPasswords(t, withMFA, useTestPasswords)
}

func mobileFixtureWithPasswords(t *testing.T, withMFA bool, configure func(*Service)) *mobileFixture {
	t.Helper()
	repo := &mobileRepository{memoryRepository: newMemoryRepository(), devices: map[string]MobileDevice{}}
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewServiceWithCipher(repo, cipher)
	if err != nil {
		t.Fatal(err)
	}
	if configure != nil {
		configure(service)
	}
	f := &mobileFixture{t: t, ctx: context.Background(), repo: repo, service: service, now: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)}
	service.now = func() time.Time { return f.now }
	verify := service.verifyPasswordHash
	service.verifyPasswordHash = func(hash, password string) bool {
		f.verifications++
		return verify(hash, password)
	}
	service.SetAuditRecorder(func(event AuditEvent) { f.events = append(f.events, event) })
	bootstrap, err := service.Bootstrap(f.ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	limited, err := service.Login(f.ctx, "owner", bootstrap.TemporaryPassword)
	if err != nil {
		t.Fatal(err)
	}
	login, err := service.SetInitialPassword(f.ctx, limited.GrantToken, mobileTestPassword, mobileTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	f.setBrowser(login.Token)
	if withMFA {
		setup, err := service.BeginMFASetup(f.ctx, f.principal())
		if err != nil {
			t.Fatal(err)
		}
		code, _ := totp.GenerateCode(setup.ManualKey, f.now)
		activation, err := service.ConfirmMFASetup(f.ctx, f.principal(), code)
		if err != nil {
			t.Fatal(err)
		}
		f.totpSecret, f.recovery = setup.ManualKey, activation.RecoveryCodes
		f.setBrowser(activation.Token)
	}
	f.verifications, f.events, f.repo.writes, f.repo.casCalls = 0, nil, 0, 0
	return f
}

func (f *mobileFixture) setBrowser(token string) {
	f.browser = httptest.NewRequest(http.MethodGet, "/", nil)
	f.browser.AddCookie(sessionCookie(token))
}

func (f *mobileFixture) principal() Principal {
	f.t.Helper()
	principal, err := f.service.AuthenticatePrincipal(f.ctx, f.browser)
	if err != nil {
		f.t.Fatalf("browser principal: %v", err)
	}
	return principal
}

// freshCode moves to the next TOTP step and returns its code.
func (f *mobileFixture) freshCode() string {
	f.now = f.now.Add(30 * time.Second)
	code, err := totp.GenerateCode(f.totpSecret, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return code
}

func (f *mobileFixture) input(code string) MobileLoginInput {
	return MobileLoginInput{Username: "owner", Password: mobileTestPassword, Code: code, DeviceName: "Owner's iPhone", Platform: MobilePlatformIOS}
}

func (f *mobileFixture) signIn() MobileLoginResult {
	f.t.Helper()
	result, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode()))
	if err != nil {
		f.t.Fatalf("MobileLogin: %v", err)
	}
	return result
}

func (f *mobileFixture) owner() Owner {
	f.t.Helper()
	owner, err := f.repo.OwnerByID(f.ctx, OwnerID)
	if err != nil {
		f.t.Fatal(err)
	}
	return owner
}

func wantMobileReason(t *testing.T, err error, reason MobileInvalidReason) {
	t.Helper()
	var rejected *MobileAuthError
	if !errors.As(err, &rejected) || rejected.Reason != reason || !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("error = %v, want mobile rejection %q", err, reason)
	}
}

func TestBrowserAndMobileLoginWithArgon2id(t *testing.T) {
	f := mobileFixtureWithPasswords(t, true, nil)
	if !strings.HasPrefix(f.owner().PasswordHash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatal("owner password was not hashed with the production parameters")
	}
	challenge, err := f.service.Login(f.ctx, "owner", mobileTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	login, err := f.service.CompleteLoginMFA(f.ctx, challenge.GrantToken, f.freshCode())
	if err != nil {
		t.Fatal(err)
	}
	f.setBrowser(login.Token)
	f.principal()
	result := f.signIn()
	if f.verifications != 2 {
		t.Fatalf("password verifications = %d, want one per login", f.verifications)
	}
	if _, err := f.service.AuthenticateMobile(f.ctx, result.Token); err != nil {
		t.Fatal(err)
	}
}

func TestMobileLoginIssuesOnlyAHashedDeviceToken(t *testing.T) {
	f := newMobileFixture(t, true)
	// One failure of each kind first: the full success clears both budgets.
	wrong := f.input(f.freshCode())
	wrong.Password = "wrong password value"
	if _, err := f.service.MobileLogin(f.ctx, wrong); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password = %v", err)
	}
	if _, err := f.service.MobileLogin(f.ctx, f.input("000000")); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong factor = %v", err)
	}
	if owner := f.owner(); len(owner.PasswordFailures) != 1 || len(owner.FactorFailures) != 1 {
		t.Fatalf("budgets before success = %d/%d", len(owner.PasswordFailures), len(owner.FactorFailures))
	}
	sessionsBefore := len(f.repo.sessions)
	issuedAt := f.now.Add(30 * time.Second)

	result := f.signIn()

	id, secret, ok := parseMobileToken(result.Token)
	if !ok || !strings.HasPrefix(result.Token, MobileTokenPrefix) || id != result.Device.ID {
		t.Fatalf("token %q does not parse as the issued device", result.Token)
	}
	stored := f.repo.devices[id]
	if stored.TokenHash != mobileTokenHash(id, secret) || len(stored.TokenHash) != 64 {
		t.Fatalf("stored hash = %q", stored.TokenHash)
	}
	if dump := fmt.Sprintf("%+v", stored); strings.Contains(dump, secret) || strings.Contains(dump, result.Token) {
		t.Fatalf("stored device contains the bearer secret: %s", dump)
	}
	owner := f.owner()
	if !stored.CreatedAt.Equal(issuedAt) || !stored.ExpiresAt.Equal(issuedAt.Add(30*24*time.Hour)) {
		t.Fatalf("lifetime = %v..%v", stored.CreatedAt, stored.ExpiresAt)
	}
	if stored.SessionVersion != owner.SessionVersion || stored.FactorGeneration != owner.MFA.Generation || stored.DeviceEpoch != owner.MobileDeviceEpoch ||
		stored.FactorKind != MobileFactorTOTP || stored.Name != "Owner's iPhone" || stored.Platform != MobilePlatformIOS || stored.OwnerID != OwnerID {
		t.Fatalf("stored device = %+v", stored)
	}
	if len(f.repo.sessions) != sessionsBefore || owner.Grant != nil {
		t.Fatalf("mobile sign-in touched browser state: sessions %d->%d grant=%v", sessionsBefore, len(f.repo.sessions), owner.Grant)
	}
	if len(owner.PasswordFailures) != 0 || len(owner.FactorFailures) != 0 {
		t.Fatalf("budgets after success = %d/%d", len(owner.PasswordFailures), len(owner.FactorFailures))
	}

	principal, err := f.service.AuthenticateMobile(f.ctx, result.Token)
	if err != nil {
		t.Fatal(err)
	}
	if principal.Type != CredentialMobile || principal.Device == nil || principal.Device.ID != id || principal.Owner.ID != OwnerID ||
		principal.SessionExpiry == nil || !principal.SessionExpiry.Equal(stored.ExpiresAt) || principal.Session != nil || principal.MFARequired {
		t.Fatalf("principal = %+v", principal)
	}

	encoded, _ := json.Marshal(result.Device)
	for _, field := range []string{"token_hash", "session_version", "factor", "epoch", "owner_id", "revoked", secret} {
		if strings.Contains(string(encoded), field) {
			t.Fatalf("device JSON exposes %q: %s", field, encoded)
		}
	}
	encoded, _ = json.Marshal(principal)
	if strings.Contains(string(encoded), id) || strings.Contains(string(encoded), stored.TokenHash) {
		t.Fatalf("principal JSON exposes the device: %s", encoded)
	}
	for _, event := range f.events {
		dump := fmt.Sprintf("%+v", event)
		for _, secretValue := range append([]string{result.Token, secret, stored.TokenHash, id}, f.recovery...) {
			if strings.Contains(dump, secretValue) {
				t.Fatalf("audit event %s contains a credential", dump)
			}
		}
	}
}

func TestMobileLoginShapeIsCheckedBeforeAnyCredential(t *testing.T) {
	f := newMobileFixture(t, true)
	code := f.freshCode()
	cases := map[string]func(*MobileLoginInput){
		"no factor":           func(in *MobileLoginInput) { in.Code = "" },
		"both factors":        func(in *MobileLoginInput) { in.RecoveryCode = f.recovery[0] },
		"short code":          func(in *MobileLoginInput) { in.Code = "12345" },
		"letters in code":     func(in *MobileLoginInput) { in.Code = "12a456" },
		"recovery as code":    func(in *MobileLoginInput) { in.Code = f.recovery[0] },
		"long recovery":       func(in *MobileLoginInput) { in.Code, in.RecoveryCode = "", strings.Repeat("a", 65) },
		"no username":         func(in *MobileLoginInput) { in.Username = "  " },
		"no password":         func(in *MobileLoginInput) { in.Password = "" },
		"long password":       func(in *MobileLoginInput) { in.Password = strings.Repeat("p", 1025) },
		"no device name":      func(in *MobileLoginInput) { in.DeviceName = " " },
		"long device name":    func(in *MobileLoginInput) { in.DeviceName = strings.Repeat("ø", 65) },
		"control in name":     func(in *MobileLoginInput) { in.DeviceName = "iPhone\n" + "x" },
		"bidi override":       func(in *MobileLoginInput) { in.DeviceName = "iPhone\u202e" },
		"invalid utf8 name":   func(in *MobileLoginInput) { in.DeviceName = "iPhone\xff" },
		"unknown platform":    func(in *MobileLoginInput) { in.Platform = "android" },
		"empty platform":      func(in *MobileLoginInput) { in.Platform = "" },
		"wrong password also": func(in *MobileLoginInput) { in.Password, in.Code = "wrong password value", "" },
	}
	for name, mutate := range cases {
		input := f.input(code)
		mutate(&input)
		if _, err := f.service.MobileLogin(f.ctx, input); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: error = %v, want ErrInvalidInput", name, err)
		}
	}
	owner := f.owner()
	if f.verifications != 0 || f.repo.writes != 0 || len(owner.PasswordFailures) != 0 || len(owner.FactorFailures) != 0 || len(f.repo.devices) != 0 {
		t.Fatalf("shape errors spent credentials: verifications=%d writes=%d failures=%d/%d", f.verifications, f.repo.writes, len(owner.PasswordFailures), len(owner.FactorFailures))
	}
	// The same code, well-formed, still signs in: nothing was consumed.
	if _, err := f.service.MobileLogin(f.ctx, f.input(code)); err != nil {
		t.Fatal(err)
	}
	accepted := f.input("")
	accepted.Code, accepted.DeviceName, accepted.Platform = f.freshCode(), "  MacBook Air ", MobilePlatformMacOS
	if result, err := f.service.MobileLogin(f.ctx, accepted); err != nil || result.Device.Name != "MacBook Air" {
		t.Fatalf("trimmed name = %+v, %v", result.Device, err)
	}
}

func TestMobileLoginRejectionsBeforeThePasswordAreAlike(t *testing.T) {
	f := mobileFixtureWithPasswords(t, true, nil)
	unknown := f.input(f.freshCode())
	unknown.Username = "somebody-else"
	if _, err := f.service.MobileLogin(f.ctx, unknown); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown user = %v", err)
	}
	if f.verifications != 1 {
		t.Fatalf("unknown user verified %d hashes, want the stand-in once", f.verifications)
	}
	wrong := f.input(f.freshCode())
	wrong.Password = "wrong password value"
	if _, err := f.service.MobileLogin(f.ctx, wrong); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password = %v", err)
	}
	if f.verifications != 2 || len(f.owner().PasswordFailures) != 1 {
		t.Fatalf("wrong password: verifications=%d failures=%d", f.verifications, len(f.owner().PasswordFailures))
	}
	// A wrong factor after the right password is the same answer.
	if _, err := f.service.MobileLogin(f.ctx, f.input("000000")); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong factor = %v", err)
	}

	f.repo.usernameErr = errors.New("server selection timeout")
	before := f.verifications
	_, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode()))
	if err == nil || errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrInvalidSession) || f.verifications != before {
		t.Fatalf("storage failure = %v (verifications %d->%d), want a storage error without a hash", err, before, f.verifications)
	}
	if len(f.repo.devices) != 0 {
		t.Fatal("a rejected sign-in issued a device")
	}
}

func TestMobileLoginRequiresActiveSecondFactor(t *testing.T) {
	f := newMobileFixture(t, false)
	input := f.input("123456")
	if _, err := f.service.MobileLogin(f.ctx, input); !errors.Is(err, ErrTwoFactorNotEnabled) {
		t.Fatalf("right password without MFA = %v", err)
	}
	input.Password = "wrong password value"
	if _, err := f.service.MobileLogin(f.ctx, input); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password without MFA = %v", err)
	}
	if len(f.repo.devices) != 0 {
		t.Fatal("device issued without a second factor")
	}
}

func TestMobileLoginRejectsTheBootstrapPassword(t *testing.T) {
	repo := &mobileRepository{memoryRepository: newMemoryRepository(), devices: map[string]MobileDevice{}}
	cipher, _ := cryptoutil.NewAEAD(make([]byte, 32))
	service, _ := NewServiceWithCipher(repo, cipher)
	verifications := 0
	verify := service.verifyPasswordHash
	service.verifyPasswordHash = func(hash, password string) bool { verifications++; return verify(hash, password) }
	bootstrap, err := service.Bootstrap(context.Background(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.MobileLogin(context.Background(), MobileLoginInput{Username: "owner", Password: bootstrap.TemporaryPassword, Code: "123456", DeviceName: "iPhone", Platform: MobilePlatformIOS})
	if !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("bootstrap password = %v", err)
	}
	owner, _ := repo.OwnerByID(context.Background(), OwnerID)
	if verifications != 1 || len(owner.PasswordFailures) != 1 || owner.Grant != nil || owner.BootstrapHash == "" || len(repo.devices) != 0 {
		t.Fatalf("bootstrap sign-in: verifications=%d failures=%d grant=%v bootstrap consumed=%v devices=%d",
			verifications, len(owner.PasswordFailures), owner.Grant, owner.BootstrapHash == "", len(repo.devices))
	}
}

func TestMobileLoginSharesTheBrowserBudgets(t *testing.T) {
	f := newMobileFixture(t, true)
	for i := 0; i < 4; i++ {
		if _, err := f.service.Login(f.ctx, "owner", "wrong password value"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(err)
		}
	}
	wrong := f.input(f.freshCode())
	wrong.Password = "wrong password value"
	if _, err := f.service.MobileLogin(f.ctx, wrong); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	before := f.verifications
	if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); !errors.Is(err, ErrRateLimited) || f.verifications != before {
		t.Fatalf("sixth attempt = %v, verifications %d->%d; want rate limited before hashing", err, before, f.verifications)
	}
	if _, err := f.service.Login(f.ctx, "owner", mobileTestPassword); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("browser after mobile failures = %v", err)
	}
	f.now = f.now.Add(factorFailureWindow)

	// Factor budget: a wrong factor spends it and leaves the password budget.
	wrong = f.input(f.freshCode())
	wrong.Password = "wrong password value"
	if _, err := f.service.MobileLogin(f.ctx, wrong); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := f.service.MobileLogin(f.ctx, f.input("000000")); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(err)
		}
	}
	if owner := f.owner(); len(owner.PasswordFailures) != 1 || len(owner.FactorFailures) != 2 {
		t.Fatalf("budgets = password %d, factor %d; want 1, 2", len(owner.PasswordFailures), len(owner.FactorFailures))
	}
	for i := 0; i < 3; i++ {
		challenge, err := f.service.Login(f.ctx, "owner", mobileTestPassword)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.CompleteLoginMFA(f.ctx, challenge.GrantToken, "000000"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(err)
		}
	}
	// An exhausted factor budget answers only after the right password: a
	// wrong password is the ordinary rejection.
	wrong = f.input(f.freshCode())
	wrong.Password = "another wrong password"
	if _, err := f.service.MobileLogin(f.ctx, wrong); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password with an exhausted factor budget = %v", err)
	}
	code := f.freshCode()
	if _, err := f.service.MobileLogin(f.ctx, f.input(code)); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("right password with an exhausted factor budget = %v", err)
	}
	f.now = f.now.Add(factorFailureWindow)
	if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); err != nil {
		t.Fatalf("after the window = %v", err)
	}
}

func TestMobileFactorKindsAreSeparateAndSingleUse(t *testing.T) {
	f := newMobileFixture(t, true)
	code := f.freshCode()
	asRecovery := f.input("")
	asRecovery.RecoveryCode = code
	if _, err := f.service.MobileLogin(f.ctx, asRecovery); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("TOTP in recovery_code = %v", err)
	}
	if _, err := f.service.MobileLogin(f.ctx, f.input(code)); err != nil {
		t.Fatalf("TOTP was spent by the recovery_code attempt: %v", err)
	}
	// The same step again, from the phone or the browser, is refused.
	if _, err := f.service.MobileLogin(f.ctx, f.input(code)); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replayed TOTP = %v", err)
	}
	challenge, err := f.service.Login(f.ctx, "owner", mobileTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CompleteLoginMFA(f.ctx, challenge.GrantToken, code); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("browser replay of the phone's TOTP = %v", err)
	}

	// Browser first, then phone.
	code = f.freshCode()
	challenge, _ = f.service.Login(f.ctx, "owner", mobileTestPassword)
	if _, err := f.service.CompleteLoginMFA(f.ctx, challenge.GrantToken, code); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.MobileLogin(f.ctx, f.input(code)); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("phone replay of the browser's TOTP = %v", err)
	}

	recovery := f.input("")
	recovery.RecoveryCode = strings.ToUpper(f.recovery[0])
	result, err := f.service.MobileLogin(f.ctx, recovery)
	if err != nil || result.Device.FactorKind != MobileFactorRecovery {
		t.Fatalf("recovery sign-in = %+v, %v", result.Device, err)
	}
	if remaining := len(f.owner().MFA.RecoveryHashes); remaining != 9 {
		t.Fatalf("recovery codes remaining = %d", remaining)
	}
	if _, err := f.service.MobileLogin(f.ctx, recovery); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("reused recovery code = %v", err)
	}
	challenge, _ = f.service.Login(f.ctx, "owner", mobileTestPassword)
	if _, err := f.service.CompleteLoginMFA(f.ctx, challenge.GrantToken, f.recovery[0]); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("browser reuse of the phone's recovery code = %v", err)
	}
}

func TestMobileLoginRetriesOnlyADefiniteConflict(t *testing.T) {
	t.Run("unrelated concurrent write", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCAS = func() error {
			f.repo.beforeCAS = nil
			f.repo.owner.Revision++ // another writer won the CAS
			return nil
		}
		if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); err != nil {
			t.Fatal(err)
		}
		if f.verifications != 2 {
			t.Fatalf("retry verified the password %d times, want again", f.verifications)
		}
	})
	t.Run("password changed meanwhile", func(t *testing.T) {
		f := newMobileFixture(t, true)
		replacement, _ := f.service.hashPassword("an entirely different passphrase")
		f.repo.beforeCAS = func() error {
			f.repo.beforeCAS = nil
			f.repo.owner.PasswordHash = replacement
			f.repo.owner.SessionVersion++
			f.repo.owner.Revision++
			return nil
		}
		if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("retry after password change = %v", err)
		}
		if len(f.repo.devices) != 0 {
			t.Fatal("device issued with the old password")
		}
	})
	t.Run("unknown write outcome is not replayed", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCAS = func() error { return errors.New("write concern timeout") }
		_, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode()))
		if err == nil || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrInvalidSession) {
			t.Fatalf("storage failure = %v", err)
		}
		if f.verifications != 1 || f.repo.casCalls != 1 || len(f.repo.devices) != 0 {
			t.Fatalf("storage failure replayed: verifications=%d cas=%d devices=%d", f.verifications, f.repo.casCalls, len(f.repo.devices))
		}
	})
	t.Run("conflict every time", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCAS = func() error { f.repo.owner.Revision++; return nil }
		if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); !errors.Is(err, ErrConflict) {
			t.Fatalf("persistent conflict = %v", err)
		}
		if f.verifications != mobileLoginAttempts || len(f.repo.devices) != 0 {
			t.Fatalf("verifications=%d devices=%d", f.verifications, len(f.repo.devices))
		}
	})
}

func TestMobileTokenIsRevealedOnlyAfterTheDeviceIsStored(t *testing.T) {
	f := newMobileFixture(t, true)
	code := f.freshCode()
	f.repo.createErr = errors.New("insert not acknowledged")
	result, err := f.service.MobileLogin(f.ctx, f.input(code))
	if err == nil || result.Token != "" || errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("failed insert = %+v, %v", result, err)
	}
	f.repo.createErr = nil
	if _, err := f.service.MobileLogin(f.ctx, f.input(code)); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the consumed code signed in again: %v", err)
	}
}

func TestMobileTokenRejectsForeignAndMalformedValues(t *testing.T) {
	f := newMobileFixture(t, true)
	result := f.signIn()
	id, secret, _ := parseMobileToken(result.Token)
	flipped := []byte(secret)
	flipped[0] ^= 1
	if flipped[0] == '.' {
		flipped[0] = 'A'
	}
	other, _ := randomID(mobileDeviceIDBytes)
	_, serviceToken, err := f.service.CreateServiceToken(f.ctx, "automation", []string{"sessions:read"})
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"tampered secret": formatMobileToken(id, string(flipped)),
		"unknown device":  formatMobileToken(other, secret),
		"empty":           "",
		"prefix only":     MobileTokenPrefix,
		"trailing byte":   result.Token + "x",
		"upper hex id":    formatMobileToken(strings.ToUpper(id), secret),
		"no separator":    MobileTokenPrefix + id + secret,
		"other family":    "pbm2." + id + "." + secret,
		"service token":   serviceToken,
		"with scheme":     "Bearer " + result.Token,
	} {
		_, err := f.service.AuthenticateMobile(f.ctx, value)
		wantMobileReason(t, err, MobileInvalid)
		_ = name
	}
	if _, err := f.service.AuthenticateService(f.ctx, result.Token, "sessions:read"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("mobile token accepted as a service token: %v", err)
	}
	if IsMobileToken(serviceToken) || !IsMobileToken(MobileTokenPrefix+"garbage") {
		t.Fatal("token family detection")
	}
}

func TestMobileTokenInvalidation(t *testing.T) {
	cases := []struct {
		name   string
		change func(*mobileFixture, MobileLoginResult)
		reason MobileInvalidReason
	}{
		{"expiry", func(f *mobileFixture, r MobileLoginResult) { f.now = r.Device.ExpiresAt }, MobileExpired},
		{"own sign-out", func(f *mobileFixture, r MobileLoginResult) {
			principal, err := f.service.AuthenticateMobile(f.ctx, r.Token)
			if err != nil {
				f.t.Fatal(err)
			}
			if err := f.service.RevokeCurrentMobileDevice(f.ctx, principal); err != nil {
				f.t.Fatal(err)
			}
		}, MobileRevoked},
		{"owner revokes the device", func(f *mobileFixture, r MobileLoginResult) {
			if err := f.service.RevokeMobileDevice(f.ctx, OwnerID, r.Device.ID); err != nil {
				f.t.Fatal(err)
			}
		}, MobileRevoked},
		{"owner revokes all devices", func(f *mobileFixture, _ MobileLoginResult) {
			if err := f.service.RevokeAllMobileDevices(f.ctx, OwnerID); err != nil {
				f.t.Fatal(err)
			}
		}, MobileRevoked},
		{"password change", func(f *mobileFixture, _ MobileLoginResult) {
			if _, err := f.service.ChangePassword(f.ctx, f.principal(), "another correct horse battery", "another correct horse battery"); err != nil {
				f.t.Fatal(err)
			}
		}, MobileCredentialsChanged},
		{"password reset", func(f *mobileFixture, _ MobileLoginResult) {
			if err := f.service.ResetPassword(f.ctx, "another correct horse battery"); err != nil {
				f.t.Fatal(err)
			}
		}, MobileCredentialsChanged},
		{"offline password reset", func(f *mobileFixture, _ MobileLoginResult) {
			offline, err := NewService(plainRepository{f.repo.memoryRepository})
			if err != nil {
				f.t.Fatal(err)
			}
			useTestPasswords(offline)
			if err := offline.ResetPassword(f.ctx, "another correct horse battery"); err != nil {
				f.t.Fatal(err)
			}
		}, MobileCredentialsChanged},
		{"second factor disabled", func(f *mobileFixture, _ MobileLoginResult) {
			if _, err := f.service.DisableMFA(f.ctx, f.principal()); err != nil {
				f.t.Fatal(err)
			}
		}, MobileCredentialsChanged},
		{"second factor re-enrolled", func(f *mobileFixture, _ MobileLoginResult) {
			setup, err := f.service.BeginMFASetup(f.ctx, f.principal())
			if err != nil {
				f.t.Fatal(err)
			}
			code, _ := totp.GenerateCode(setup.ManualKey, f.now)
			if _, err := f.service.ConfirmMFASetup(f.ctx, f.principal(), code); err != nil {
				f.t.Fatal(err)
			}
		}, MobileCredentialsChanged},
		{"factor generation alone", func(f *mobileFixture, _ MobileLoginResult) { f.repo.owner.MFA.Generation++ }, MobileCredentialsChanged},
		{"owner no longer active", func(f *mobileFixture, _ MobileLoginResult) { f.repo.owner.SetupState = SetupPasswordRequired }, MobileCredentialsChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMobileFixture(t, true)
			result := f.signIn()
			principal, err := f.service.AuthenticateMobile(f.ctx, result.Token)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(f, result)
			_, err = f.service.AuthenticateMobile(f.ctx, result.Token)
			wantMobileReason(t, err, tc.reason)
			wantMobileReason(t, f.service.RevalidateMobile(f.ctx, principal), tc.reason)
			if devices, err := f.service.MobileDevices(f.ctx, OwnerID); err != nil || len(devices) != 0 {
				t.Fatalf("invalid device listed: %+v, %v", devices, err)
			}
		})
	}

	t.Run("one nanosecond before expiry", func(t *testing.T) {
		f := newMobileFixture(t, true)
		result := f.signIn()
		f.now = result.Device.ExpiresAt.Add(-time.Nanosecond)
		if _, err := f.service.AuthenticateMobile(f.ctx, result.Token); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("kept: recovery codes regenerated, browser signs out", func(t *testing.T) {
		f := newMobileFixture(t, true)
		recovery := f.input("")
		recovery.RecoveryCode = f.recovery[0]
		result, err := f.service.MobileLogin(f.ctx, recovery)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.RegenerateRecoveryCodes(f.ctx, f.principal()); err != nil {
			t.Fatal(err)
		}
		if err := f.service.Logout(f.ctx, f.browser); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.AuthenticateMobile(f.ctx, result.Token); err != nil {
			t.Fatalf("device lost after recovery-code regeneration and browser logout: %v", err)
		}
	})
	t.Run("revoke all keeps browser sessions and later sign-ins", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.signIn()
		if err := f.service.RevokeAllMobileDevices(f.ctx, OwnerID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.AuthenticatePrincipal(f.ctx, f.browser); err != nil {
			t.Fatalf("browser session lost: %v", err)
		}
		later := f.signIn()
		if _, err := f.service.AuthenticateMobile(f.ctx, later.Token); err != nil || later.Device.DeviceEpoch != f.owner().MobileDeviceEpoch {
			t.Fatalf("sign-in after revoke all = epoch %q, %v", later.Device.DeviceEpoch, err)
		}
	})
	t.Run("revocation is idempotent and owner-scoped", func(t *testing.T) {
		f := newMobileFixture(t, true)
		result := f.signIn()
		if err := f.service.RevokeMobileDevice(f.ctx, "someone-else", result.Device.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.AuthenticateMobile(f.ctx, result.Token); err != nil {
			t.Fatalf("another owner revoked the device: %v", err)
		}
		for i := 0; i < 2; i++ {
			if err := f.service.RevokeMobileDevice(f.ctx, OwnerID, result.Device.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.service.RevokeMobileDevice(f.ctx, OwnerID, "0123456789abcdef0123456789abcdef"); err != nil {
			t.Fatal(err)
		}
		if err := f.service.RevokeMobileDevice(f.ctx, OwnerID, " "); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("empty id = %v", err)
		}
		if f.repo.devices[result.Device.ID].RevokedReason != MobileRevokedOwner {
			t.Fatalf("reason = %q", f.repo.devices[result.Device.ID].RevokedReason)
		}
	})
}

// A security change ordered after the factor CAS invalidates a device whose
// insert lands later; one ordered before it makes the sign-in start over.
func TestMobileIssuanceRacingSecurityChanges(t *testing.T) {
	t.Run("revoke all between factor and insert", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCreate = func() {
			if err := f.service.RevokeAllMobileDevices(f.ctx, OwnerID); err != nil {
				t.Fatal(err)
			}
		}
		result := f.signIn()
		_, err := f.service.AuthenticateMobile(f.ctx, result.Token)
		wantMobileReason(t, err, MobileRevoked)
	})
	t.Run("password change between factor and insert", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCreate = func() {
			principal := f.principal()
			if _, err := f.service.ChangePassword(f.ctx, principal, "another correct horse battery", "another correct horse battery"); err != nil {
				t.Fatal(err)
			}
		}
		result := f.signIn()
		_, err := f.service.AuthenticateMobile(f.ctx, result.Token)
		wantMobileReason(t, err, MobileCredentialsChanged)
	})
	t.Run("second factor disabled between factor and insert", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCreate = func() {
			principal := f.principal()
			if _, err := f.service.DisableMFA(f.ctx, principal); err != nil {
				t.Fatal(err)
			}
		}
		result := f.signIn()
		_, err := f.service.AuthenticateMobile(f.ctx, result.Token)
		wantMobileReason(t, err, MobileCredentialsChanged)
	})
	t.Run("revoke all before the factor CAS", func(t *testing.T) {
		f := newMobileFixture(t, true)
		f.repo.beforeCAS = func() error {
			f.repo.beforeCAS = nil
			return f.service.RevokeAllMobileDevices(f.ctx, OwnerID)
		}
		result := f.signIn()
		epoch := f.owner().MobileDeviceEpoch
		if _, err := f.service.AuthenticateMobile(f.ctx, result.Token); err != nil || epoch == "" || result.Device.DeviceEpoch != epoch || f.verifications != 2 {
			t.Fatalf("sign-in ordered after revoke all: epoch=%q verifications=%d err=%v", result.Device.DeviceEpoch, f.verifications, err)
		}
	})
}

func TestMobileStorageFailuresAreNotRejections(t *testing.T) {
	f := newMobileFixture(t, true)
	result := f.signIn()
	principal, err := f.service.AuthenticateMobile(f.ctx, result.Token)
	if err != nil {
		t.Fatal(err)
	}
	f.repo.deviceReadErr = errors.New("connection reset")
	for _, err := range []error{
		func() error { _, err := f.service.AuthenticateMobile(f.ctx, result.Token); return err }(),
		f.service.RevalidateMobile(f.ctx, principal),
	} {
		if err == nil || errors.Is(err, ErrInvalidSession) {
			t.Fatalf("device read failure = %v, want a storage error", err)
		}
	}
	f.repo.deviceReadErr = nil
	f.repo.ownerReadErr = errors.New("connection reset")
	if _, err := f.service.AuthenticateMobile(f.ctx, result.Token); err == nil || errors.Is(err, ErrInvalidSession) {
		t.Fatalf("owner read failure = %v, want a storage error", err)
	}
	f.repo.ownerReadErr = nil

	unavailable, _ := NewServiceWithCipher(plainRepository{f.repo.memoryRepository}, nil)
	if _, err := unavailable.AuthenticateMobile(f.ctx, result.Token); err == nil || errors.Is(err, ErrInvalidSession) {
		t.Fatalf("no device storage = %v", err)
	}
	if _, err := unavailable.MobileLogin(f.ctx, f.input(f.freshCode())); err == nil || errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("sign-in without device storage = %v", err)
	}
}

func TestMobileAuthenticationOnlyReadsAndUseIsRecordedSparingly(t *testing.T) {
	f := newMobileFixture(t, true)
	result := f.signIn()
	writes := f.repo.writes
	principal, err := f.service.AuthenticateMobile(f.ctx, result.Token)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := f.service.RevalidateMobile(f.ctx, principal); err != nil {
			t.Fatal(err)
		}
	}
	if f.repo.writes != writes {
		t.Fatalf("authentication wrote %d times", f.repo.writes-writes)
	}

	if err := f.service.RecordMobileDeviceUse(f.ctx, principal); err != nil || f.repo.touches != 1 {
		t.Fatalf("first use: touches=%d err=%v", f.repo.touches, err)
	}
	if last := f.repo.devices[result.Device.ID].LastUsedAt; last == nil || !last.Equal(f.now) {
		t.Fatalf("last_used_at = %v", last)
	}
	principal, _ = f.service.AuthenticateMobile(f.ctx, result.Token)
	f.now = f.now.Add(MobileLastUsedPeriod - time.Second)
	if err := f.service.RecordMobileDeviceUse(f.ctx, principal); err != nil || f.repo.touches != 1 {
		t.Fatalf("use within the period wrote: touches=%d", f.repo.touches)
	}
	f.now = f.now.Add(2 * time.Second)
	if err := f.service.RecordMobileDeviceUse(f.ctx, principal); err != nil || f.repo.touches != 2 {
		t.Fatalf("use after the period: touches=%d", f.repo.touches)
	}
	if err := f.service.RecordMobileDeviceUse(f.ctx, Principal{Type: CredentialBrowser}); err != nil || f.repo.touches != 2 {
		t.Fatal("a browser principal recorded device use")
	}
}

func TestMobileDevicesListsOnlyDevicesThatWouldAuthenticate(t *testing.T) {
	f := newMobileFixture(t, true)
	kept := f.signIn()
	revoked := f.signIn()
	stale := f.signIn()
	expired := f.signIn()
	if err := f.service.RevokeMobileDevice(f.ctx, OwnerID, revoked.Device.ID); err != nil {
		t.Fatal(err)
	}
	device := f.repo.devices[stale.Device.ID]
	device.SessionVersion--
	f.repo.devices[stale.Device.ID] = device
	device = f.repo.devices[expired.Device.ID]
	device.ExpiresAt = f.now
	f.repo.devices[expired.Device.ID] = device

	devices, err := f.service.MobileDevices(f.ctx, OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 1 || devices[0].ID != kept.Device.ID {
		t.Fatalf("listed = %+v, want only %s", devices, kept.Device.ID)
	}
	if err := f.service.RevokeAllMobileDevices(f.ctx, OwnerID); err != nil {
		t.Fatal(err)
	}
	if devices, _ := f.service.MobileDevices(f.ctx, OwnerID); len(devices) != 0 {
		t.Fatalf("listed after revoke all = %+v", devices)
	}
}

func TestMobileExpiryIsCheckedAfterTheOwnerRead(t *testing.T) {
	f := newMobileFixture(t, true)
	result := f.signIn()
	principal, err := f.service.AuthenticateMobile(f.ctx, result.Token)
	if err != nil {
		t.Fatal(err)
	}
	f.now = result.Device.ExpiresAt.Add(-time.Millisecond)
	crossExpiry := func() { f.now = result.Device.ExpiresAt }
	f.repo.onOwnerRead = crossExpiry
	_, err = f.service.AuthenticateMobile(f.ctx, result.Token)
	wantMobileReason(t, err, MobileExpired)
	f.now = result.Device.ExpiresAt.Add(-time.Millisecond)
	f.repo.onOwnerRead = crossExpiry
	wantMobileReason(t, f.service.RevalidateMobile(f.ctx, principal), MobileExpired)
}

// MobileDeviceExpired uses the service clock and the same boundary as
// authentication: a device is expired at its ExpiresAt, not after it.
func TestMobileDeviceExpiredUsesTheServiceClock(t *testing.T) {
	f := newMobileFixture(t, true)
	result := f.signIn()
	principal, err := f.service.AuthenticateMobile(f.ctx, result.Token)
	if err != nil {
		t.Fatal(err)
	}
	f.now = result.Device.ExpiresAt.Add(-time.Millisecond)
	if f.service.MobileDeviceExpired(principal) {
		t.Fatal("expired before ExpiresAt")
	}
	f.now = result.Device.ExpiresAt
	if !f.service.MobileDeviceExpired(principal) {
		t.Fatal("not expired at ExpiresAt")
	}
	if !f.service.MobileDeviceExpired(Principal{Type: CredentialMobile}) {
		t.Fatal("a principal without a device is not current")
	}
}

// Validate is the shape check MobileLogin runs first; it reads nothing.
func TestMobileLoginValidateMatchesMobileLogin(t *testing.T) {
	f := newMobileFixture(t, true)
	// A read would fail with a storage error, not ErrInvalidInput.
	f.repo.usernameErr = errors.New("owner read")
	bad := f.input("12345")
	if err := bad.Validate(); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Validate = %v", err)
	}
	if _, err := f.service.MobileLogin(f.ctx, bad); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("MobileLogin = %v", err)
	}
	if err := f.input(f.freshCode()).Validate(); err != nil {
		t.Fatalf("Validate of a well-formed request = %v", err)
	}
}

// The offline reset writes with $inc, not by CAS; it must move the revision
// so that a CAS prepared before it cannot restore the old password.
func TestOfflinePasswordResetDefeatsAStaleOwnerCAS(t *testing.T) {
	f := newMobileFixture(t, true)
	offline, err := NewService(plainRepository{f.repo.memoryRepository})
	if err != nil {
		t.Fatal(err)
	}
	useTestPasswords(offline)
	stale := f.owner()
	if err := offline.ResetPassword(f.ctx, "another correct horse battery"); err != nil {
		t.Fatal(err)
	}
	if err := f.repo.ReplaceOwnerCAS(f.ctx, stale.Revision, stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale CAS after offline reset = %v, want ErrConflict", err)
	}
	if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("old password after offline reset = %v", err)
	}

	// The same reset landing between the password check and the factor CAS.
	f = newMobileFixture(t, true)
	offline, _ = NewService(plainRepository{f.repo.memoryRepository})
	useTestPasswords(offline)
	f.repo.beforeCAS = func() error {
		f.repo.beforeCAS = nil
		return offline.ResetPassword(f.ctx, "another correct horse battery")
	}
	if _, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode())); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("sign-in racing an offline reset = %v", err)
	}
	hash := f.owner().PasswordHash
	if len(f.repo.devices) != 0 || hash == "" || f.service.verifyPasswordHash(hash, mobileTestPassword) ||
		!f.service.verifyPasswordHash(hash, "another correct horse battery") {
		t.Fatal("the stale factor CAS restored the old password or issued a device")
	}
}

func TestMobileDeviceEpochIsRandomAndALostEpochAcceptsNoDevice(t *testing.T) {
	f := newMobileFixture(t, true)
	first := f.signIn()
	epoch := f.owner().MobileDeviceEpoch
	if len(epoch) != 32 || first.Device.DeviceEpoch != epoch {
		t.Fatalf("first sign-in epoch: owner %q, device %q", epoch, first.Device.DeviceEpoch)
	}
	second := f.signIn()
	if second.Device.DeviceEpoch != epoch {
		t.Fatalf("second sign-in replaced the epoch: %q", second.Device.DeviceEpoch)
	}
	if err := f.service.RevokeAllMobileDevices(f.ctx, OwnerID); err != nil {
		t.Fatal(err)
	}
	if raised := f.owner().MobileDeviceEpoch; len(raised) != 32 || raised == epoch {
		t.Fatalf("revoke all epoch = %q after %q", raised, epoch)
	}
	kept := f.signIn()

	// A manual downgrade erased the field: no device is accepted, and the
	// next sign-in starts an epoch none of the earlier devices has.
	f.repo.owner.MobileDeviceEpoch = ""
	for _, token := range []string{first.Token, second.Token, kept.Token} {
		_, err := f.service.AuthenticateMobile(f.ctx, token)
		wantMobileReason(t, err, MobileRevoked)
	}
	after := f.signIn()
	for _, old := range []string{epoch, kept.Device.DeviceEpoch, ""} {
		if after.Device.DeviceEpoch == old {
			t.Fatalf("epoch after the loss = %q reuses %q", after.Device.DeviceEpoch, old)
		}
	}
	if _, err := f.service.AuthenticateMobile(f.ctx, after.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AuthenticateMobile(f.ctx, kept.Token); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("pre-loss device accepted under the new epoch: %v", err)
	}
}

func TestMobileMissingOwnerIsARejection(t *testing.T) {
	f := newMobileFixture(t, true)
	result := f.signIn()
	owner := f.repo.owner
	f.repo.owner = nil
	_, err := f.service.AuthenticateMobile(f.ctx, result.Token)
	wantMobileReason(t, err, MobileInvalid)
	f.repo.owner = owner
}

func TestMobileSecretsStayOutOfFormattingAndJSON(t *testing.T) {
	f := newMobileFixture(t, true)
	code := f.freshCode()
	input := f.input(code)
	result, err := f.service.MobileLogin(f.ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	recovery := f.input("")
	recovery.RecoveryCode = f.recovery[0]
	_, secret, _ := parseMobileToken(result.Token)
	owner := f.owner()
	secrets := []string{mobileTestPassword, code, f.recovery[0], result.Token, secret, result.Device.TokenHash, owner.PasswordHash, owner.MobileDeviceEpoch}
	var logged strings.Builder
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	for _, value := range []any{input, &input, recovery, result, &result, result.Device, &result.Device} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		logger.Info("value", "value", value)
		for _, rendered := range []string{fmt.Sprintf("%v", value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value), fmt.Sprintf("%s", value), string(encoded), logged.String()} {
			for _, secretValue := range secrets {
				if secretValue != "" && strings.Contains(rendered, secretValue) {
					t.Fatalf("%T renders a secret: %s", value, rendered)
				}
			}
		}
	}
	if !strings.Contains(fmt.Sprintf("%v", result), result.Device.ID) || !strings.Contains(logged.String(), result.Device.ID) {
		t.Fatalf("redacted forms lost the device id: %v / %s", result, logged.String())
	}
}

func TestMobileDeviceTimesHaveStoredPrecision(t *testing.T) {
	f := newMobileFixture(t, true)
	f.now = f.now.Add(123456789 * time.Nanosecond)
	result := f.signIn()
	if result.Device.CreatedAt.Nanosecond()%int(time.Millisecond) != 0 || !result.Device.ExpiresAt.Equal(result.Device.CreatedAt.Add(MobileDeviceTTL)) ||
		!result.Device.CreatedAt.Equal(f.now.Truncate(time.Millisecond)) {
		t.Fatalf("created %v expires %v at %v", result.Device.CreatedAt, result.Device.ExpiresAt, f.now)
	}
}

func TestDeferredAccessAfterAcceptance(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"self", ""}, {"expiry", ""}, {"owner", "device_revoked"}, {"epoch", "device_revoked"},
		{"password", "credentials_changed"}, {"factor", "credentials_changed"}, {"ttl", "device_missing"}, {"offline", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMobileFixture(t, true)
			login := f.signIn()
			p, err := f.service.AuthenticateMobile(f.ctx, login.Token)
			if err != nil {
				t.Fatal(err)
			}
			access := p.DeferredAccess()
			browser := Principal{Owner: p.Owner}
			switch tc.name {
			case "self":
				err = f.service.RevokeCurrentMobileDevice(f.ctx, p)
			case "expiry":
				f.now = f.now.Add(365 * 24 * time.Hour)
			case "owner":
				err = f.service.RevokeMobileDevice(f.ctx, OwnerID, p.Device.ID)
			case "epoch":
				err = f.service.RevokeAllMobileDevices(f.ctx, OwnerID)
			case "password":
				f.repo.owner.SessionVersion++
			case "factor":
				f.repo.owner.MFA.Generation++
			case "ttl":
				delete(f.repo.devices, p.Device.ID)
			case "offline":
				f.repo.deviceReadErr = errors.New("unavailable")
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.service.CheckDeferredAccess(f.ctx, OwnerID, access)
			if got != tc.want || (err != nil) != (tc.name == "offline") {
				t.Fatalf("device = %q, %v", got, err)
			}
			got, err = f.service.CheckDeferredAccess(f.ctx, OwnerID, browser.DeferredAccess())
			if err != nil || (got == "credentials_changed") != (tc.want == "credentials_changed") {
				t.Fatalf("browser = %q, %v", got, err)
			}
		})
	}
}
