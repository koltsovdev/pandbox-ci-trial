package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const (
	SessionCookieName      = "pandbox_session"
	SetupCookieName        = "pandbox_password_setup"
	MFAChallengeCookieName = "pandbox_mfa_challenge"
	BootstrapTTL           = time.Hour
	SetupGrantTTL          = 10 * time.Minute
	LoginChallengeTTL      = 5 * time.Minute
	PendingMFATTL          = 10 * time.Minute
	PasswordSessionTTL     = 24 * time.Hour
	MFASessionTTL          = 30 * 24 * time.Hour
	MFARecheckTTL          = 24 * time.Hour
	RecentAuthTTL          = 5 * time.Minute
	factorFailureWindow    = 5 * time.Minute
	factorFailureLimit     = 5
)

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{2,63}$`)

type Service struct {
	repository     Repository
	durable        DurableRepository
	mobile         MobileDeviceRepository
	cipher         *cryptoutil.AEAD
	now            func() time.Time
	passwordSlots  chan struct{}
	audit          func(AuditEvent)
	accountChanged func(ownerID string)
	tokensChanged  func()
	// Keep all password operations together so tests can substitute them
	// on one service and count both browser and mobile verifications.
	hashPassword       func(password string) (string, error)
	dummyHash          func() (string, error)
	verifyPasswordHash func(encoded, password string) bool
}

// AuditEvent contains metadata only. Authentication values, hashes, cookies,
// TOTP secrets and recovery codes deliberately have no representation here.
type AuditEvent struct {
	Action  string
	ActorID string
	Reason  string
	Outcome string
}

type BootstrapResult struct {
	Username          string    `json:"username"`
	TemporaryPassword string    `json:"temporary_password"`
	ExpiresAt         time.Time `json:"expires_at"`
	Generation        int64     `json:"bootstrap_generation"`
}

type NextAction string

const (
	NextAuthenticated NextAction = "authenticated"
	NextSetPassword   NextAction = "set_password"
	NextVerifyMFA     NextAction = "verify_two_factor"
)

type LoginResult struct {
	NextAction NextAction `json:"next_action"`
	Owner      Owner      `json:"owner"`
	Token      string     `json:"-"`
	GrantToken string     `json:"-"`
	Expires    time.Time  `json:"expires_at,omitempty"`
}

type MFASetupResult struct {
	OTPAuthURI string `json:"otpauth_uri"`
	ManualKey  string `json:"manual_key"`
	QRCodePNG  []byte `json:"-"`
}

type MFAActivationResult struct {
	RecoveryCodes []string `json:"recovery_codes"`
	LoginResult
}

func NewService(repository Repository) (*Service, error) {
	return NewServiceWithCipher(repository, nil)
}

func NewServiceWithCipher(repository Repository, cipher *cryptoutil.AEAD) (*Service, error) {
	if repository == nil {
		return nil, errors.New("auth repository is required")
	}
	durable, _ := repository.(DurableRepository)
	mobile, _ := repository.(MobileDeviceRepository)
	return &Service{
		repository: repository, durable: durable, mobile: mobile, cipher: cipher,
		now: time.Now, passwordSlots: make(chan struct{}, 2),
		hashPassword: HashPassword, verifyPasswordHash: VerifyPassword, dummyHash: cachedDummyHash,
	}, nil
}

func (s *Service) SetAuditRecorder(recorder func(AuditEvent)) { s.audit = recorder }

// SetAccountNotifier installs what hears that something a device shows of the
// account changed here: the saved recovery codes (one was used or all were
// replaced) or the choice to delete a sandbox with its last tab. Call it
// before serving requests.
func (s *Service) SetAccountNotifier(notify func(ownerID string)) { s.accountChanged = notify }

// SetServiceTokenNotifier installs what hears that a service token was issued or
// revoked, or may have been. Call it before serving requests.
func (s *Service) SetServiceTokenNotifier(notify func()) { s.tokensChanged = notify }

// serviceTokensWritten follows a write that returned err, and returns err.
func (s *Service) serviceTokensWritten(err error) error {
	if s.tokensChanged != nil && writeoutcome.MayHaveSaved(err) {
		s.tokensChanged()
	}
	return err
}

func (s *Service) notifyAccount(ownerID string) {
	if s.accountChanged != nil {
		s.accountChanged(ownerID)
	}
}

// recordRecoveryCodes follows the saved owner at once: issuing the session or
// the device may still fail, and the codes stay as saved.
func (s *Service) recordRecoveryCodes(action, ownerID string) {
	s.record(AuditEvent{Action: action, ActorID: ownerID, Outcome: "completed"})
	s.notifyAccount(ownerID)
}

func (s *Service) recordFactor(ownerID string, recoveryUsed bool) {
	if recoveryUsed {
		s.recordRecoveryCodes("recovery_code_used", ownerID)
		return
	}
	s.record(AuditEvent{Action: "second_factor_verified", ActorID: ownerID, Outcome: "completed"})
}

func (s *Service) record(event AuditEvent) {
	if s.audit != nil {
		s.audit(event)
	}
}

func (s *Service) SetupStatus(ctx context.Context) (SetupState, error) {
	owner, err := s.repository.OwnerByID(ctx, OwnerID)
	if err != nil {
		count, countErr := s.repository.OwnerCount(ctx)
		if countErr != nil {
			return "", countErr
		}
		if count == 0 {
			return "", nil
		}
		return "", err
	}
	return owner.SetupState, nil
}

func (s *Service) Bootstrap(ctx context.Context, username string) (BootstrapResult, error) {
	username = strings.TrimSpace(username)
	if !usernamePattern.MatchString(username) {
		return BootstrapResult{}, fmt.Errorf("%w: username", ErrInvalidInput)
	}
	temporary, err := randomGroupedSecret()
	if err != nil {
		return BootstrapResult{}, err
	}
	now := s.now().UTC()
	expires := now.Add(BootstrapTTL)
	owner := Owner{ID: OwnerID, Username: username, SetupState: SetupPasswordRequired, SessionVersion: 1, Revision: 1, BootstrapGeneration: 1, BootstrapHash: hashPurpose("bootstrap", temporary), BootstrapExpiresAt: &expires, CreatedAt: now, UpdatedAt: now}
	if err := s.repository.CreateOwner(ctx, owner); err != nil {
		if errors.Is(err, ErrAlreadyConfigured) {
			return BootstrapResult{}, ErrAlreadyConfigured
		}
		return BootstrapResult{}, fmt.Errorf("create bootstrap owner: %w", err)
	}
	s.record(AuditEvent{Action: "owner_bootstrapped", ActorID: owner.ID, Outcome: "accepted"})
	return BootstrapResult{Username: username, TemporaryPassword: temporary, ExpiresAt: expires, Generation: owner.BootstrapGeneration}, nil
}

func (s *Service) ReissueBootstrap(ctx context.Context) (BootstrapResult, error) {
	return s.ReissueBootstrapExpected(ctx, 0)
}

func (s *Service) ReissueBootstrapExpected(ctx context.Context, expectedGeneration int64) (BootstrapResult, error) {
	if s.durable == nil {
		return BootstrapResult{}, errors.New("durable authentication repository is required")
	}
	owner, err := s.repository.OwnerByID(ctx, OwnerID)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("load owner: %w", err)
	}
	if owner.SetupState != SetupPasswordRequired {
		return BootstrapResult{}, ErrAlreadyConfigured
	}
	if expectedGeneration > 0 && owner.BootstrapGeneration != expectedGeneration {
		return BootstrapResult{}, ErrConflict
	}
	temporary, err := randomGroupedSecret()
	if err != nil {
		return BootstrapResult{}, err
	}
	now := s.now().UTC()
	expires := now.Add(BootstrapTTL)
	expected := owner.Revision
	owner.Revision++
	owner.BootstrapGeneration++
	owner.BootstrapHash = hashPurpose("bootstrap", temporary)
	owner.BootstrapExpiresAt = &expires
	owner.Grant = nil
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return BootstrapResult{}, fmt.Errorf("reissue bootstrap credential: %w", err)
	}
	s.record(AuditEvent{Action: "bootstrap_reissued", ActorID: owner.ID, Outcome: "completed"})
	return BootstrapResult{Username: owner.Username, TemporaryPassword: temporary, ExpiresAt: expires, Generation: owner.BootstrapGeneration}, nil
}

func (s *Service) Login(ctx context.Context, username, password string) (LoginResult, error) {
	owner, err := s.repository.OwnerByUsername(ctx, strings.TrimSpace(username))
	if err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	owner.PasswordFailures = recentFailures(owner.PasswordFailures, s.now().UTC())
	if len(owner.PasswordFailures) >= factorFailureLimit {
		s.record(AuditEvent{Action: "login", ActorID: owner.ID, Reason: "rate_limited", Outcome: "rejected"})
		return LoginResult{}, ErrRateLimited
	}
	if owner.SetupState == SetupPasswordRequired {
		result, bootstrapErr := s.consumeBootstrap(ctx, owner, password)
		if bootstrapErr != nil {
			s.recordPasswordFailure(ctx, owner)
			s.record(AuditEvent{Action: "login", ActorID: owner.ID, Reason: "invalid_password", Outcome: "rejected"})
		}
		return result, bootstrapErr
	}
	if owner.SetupState != SetupActive || !s.verifyPassword(ctx, owner.PasswordHash, password) {
		s.recordPasswordFailure(ctx, owner)
		s.record(AuditEvent{Action: "login", ActorID: owner.ID, Reason: "invalid_password", Outcome: "rejected"})
		return LoginResult{}, ErrInvalidCredentials
	}
	if owner.MFAEnabled() {
		owner.PasswordFailures = nil
		return s.createLoginChallenge(ctx, owner)
	}
	s.clearPasswordFailures(ctx, &owner)
	result, err := s.createSession(ctx, owner, s.now().UTC(), nil)
	if err == nil {
		s.record(AuditEvent{Action: "login", ActorID: owner.ID, Outcome: "completed"})
	}
	return result, err
}

func (s *Service) consumeBootstrap(ctx context.Context, owner Owner, temporary string) (LoginResult, error) {
	if s.durable == nil || owner.BootstrapExpiresAt == nil || !owner.BootstrapExpiresAt.After(s.now().UTC()) || !equalHash(owner.BootstrapHash, hashPurpose("bootstrap", temporary)) {
		return LoginResult{}, ErrInvalidCredentials
	}
	raw, err := randomToken()
	if err != nil {
		return LoginResult{}, err
	}
	now := s.now().UTC()
	expected := owner.Revision
	owner.Revision++
	owner.BootstrapHash = ""
	owner.BootstrapExpiresAt = nil
	owner.PasswordFailures = nil
	owner.Grant = &Grant{Hash: hashPurpose(string(GrantPasswordSetup), raw), Purpose: GrantPasswordSetup, ExpiresAt: now.Add(SetupGrantTTL), SecurityVersion: owner.SessionVersion, Generation: owner.BootstrapGeneration}
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	s.record(AuditEvent{Action: "bootstrap_consumed", ActorID: owner.ID, Outcome: "completed"})
	return LoginResult{NextAction: NextSetPassword, Owner: owner, GrantToken: raw, Expires: owner.Grant.ExpiresAt}, nil
}

func (s *Service) SetInitialPassword(ctx context.Context, grantToken, password, confirmation string) (LoginResult, error) {
	if password != confirmation {
		return LoginResult{}, fmt.Errorf("%w: passwords do not match", ErrInvalidInput)
	}
	if s.durable == nil {
		return LoginResult{}, errors.New("durable authentication repository is required")
	}
	if err := s.acquirePasswordSlot(ctx); err != nil {
		return LoginResult{}, err
	}
	passwordHash, err := s.hashPassword(password)
	s.releasePasswordSlot()
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: password: %v", ErrInvalidInput, err)
	}
	owner, err := s.repository.OwnerByID(ctx, OwnerID)
	if err != nil || owner.SetupState != SetupPasswordRequired || !validGrant(owner.Grant, GrantPasswordSetup, grantToken, s.now().UTC(), owner.SessionVersion) {
		return LoginResult{}, ErrInvalidCredentials
	}
	now := s.now().UTC()
	expected := owner.Revision
	owner.Revision++
	owner.PasswordHash = passwordHash
	owner.SetupState = SetupActive
	owner.SessionVersion++
	owner.Grant = nil
	owner.BootstrapHash = ""
	owner.BootstrapExpiresAt = nil
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	s.record(AuditEvent{Action: "password_activated", ActorID: owner.ID, Outcome: "completed"})
	// Security ordering: the one-use grant is consumed in the owner CAS before
	// session issuance. An unknown/failed session write grants no authority and
	// the consumed grant is never resurrected; the chosen password can log in.
	return s.createSession(ctx, owner, now, nil)
}

func (s *Service) createLoginChallenge(ctx context.Context, owner Owner) (LoginResult, error) {
	if s.durable == nil {
		return LoginResult{}, errors.New("durable authentication repository is required")
	}
	raw, err := randomToken()
	if err != nil {
		return LoginResult{}, err
	}
	now := s.now().UTC()
	expected := owner.Revision
	owner.Revision++
	owner.Grant = &Grant{Hash: hashPurpose(string(GrantLoginMFA), raw), Purpose: GrantLoginMFA, ExpiresAt: now.Add(LoginChallengeTTL), SecurityVersion: owner.SessionVersion, Generation: owner.MFA.Generation}
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return LoginResult{}, ErrConflict
	}
	s.record(AuditEvent{Action: "login_second_factor_required", ActorID: owner.ID, Outcome: "accepted"})
	return LoginResult{NextAction: NextVerifyMFA, Owner: owner, GrantToken: raw, Expires: owner.Grant.ExpiresAt}, nil
}

func (s *Service) CompleteLoginMFA(ctx context.Context, grantToken, factor string) (LoginResult, error) {
	owner, err := s.repository.OwnerByID(ctx, OwnerID)
	if err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	if owner.MFA == nil || !validGrant(owner.Grant, GrantLoginMFA, grantToken, s.now().UTC(), owner.SessionVersion) {
		return LoginResult{}, ErrLoginChallengeExpired
	}
	verifiedAt, err := s.consumeFactor(ctx, &owner, factor, true)
	if err != nil {
		s.record(AuditEvent{Action: "login_second_factor", ActorID: owner.ID, Reason: "invalid_or_replayed_factor", Outcome: "rejected"})
		return LoginResult{}, err
	}
	result, err := s.createSession(ctx, owner, verifiedAt, &verifiedAt)
	if err == nil {
		s.record(AuditEvent{Action: "login", ActorID: owner.ID, Outcome: "completed"})
	}
	return result, err
}

func (s *Service) AuthenticateRequest(ctx context.Context, request *http.Request) (Owner, error) {
	principal, err := s.AuthenticatePrincipal(ctx, request)
	if err != nil {
		return Owner{}, err
	}
	return principal.Owner, nil
}

func (s *Service) AuthenticatePrincipal(ctx context.Context, request *http.Request) (Principal, error) {
	cookie, err := request.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return Principal{}, ErrInvalidSession
	}
	now := s.now().UTC()
	session, err := s.repository.WebSessionByTokenHash(ctx, hashPurpose("web-session", cookie.Value), now)
	if err != nil || session.FullLoginAt.IsZero() {
		return Principal{}, ErrInvalidSession
	}
	owner, err := s.repository.OwnerByID(ctx, session.OwnerID)
	if err != nil || owner.SetupState != SetupActive || session.SessionVersion != owner.SessionVersion {
		return Principal{}, ErrInvalidSession
	}
	principal := principalFor(owner, session, now)
	if principal.MFARequired {
		return principal, ErrMFARequired
	}
	return principal, nil
}

func (s *Service) PrincipalForMe(ctx context.Context, request *http.Request) (Principal, error) {
	principal, err := s.AuthenticatePrincipal(ctx, request)
	if errors.Is(err, ErrMFARequired) {
		return principal, nil
	}
	if errors.Is(err, ErrInvalidSession) {
		owner, ownerErr := s.repository.OwnerByID(ctx, OwnerID)
		if ownerErr != nil {
			return Principal{}, err
		}
		if cookie, cookieErr := request.Cookie(SetupCookieName); cookieErr == nil && validGrant(owner.Grant, GrantPasswordSetup, cookie.Value, s.now().UTC(), owner.SessionVersion) {
			return Principal{Type: CredentialPasswordSetup, Owner: owner}, nil
		}
		if cookie, cookieErr := request.Cookie(MFAChallengeCookieName); cookieErr == nil && owner.MFA != nil && validGrant(owner.Grant, GrantLoginMFA, cookie.Value, s.now().UTC(), owner.SessionVersion) {
			return Principal{Type: CredentialLoginMFA, Owner: owner, MFAEnabled: true, MFARequired: true}, nil
		}
	}
	return principal, err
}

func principalFor(owner Owner, session WebSession, now time.Time) Principal {
	p := Principal{Type: CredentialBrowser, Owner: owner, Session: &session, MFAEnabled: owner.MFAEnabled(), SessionExpiry: &session.ExpiresAt}
	recentBase := session.PasswordVerifiedAt
	if owner.MFAEnabled() {
		if session.MFAVerifiedAt == nil || session.FactorGeneration != owner.MFA.Generation {
			p.MFARequired = true
		} else {
			recheck := session.MFAVerifiedAt.Add(MFARecheckTTL)
			p.RecheckAt = &recheck
			p.MFARequired = !recheck.After(now)
			if session.MFAVerifiedAt.Before(recentBase) {
				recentBase = *session.MFAVerifiedAt
			}
		}
	}
	recent := recentBase.Add(RecentAuthTTL)
	p.RecentUntil = &recent
	tokenActionUntil := recent
	if owner.MFAEnabled() && !p.MFARequired {
		tokenActionUntil = session.MFAVerifiedAt.Add(RecentAuthTTL)
	}
	p.TokenActionUntil = &tokenActionUntil
	return p
}

func (s *Service) RequireRecent(principal Principal) error {
	if principal.RecentUntil == nil || !principal.RecentUntil.After(s.now().UTC()) {
		return ErrRecentAuthRequired
	}
	return nil
}

// RequireTokenActionFresh permits factor-only confirmation for token issuance.
// Other sensitive actions retain RequireRecent's password-and-factor policy.
func (s *Service) RequireTokenActionFresh(principal Principal) error {
	now := s.now().UTC()
	if principal.Type != CredentialBrowser || principal.Session == nil || !principal.Session.ExpiresAt.After(now) {
		return ErrInvalidSession
	}
	if principal.Owner.MFA == nil {
		return s.RequireRecent(principal)
	}
	if principal.MFARequired || principal.Session.FactorGeneration != principal.Owner.MFA.Generation || principal.Session.MFAVerifiedAt == nil {
		return ErrMFARequired
	}
	if !principal.Session.MFAVerifiedAt.Add(RecentAuthTTL).After(now) {
		return ErrRecentAuthRequired
	}
	return nil
}

func (s *Service) Recheck(ctx context.Context, request *http.Request, factor string) (LoginResult, error) {
	principal, err := s.PrincipalForMe(ctx, request)
	if err != nil || principal.Session == nil || principal.Owner.MFA == nil {
		return LoginResult{}, ErrInvalidSession
	}
	owner := principal.Owner
	verifiedAt, err := s.consumeFactor(ctx, &owner, factor, false)
	if err != nil {
		s.record(AuditEvent{Action: "mfa_recheck", ActorID: owner.ID, Reason: "invalid_or_replayed_factor", Outcome: "rejected"})
		return LoginResult{}, err
	}
	result, err := s.rotateSession(ctx, *principal.Session, owner, principal.Session.PasswordVerifiedAt, &verifiedAt)
	if err == nil {
		s.record(AuditEvent{Action: "mfa_recheck_completed", ActorID: owner.ID, Outcome: "completed"})
	}
	return result, err
}

func (s *Service) VerifyFresh(ctx context.Context, request *http.Request, password, factor string) (LoginResult, error) {
	principal, err := s.PrincipalForMe(ctx, request)
	if err != nil || principal.Session == nil {
		s.record(AuditEvent{Action: "fresh_authentication", Reason: "invalid_session", Outcome: "rejected"})
		return LoginResult{}, ErrInvalidSession
	}
	now := s.now().UTC()
	owner := principal.Owner
	owner.PasswordFailures = recentFailures(owner.PasswordFailures, now)
	if len(owner.PasswordFailures) >= factorFailureLimit {
		s.record(AuditEvent{Action: "fresh_authentication", ActorID: owner.ID, Reason: "rate_limited", Outcome: "rejected"})
		return LoginResult{}, ErrRateLimited
	}
	if !s.verifyPassword(ctx, owner.PasswordHash, password) {
		s.recordPasswordFailure(ctx, owner)
		s.record(AuditEvent{Action: "fresh_authentication", ActorID: owner.ID, Reason: "invalid_password", Outcome: "rejected"})
		return LoginResult{}, ErrInvalidCredentials
	}
	s.clearPasswordFailures(ctx, &owner)
	var mfaAt *time.Time
	if owner.MFA != nil {
		verified, factorErr := s.consumeFactor(ctx, &owner, factor, false)
		if factorErr != nil {
			s.record(AuditEvent{Action: "fresh_authentication", ActorID: owner.ID, Reason: "invalid_or_replayed_factor", Outcome: "rejected"})
			return LoginResult{}, factorErr
		}
		mfaAt = &verified
	}
	return s.rotateSession(ctx, *principal.Session, owner, now, mfaAt)
}

func (s *Service) BeginMFASetup(ctx context.Context, principal Principal) (MFASetupResult, error) {
	if s.durable == nil || s.cipher == nil {
		return MFASetupResult{}, errors.New("MFA encryption is unavailable")
	}
	if s.RequireRecent(principal) != nil {
		return MFASetupResult{}, ErrRecentAuthRequired
	}
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "Pandbox", AccountName: principal.Owner.Username, Period: 30, SecretSize: 20, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		return MFASetupResult{}, fmt.Errorf("generate TOTP secret: %w", err)
	}
	owner := principal.Owner
	generation := int64(1)
	if owner.MFA != nil {
		generation = owner.MFA.Generation + 1
	}
	if owner.PendingMFA != nil {
		generation = max(generation, owner.PendingMFA.Generation+1)
	}
	ciphertext, err := s.cipher.Seal([]byte(key.Secret()), mfaAAD(owner.ID, "pending", generation))
	if err != nil {
		return MFASetupResult{}, err
	}
	now := s.now().UTC()
	expected := owner.Revision
	owner.Revision++
	owner.PendingMFA = &PendingMFA{Ciphertext: ciphertext, Generation: generation, ExpiresAt: now.Add(PendingMFATTL)}
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return MFASetupResult{}, ErrConflict
	}
	s.record(AuditEvent{Action: "mfa_setup_started", ActorID: owner.ID, Outcome: "accepted"})
	image, err := key.Image(256, 256)
	if err != nil {
		return MFASetupResult{}, fmt.Errorf("render TOTP QR: %w", err)
	}
	var qr bytes.Buffer
	if err := png.Encode(&qr, image); err != nil {
		return MFASetupResult{}, fmt.Errorf("encode TOTP QR: %w", err)
	}
	return MFASetupResult{OTPAuthURI: key.URL(), ManualKey: key.Secret(), QRCodePNG: qr.Bytes()}, nil
}

func (s *Service) ConfirmMFASetup(ctx context.Context, principal Principal, code string) (MFAActivationResult, error) {
	if s.durable == nil || s.cipher == nil || principal.Session == nil {
		return MFAActivationResult{}, ErrInvalidCredentials
	}
	owner, loadErr := s.repository.OwnerByID(ctx, principal.Owner.ID)
	if loadErr != nil || owner.SessionVersion != principal.Session.SessionVersion || owner.PendingMFA == nil || !owner.PendingMFA.ExpiresAt.After(s.now().UTC()) {
		return MFAActivationResult{}, ErrInvalidCredentials
	}
	secret, err := s.cipher.Open(owner.PendingMFA.Ciphertext, mfaAAD(owner.ID, "pending", owner.PendingMFA.Generation))
	if err != nil {
		return MFAActivationResult{}, ErrInvalidCredentials
	}
	step, ok := validTOTPStep(string(secret), code, s.now().UTC())
	if !ok {
		s.recordFactorFailure(ctx, owner)
		return MFAActivationResult{}, ErrInvalidCredentials
	}
	codes, hashes, err := recoveryCodes()
	if err != nil {
		return MFAActivationResult{}, err
	}
	activeCipher, err := s.cipher.Seal(secret, mfaAAD(owner.ID, "active", owner.PendingMFA.Generation))
	if err != nil {
		return MFAActivationResult{}, err
	}
	now := s.now().UTC()
	expected := owner.Revision
	owner.Revision++
	owner.SessionVersion++
	owner.MFA = &ActiveMFA{Ciphertext: activeCipher, Generation: owner.PendingMFA.Generation, LastAcceptedStep: step, RecoveryHashes: hashes, EnabledAt: now, RecoveryCodesGeneratedAt: now}
	owner.PendingMFA = nil
	owner.FactorFailures = nil
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return MFAActivationResult{}, ErrConflict
	}
	s.record(AuditEvent{Action: "mfa_enabled", ActorID: owner.ID, Outcome: "completed"})
	login, err := s.createSession(ctx, owner, now, &now)
	return MFAActivationResult{RecoveryCodes: codes, LoginResult: login}, err
}

func (s *Service) RegenerateRecoveryCodes(ctx context.Context, principal Principal) (MFAActivationResult, error) {
	if s.durable == nil || principal.Owner.MFA == nil || s.RequireRecent(principal) != nil {
		return MFAActivationResult{}, ErrRecentAuthRequired
	}
	codes, hashes, err := recoveryCodes()
	if err != nil {
		return MFAActivationResult{}, err
	}
	owner := principal.Owner
	expected := owner.Revision
	owner.Revision++
	owner.MFA.RecoveryHashes = hashes
	now := s.now().UTC()
	owner.MFA.RecoveryCodesGeneratedAt = now
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return MFAActivationResult{}, ErrConflict
	}
	s.recordRecoveryCodes("recovery_codes_regenerated", owner.ID)
	return MFAActivationResult{RecoveryCodes: codes, LoginResult: LoginResult{Owner: owner}}, nil
}

func (s *Service) DisableMFA(ctx context.Context, principal Principal) (LoginResult, error) {
	if s.durable == nil || principal.Owner.MFA == nil || s.RequireRecent(principal) != nil {
		return LoginResult{}, ErrRecentAuthRequired
	}
	now := s.now().UTC()
	owner := principal.Owner
	expected := owner.Revision
	owner.Revision++
	owner.SessionVersion++
	owner.MFA = nil
	owner.PendingMFA = nil
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return LoginResult{}, ErrConflict
	}
	s.record(AuditEvent{Action: "mfa_disabled", ActorID: owner.ID, Outcome: "completed"})
	return s.createSession(ctx, owner, now, nil)
}

func (s *Service) ChangePassword(ctx context.Context, principal Principal, password, confirmation string) (LoginResult, error) {
	if password != confirmation {
		return LoginResult{}, fmt.Errorf("%w: passwords do not match", ErrInvalidInput)
	}
	if s.durable == nil || principal.Session == nil || s.RequireRecent(principal) != nil {
		return LoginResult{}, ErrRecentAuthRequired
	}
	if err := s.acquirePasswordSlot(ctx); err != nil {
		return LoginResult{}, err
	}
	passwordHash, err := s.hashPassword(password)
	s.releasePasswordSlot()
	if err != nil {
		return LoginResult{}, fmt.Errorf("%w: password: %v", ErrInvalidInput, err)
	}
	now := s.now().UTC()
	owner := principal.Owner
	expected := owner.Revision
	owner.Revision++
	owner.SessionVersion++
	owner.PasswordHash = passwordHash
	owner.Grant = nil
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
		return LoginResult{}, ErrConflict
	}
	s.record(AuditEvent{Action: "password_changed", ActorID: owner.ID, Outcome: "completed"})
	var mfaAt *time.Time
	if owner.MFA != nil {
		mfaAt = &now
	}
	return s.createSession(ctx, owner, now, mfaAt)
}

func (s *Service) consumeFactor(ctx context.Context, owner *Owner, value string, consumeGrant bool) (time.Time, error) {
	if s.durable == nil || s.cipher == nil || owner.MFA == nil {
		return time.Time{}, ErrInvalidCredentials
	}
	now := s.now().UTC()
	owner.FactorFailures = recentFailures(owner.FactorFailures, now)
	if len(owner.FactorFailures) >= factorFailureLimit {
		return time.Time{}, ErrRateLimited
	}
	expected := owner.Revision
	accepted, recoveryUsed := s.matchFactor(owner, value, factorAny, now)
	if !accepted {
		s.recordFactorFailure(ctx, *owner)
		return time.Time{}, ErrInvalidCredentials
	}
	owner.Revision++
	if consumeGrant {
		owner.Grant = nil
	}
	owner.FactorFailures = nil
	owner.MFA.LastUsedAt = &now
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, *owner); err != nil {
		return time.Time{}, ErrInvalidCredentials
	}
	s.recordFactor(owner.ID, recoveryUsed)
	return now, nil
}

type factorKind int

const (
	factorAny factorKind = iota
	factorTOTP
	factorRecovery
)

// matchFactor accepts value as the given kind of second factor and applies
// its single use to owner.MFA in memory: a newer TOTP step or the removal of
// one recovery code. The caller persists that with one owner CAS.
func (s *Service) matchFactor(owner *Owner, value string, kind factorKind, now time.Time) (accepted, recoveryUsed bool) {
	if kind != factorRecovery {
		secret, err := s.cipher.Open(owner.MFA.Ciphertext, mfaAAD(owner.ID, "active", owner.MFA.Generation))
		if err == nil {
			if step, ok := validTOTPStep(string(secret), value, now); ok && step > owner.MFA.LastAcceptedStep {
				owner.MFA.LastAcceptedStep = step
				return true, false
			}
		}
	}
	if kind != factorTOTP {
		candidate := hashPurpose("recovery", normalizeRecovery(value))
		for index, hash := range owner.MFA.RecoveryHashes {
			if equalHash(hash, candidate) {
				owner.MFA.RecoveryHashes = append(owner.MFA.RecoveryHashes[:index:index], owner.MFA.RecoveryHashes[index+1:]...)
				return true, true
			}
		}
	}
	return false, false
}

func (s *Service) recordFactorFailure(ctx context.Context, owner Owner) {
	s.recordFailure(ctx, owner, true)
}

func (s *Service) recordPasswordFailure(ctx context.Context, owner Owner) {
	s.recordFailure(ctx, owner, false)
}

func (s *Service) recordFailure(ctx context.Context, owner Owner, factor bool) {
	if s.durable == nil {
		return
	}
	// A failed attempt must consume durable budget even when several requests race.
	// Retry the single-document CAS instead of treating a conflict as a free try.
	for attempt := 0; attempt < factorFailureLimit+1; attempt++ {
		now := s.now().UTC()
		if attempt > 0 {
			current, err := s.repository.OwnerByID(ctx, owner.ID)
			if err != nil {
				return
			}
			owner = current
		}
		expected := owner.Revision
		owner.Revision++
		failures := &owner.PasswordFailures
		if factor {
			failures = &owner.FactorFailures
		}
		*failures = append(recentFailures(*failures, now), now)
		owner.UpdatedAt = now
		if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err == nil {
			return
		} else if !errors.Is(err, ErrConflict) {
			return
		}
	}
}

func (s *Service) clearPasswordFailures(ctx context.Context, owner *Owner) {
	if s.durable == nil || len(owner.PasswordFailures) == 0 {
		return
	}
	expected := owner.Revision
	owner.Revision++
	owner.PasswordFailures = nil
	owner.UpdatedAt = s.now().UTC()
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, *owner); err != nil {
		owner.Revision = expected
	}
}

func (s *Service) Logout(ctx context.Context, request *http.Request) error {
	cookie, err := request.Cookie(SessionCookieName)
	if err == nil {
		err = s.repository.DeleteWebSession(ctx, hashPurpose("web-session", cookie.Value))
		if err == nil {
			s.record(AuditEvent{Action: "session_revoked", Outcome: "completed"})
		}
		return err
	}
	if s.durable == nil {
		return nil
	}
	owner, err := s.repository.OwnerByID(ctx, OwnerID)
	if err != nil || owner.Grant == nil {
		return nil
	}
	matched := false
	if limited, cookieErr := request.Cookie(SetupCookieName); cookieErr == nil {
		matched = validGrant(owner.Grant, GrantPasswordSetup, limited.Value, s.now().UTC(), owner.SessionVersion)
	}
	if limited, cookieErr := request.Cookie(MFAChallengeCookieName); cookieErr == nil {
		matched = matched || validGrant(owner.Grant, GrantLoginMFA, limited.Value, s.now().UTC(), owner.SessionVersion)
	}
	if !matched {
		return nil
	}
	expected := owner.Revision
	owner.Revision++
	owner.Grant = nil
	owner.UpdatedAt = s.now().UTC()
	return s.durable.ReplaceOwnerCAS(ctx, expected, owner)
}

func (s *Service) SessionVersion(ctx context.Context, ownerID string) (int64, error) {
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	if err != nil {
		return 0, fmt.Errorf("read owner session version: %w", err)
	}
	if owner.SetupState != SetupActive {
		return 0, ErrInvalidSession
	}
	return owner.SessionVersion, nil
}

func (s *Service) ResetPassword(ctx context.Context, password string) error {
	if err := s.acquirePasswordSlot(ctx); err != nil {
		return err
	}
	passwordHash, err := s.hashPassword(password)
	s.releasePasswordSlot()
	if err != nil {
		return fmt.Errorf("%w: password: %v", ErrInvalidInput, err)
	}
	owner, err := s.repository.OwnerByID(ctx, OwnerID)
	if err != nil || owner.SetupState != SetupActive {
		return ErrSetupRequired
	}
	now := s.now().UTC()
	if s.durable != nil {
		expected := owner.Revision
		owner.Revision++
		owner.SessionVersion++
		owner.PasswordHash = passwordHash
		owner.Grant = nil
		owner.UpdatedAt = now
		if err := s.durable.ReplaceOwnerCAS(ctx, expected, owner); err != nil {
			return err
		}
	} else if err := s.repository.ResetOwnerPassword(ctx, owner.ID, passwordHash, now); err != nil {
		return err
	}
	return s.repository.DeleteWebSessionsForOwner(ctx, owner.ID)
}

func (s *Service) CreateServiceToken(ctx context.Context, name string, scopes []string) (ServiceToken, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return ServiceToken{}, "", fmt.Errorf("%w: service token name", ErrInvalidInput)
	}
	scopes, err := normalizeScopes(scopes)
	if err != nil {
		return ServiceToken{}, "", err
	}
	raw, err := randomToken()
	if err != nil {
		return ServiceToken{}, "", err
	}
	id, err := randomID(16)
	if err != nil {
		return ServiceToken{}, "", err
	}
	record := ServiceToken{ID: id, Name: name, TokenHash: hashServiceToken(raw), Scopes: scopes, CreatedAt: s.now().UTC()}
	if err := s.serviceTokensWritten(s.repository.CreateServiceToken(ctx, record)); err != nil {
		return ServiceToken{}, "", fmt.Errorf("create service token: %w", err)
	}
	return record, raw, nil
}

func (s *Service) AuthenticateService(ctx context.Context, rawToken, requiredScope string) (ServiceToken, error) {
	record, err := s.repository.ServiceTokenByHash(ctx, hashServiceToken(strings.TrimSpace(rawToken)))
	if err != nil {
		// Builds between the auth feature introduction and this compatibility
		// fix issued purpose-prefixed hashes. Accept both storage generations;
		// neither form grants browser/account authority.
		record, err = s.repository.ServiceTokenByHash(ctx, hashPurpose("service-token", strings.TrimSpace(rawToken)))
	}
	if err != nil || record.RevokedAt != nil {
		return ServiceToken{}, ErrInvalidCredentials
	}
	for _, scope := range record.Scopes {
		if scope == requiredScope || scope == "*" {
			if err := s.repository.TouchServiceToken(ctx, record.ID, s.now().UTC()); err != nil {
				return ServiceToken{}, fmt.Errorf("record service-token use: %w", err)
			}
			return record, nil
		}
	}
	return ServiceToken{}, ErrInvalidCredentials
}

func (s *Service) ListServiceTokens(ctx context.Context) ([]ServiceToken, error) {
	return s.repository.ListServiceTokens(ctx)
}
func (s *Service) RevokeServiceToken(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("service token ID is required")
	}
	return s.serviceTokensWritten(s.repository.RevokeServiceToken(ctx, id, s.now().UTC()))
}

func (s *Service) verifyPassword(ctx context.Context, hash, password string) bool {
	if hash == "" || s.acquirePasswordSlot(ctx) != nil {
		return false
	}
	valid := s.verifyPasswordHash(hash, password)
	s.releasePasswordSlot()
	return valid
}

func (s *Service) acquirePasswordSlot(ctx context.Context) error {
	select {
	case s.passwordSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *Service) releasePasswordSlot() { <-s.passwordSlots }

func (s *Service) createSession(ctx context.Context, owner Owner, passwordAt time.Time, mfaAt *time.Time) (LoginResult, error) {
	raw, err := randomToken()
	if err != nil {
		return LoginResult{}, err
	}
	id, err := randomID(16)
	if err != nil {
		return LoginResult{}, err
	}
	now := s.now().UTC()
	ttl := PasswordSessionTTL
	factorGeneration := int64(0)
	if owner.MFA != nil {
		ttl = MFASessionTTL
		factorGeneration = owner.MFA.Generation
	}
	expires := now.Add(ttl)
	session := WebSession{ID: id, OwnerID: owner.ID, TokenHash: hashPurpose("web-session", raw), SessionVersion: owner.SessionVersion, FactorGeneration: factorGeneration, CreatedAt: now, FullLoginAt: now, PasswordVerifiedAt: passwordAt, MFAVerifiedAt: mfaAt, ExpiresAt: expires}
	if err := s.repository.CreateWebSession(ctx, session); err != nil {
		return LoginResult{}, fmt.Errorf("create web session: %w", err)
	}
	s.record(AuditEvent{Action: "session_issued", ActorID: owner.ID, Outcome: "completed"})
	return LoginResult{NextAction: NextAuthenticated, Owner: owner, Token: raw, Expires: expires}, nil
}

func (s *Service) rotateSession(ctx context.Context, old WebSession, owner Owner, passwordAt time.Time, mfaAt *time.Time) (LoginResult, error) {
	if s.durable == nil {
		return LoginResult{}, errors.New("durable authentication repository is required")
	}
	raw, err := randomToken()
	if err != nil {
		return LoginResult{}, err
	}
	// Elevating an existing browser rotates its bearer value but never moves the
	// original absolute lifetime. In particular, daily MFA rechecks must not
	// turn a 30-day session into a sliding session.
	session := WebSession{
		ID: old.ID, OwnerID: owner.ID, TokenHash: hashPurpose("web-session", raw),
		SessionVersion: owner.SessionVersion, FactorGeneration: old.FactorGeneration,
		CreatedAt: s.now().UTC(), FullLoginAt: old.FullLoginAt,
		PasswordVerifiedAt: passwordAt, MFAVerifiedAt: mfaAt, ExpiresAt: old.ExpiresAt,
	}
	if owner.MFA != nil {
		session.FactorGeneration = owner.MFA.Generation
	}
	if err := s.durable.RotateWebSession(ctx, old.TokenHash, session); err != nil {
		return LoginResult{}, fmt.Errorf("rotate web session: %w", err)
	}
	result := LoginResult{NextAction: NextAuthenticated, Owner: owner, Token: raw, Expires: old.ExpiresAt}
	return result, nil
}

func validGrant(grant *Grant, purpose GrantPurpose, raw string, now time.Time, version int64) bool {
	return grant != nil && grant.Purpose == purpose && grant.SecurityVersion == version && grant.ExpiresAt.After(now) && equalHash(grant.Hash, hashPurpose(string(purpose), raw))
}

func validTOTPStep(secret, code string, now time.Time) (int64, bool) {
	code = strings.TrimSpace(code)
	for delta := int64(-1); delta <= 1; delta++ {
		step := now.Unix()/30 + delta
		candidate, err := totp.GenerateCodeCustom(secret, time.Unix(step*30, 0), totp.ValidateOpts{Period: 30, Skew: 0, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err == nil && subtle.ConstantTimeCompare([]byte(candidate), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

func recoveryCodes() ([]string, []string, error) {
	codes := make([]string, 10)
	hashes := make([]string, 10)
	for i := range codes {
		code, err := randomGroupedSecret()
		if err != nil {
			return nil, nil, err
		}
		codes[i] = code
		hashes[i] = hashPurpose("recovery", normalizeRecovery(code))
	}
	return codes, hashes, nil
}
func normalizeRecovery(value string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), "-", ""))
}
func mfaAAD(ownerID, purpose string, generation int64) []byte {
	return []byte(fmt.Sprintf("pandbox:mfa:%s:%s:%d", ownerID, purpose, generation))
}
func recentFailures(values []time.Time, now time.Time) []time.Time {
	result := values[:0]
	threshold := now.Add(-factorFailureWindow)
	for _, value := range values {
		if value.After(threshold) {
			result = append(result, value)
		}
	}
	return result
}

var allowedScopes = map[string]struct{}{"repositories:read": {}, "sessions:read": {}, "sessions:write": {}, "executions:read": {}, "executions:write": {}, "terminals:read": {}, "terminals:write": {}, "resources:read": {}}

func normalizeScopes(scopes []string) ([]string, error) {
	seen := map[string]struct{}{}
	result := []string{}
	for _, scope := range scopes {
		scope = strings.TrimSpace(scope)
		if _, ok := allowedScopes[scope]; !ok {
			return nil, fmt.Errorf("%w: service-token scope", ErrInvalidInput)
		}
		if _, ok := seen[scope]; !ok {
			seen[scope] = struct{}{}
			result = append(result, scope)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%w: service-token scopes", ErrInvalidInput)
	}
	sort.Strings(result)
	return result, nil
}
func randomID(size int) (string, error) {
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}
func randomToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
func randomGroupedSecret() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	hexValue := hex.EncodeToString(raw)
	return strings.Join([]string{hexValue[0:8], hexValue[8:16], hexValue[16:24], hexValue[24:32]}, "-"), nil
}
func hashPurpose(purpose, token string) string {
	sum := sha256.Sum256([]byte("pandbox:" + purpose + ":" + token))
	return hex.EncodeToString(sum[:])
}
func hashServiceToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
func hashToken(token string) string { return hashPurpose("web-session", token) }
func equalHash(left, right string) bool {
	return len(left) == len(right) && subtle.ConstantTimeCompare([]byte(left), []byte(right)) == 1
}
