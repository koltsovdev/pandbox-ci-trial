package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Mobile device credentials are a separate kind of bearer: their own wire
// family, hash domain, collection and checks. They are issued only to an
// owner with an active second factor after verifying the password and
// one factor, and live a fixed MobileDeviceTTL without renewal.
const (
	MobileTokenPrefix     = "pbm1."
	MobileDeviceTTL       = 30 * 24 * time.Hour
	MobileLastUsedPeriod  = 10 * time.Minute
	mobileTouchTimeout    = 2 * time.Second
	mobileLoginAttempts   = 2
	mobileRevokeAttempts  = 5
	mobileDeviceIDBytes   = 16
	mobileSecretLength    = 43 // base64url of 32 random bytes
	maxMobileUsername     = 256
	maxMobilePassword     = 1024
	maxMobileRecoveryCode = 64
	maxMobileDeviceName   = 64
)

type MobilePlatform string

const (
	MobilePlatformIOS   MobilePlatform = "ios"
	MobilePlatformMacOS MobilePlatform = "macos"
)

type MobileFactorKind string

const (
	MobileFactorTOTP     MobileFactorKind = "totp"
	MobileFactorRecovery MobileFactorKind = "recovery"
)

type MobileRevocation string

const (
	MobileRevokedSelf  MobileRevocation = "self"
	MobileRevokedOwner MobileRevocation = "owner"
)

// MobileDevice is the stored record of one signed-in device. Only a
// domain-separated hash of its bearer secret is kept. The JSON form is the
// user-facing summary; security state never crosses the API boundary.
type MobileDevice struct {
	ID               string           `bson:"_id" json:"id"`
	OwnerID          string           `bson:"owner_id" json:"-"`
	Name             string           `bson:"name" json:"name"`
	Platform         MobilePlatform   `bson:"platform" json:"platform"`
	Model            string           `bson:"model,omitempty" json:"-"`
	OSVersion        string           `bson:"os_version,omitempty" json:"-"`
	AppVersion       string           `bson:"app_version,omitempty" json:"-"`
	TokenHash        string           `bson:"token_hash" json:"-"`
	SessionVersion   int64            `bson:"session_version" json:"-"`
	FactorGeneration int64            `bson:"factor_generation" json:"-"`
	DeviceEpoch      string           `bson:"device_epoch" json:"-"`
	FactorKind       MobileFactorKind `bson:"factor_kind" json:"-"`
	CreatedAt        time.Time        `bson:"created_at" json:"created_at"`
	ExpiresAt        time.Time        `bson:"expires_at" json:"expires_at"`
	LastUsedAt       *time.Time       `bson:"last_used_at,omitempty" json:"last_used_at,omitempty"`
	RevokedAt        *time.Time       `bson:"revoked_at,omitempty" json:"-"`
	RevokedReason    MobileRevocation `bson:"revoked_reason,omitempty" json:"-"`
}

// MobileDeviceRepository stores mobile devices. A missing record is reported
// as ErrNotFound; every other error is a storage failure.
type MobileDeviceRepository interface {
	CreateMobileDevice(context.Context, MobileDevice) error
	MobileDeviceByID(context.Context, string) (MobileDevice, error)
	// MobileDevicesForOwner lists unrevoked devices that expire after now.
	MobileDevicesForOwner(ctx context.Context, ownerID string, now time.Time) ([]MobileDevice, error)
	// RevokeMobileDevice marks an unrevoked device of the owner revoked; an
	// absent or already revoked device is not an error.
	RevokeMobileDevice(ctx context.Context, ownerID, id string, at time.Time, reason MobileRevocation) error
	// TouchMobileDevice sets last_used_at to now only for an unrevoked,
	// unexpired device whose last use is absent or before staleBefore.
	TouchMobileDevice(ctx context.Context, id string, now, staleBefore time.Time) error
}

// MobileInvalidReason tells a token holder why the token stopped working.
// It is best effort: once storage cleanup removed a record the reason is
// invalid, and the client relies on the 401 itself.
type MobileInvalidReason string

const (
	MobileInvalid            MobileInvalidReason = "invalid"
	MobileExpired            MobileInvalidReason = "expired"
	MobileRevoked            MobileInvalidReason = "revoked"
	MobileCredentialsChanged MobileInvalidReason = "credentials_changed"
)

// MobileAuthError is a definite rejection of a mobile token. It matches
// ErrInvalidSession; storage failures never produce it.
type MobileAuthError struct{ Reason MobileInvalidReason }

func (e *MobileAuthError) Error() string {
	return "mobile device credential is not valid: " + string(e.Reason)
}
func (e *MobileAuthError) Unwrap() error { return ErrInvalidSession }

func mobileRejected(reason MobileInvalidReason) error { return &MobileAuthError{Reason: reason} }

var errMobileUnavailable = errors.New("mobile device storage is unavailable")

// IsMobileToken reports whether a bearer value belongs to the mobile family.
// The family is decided by the prefix alone; a value of the family that is
// malformed is rejected as a mobile token and never tried as another kind.
func IsMobileToken(raw string) bool { return strings.HasPrefix(raw, MobileTokenPrefix) }

// WellFormedMobileToken reports whether raw has the exact shape of a mobile
// token. It reads nothing; whether the token is valid is AuthenticateMobile's.
func WellFormedMobileToken(raw string) bool {
	_, _, ok := parseMobileToken(raw)
	return ok
}

func formatMobileToken(id, secret string) string { return MobileTokenPrefix + id + "." + secret }

func parseMobileToken(raw string) (id, secret string, ok bool) {
	rest, found := strings.CutPrefix(raw, MobileTokenPrefix)
	if !found {
		return "", "", false
	}
	id, secret, found = strings.Cut(rest, ".")
	if !found || len(id) != 2*mobileDeviceIDBytes || len(secret) != mobileSecretLength {
		return "", "", false
	}
	for _, r := range id {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
			return "", "", false
		}
	}
	for _, r := range secret {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || r == '-' || r == '_') {
			return "", "", false
		}
	}
	return id, secret, true
}

func mobileTokenHash(id, secret string) string { return hashPurpose("mobile-device", id+":"+secret) }

// MobileLoginInput carries the sign-in secrets. They never serialize, and
// fmt and slog show only the non-secret fields.
type MobileLoginInput struct {
	Username     string         `json:"username"`
	Password     string         `json:"-"`
	Code         string         `json:"-"`
	RecoveryCode string         `json:"-"`
	DeviceName   string         `json:"device_name"`
	Platform     MobilePlatform `json:"device_platform"`
	Model        string         `json:"model,omitempty"`
	OSVersion    string         `json:"os_version,omitempty"`
	AppVersion   string         `json:"app_version,omitempty"`
}

func (i MobileLoginInput) String() string {
	return fmt.Sprintf("MobileLoginInput{Username:%q DeviceName:%q Platform:%q}", i.Username, i.DeviceName, i.Platform)
}
func (i MobileLoginInput) GoString() string { return i.String() }
func (i MobileLoginInput) LogValue() slog.Value {
	return slog.GroupValue(slog.String("username", i.Username), slog.String("device_name", i.DeviceName), slog.String("device_platform", string(i.Platform)))
}

// MobileLoginResult holds the issued bearer value. The token and the owner
// record never serialize from here; the HTTP layer returns the token through
// its own response type. fmt and slog show only the device summary.
type MobileLoginResult struct {
	Token  string       `json:"-"`
	Device MobileDevice `json:"device"`
	Owner  Owner        `json:"-"`
}

func (r MobileLoginResult) String() string {
	return "MobileLoginResult{Device:" + r.Device.String() + "}"
}
func (r MobileLoginResult) GoString() string     { return r.String() }
func (r MobileLoginResult) LogValue() slog.Value { return r.Device.LogValue() }

// String, GoString and LogValue leave out the token hash and the security
// state of a device.
func (d MobileDevice) String() string {
	return fmt.Sprintf("MobileDevice{ID:%s Name:%q Platform:%s CreatedAt:%s ExpiresAt:%s}", d.ID, d.Name, d.Platform,
		d.CreatedAt.Format(time.RFC3339), d.ExpiresAt.Format(time.RFC3339))
}
func (d MobileDevice) GoString() string { return d.String() }
func (d MobileDevice) LogValue() slog.Value {
	return slog.GroupValue(slog.String("device_id", d.ID), slog.String("device_platform", string(d.Platform)))
}

type mobileLogin struct {
	username, password string
	device             mobileDeviceInfo
}

// Validate checks only the shape of a one-step sign-in.
func (input MobileLoginInput) Validate() error {
	if _, err := input.validatePasswordStep(); err != nil {
		return err
	}
	_, _, err := mobileFactor(input.Code, input.RecoveryCode)
	return err
}

func (input MobileLoginInput) validatePasswordStep() (mobileLogin, error) {
	username := strings.TrimSpace(input.Username)
	if username == "" || len(username) > maxMobileUsername || input.Password == "" || len(input.Password) > maxMobilePassword {
		return mobileLogin{}, ErrInvalidInput
	}
	name, ok := validDeviceName(input.DeviceName)
	if !ok || (input.Platform != MobilePlatformIOS && input.Platform != MobilePlatformMacOS) {
		return mobileLogin{}, ErrInvalidInput
	}
	device := mobileDeviceInfo{Name: name, Platform: input.Platform,
		Model: input.Model, OSVersion: input.OSVersion, AppVersion: input.AppVersion}
	for _, field := range []*string{&device.Model, &device.OSVersion, &device.AppVersion} {
		if *field != "" {
			*field, ok = validDeviceName(*field)
			if !ok {
				return mobileLogin{}, ErrInvalidInput
			}
		}
	}
	return mobileLogin{username: username, password: input.Password, device: device}, nil
}

func mobileFactor(code, recovery string) (string, factorKind, error) {
	code, recovery = strings.TrimSpace(code), strings.TrimSpace(recovery)
	switch {
	case len(code) == 6 && strings.Trim(code, "0123456789") == "" && recovery == "":
		return code, factorTOTP, nil
	case recovery != "" && len(recovery) <= maxMobileRecoveryCode && code == "":
		return recovery, factorRecovery, nil
	default:
		return "", factorAny, ErrInvalidInput
	}
}

func validDeviceName(value string) (string, bool) {
	name := strings.TrimSpace(value)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxMobileDeviceName {
		return "", false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return "", false
		}
	}
	return name, true
}

// MobileLogin signs a device in with the password and one second factor in
// one request. It never calls Login or CompleteLoginMFA and never touches
// Owner.Grant or browser sessions. The password and factor budgets are the
// ones the browser sign-in spends. The factor is consumed by one owner CAS,
// which also clears both budgets; only a definite CAS conflict is retried,
// and the retry reads the owner again and verifies everything anew. The
// token is returned only after the device record was written.
func (s *Service) MobileLogin(ctx context.Context, input MobileLoginInput) (MobileLoginResult, error) {
	login, err := input.validatePasswordStep()
	if err != nil {
		return MobileLoginResult{}, err
	}
	factor, kind, err := mobileFactor(input.Code, input.RecoveryCode)
	if err != nil {
		return MobileLoginResult{}, err
	}
	for attempt := 0; attempt < mobileLoginAttempts; attempt++ {
		owner, err := s.verifyMobilePassword(ctx, login)
		if err != nil {
			return MobileLoginResult{}, err
		}
		used, err := s.consumeMobileFactor(ctx, &owner, factor, kind, nil)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return MobileLoginResult{}, err
		}
		return s.issueMobileDevice(ctx, owner, login.device, used)
	}
	s.recordMobileLogin("", "conflict", "rejected")
	return MobileLoginResult{}, ErrConflict
}

// verifyMobilePassword shares the same owner budget and stand-in password
// check between one-step login and the start of a two-step login.
func (s *Service) verifyMobilePassword(ctx context.Context, login mobileLogin) (Owner, error) {
	if s.durable == nil || s.cipher == nil || s.mobile == nil {
		return Owner{}, errMobileUnavailable
	}
	// Prepare the stand-in hash first, so the first sign-in for an unknown
	// name costs the same as one for the owner.
	dummy, err := s.dummyPasswordHash(ctx)
	if err != nil {
		return Owner{}, err
	}
	owner, err := s.repository.OwnerByUsername(ctx, login.username)
	if errors.Is(err, ErrNotFound) {
		if _, verifyErr := s.checkPassword(ctx, dummy, login.password); verifyErr != nil {
			return Owner{}, verifyErr
		}
		s.recordMobileLogin("", "invalid_password", "rejected")
		return Owner{}, ErrInvalidCredentials
	}
	if err != nil {
		return Owner{}, fmt.Errorf("load owner: %w", err)
	}
	now := s.now().UTC()
	owner.PasswordFailures = recentFailures(owner.PasswordFailures, now)
	if len(owner.PasswordFailures) >= factorFailureLimit {
		s.recordMobileLogin(owner.ID, "rate_limited", "rejected")
		return Owner{}, ErrRateLimited
	}
	hash := owner.PasswordHash
	if owner.SetupState != SetupActive || hash == "" {
		hash = dummy
	}
	valid, err := s.checkPassword(ctx, hash, login.password)
	if err != nil {
		return Owner{}, err
	}
	if !valid || owner.SetupState != SetupActive || owner.PasswordHash == "" {
		s.recordPasswordFailure(ctx, owner)
		s.recordMobileLogin(owner.ID, "invalid_password", "rejected")
		return Owner{}, ErrInvalidCredentials
	}
	if owner.MFA == nil {
		s.recordMobileLogin(owner.ID, "two_factor_not_enabled", "rejected")
		return Owner{}, ErrTwoFactorNotEnabled
	}
	return owner, nil
}

func (s *Service) recordMobileLogin(ownerID, reason, outcome string) {
	s.record(AuditEvent{Action: "mobile_login", ActorID: ownerID, Reason: reason, Outcome: outcome})
}

// checkPassword verifies within the shared password slots. Unlike
// verifyPassword it reports a cancelled wait as an error, which is not a
// failed attempt.
func (s *Service) checkPassword(ctx context.Context, hash, password string) (bool, error) {
	if err := s.acquirePasswordSlot(ctx); err != nil {
		return false, err
	}
	defer s.releasePasswordSlot()
	return s.verifyPasswordHash(hash, password), nil
}

var (
	dummyHashOnce  sync.Once
	dummyHashValue string
	dummyHashErr   error
)

// dummyPasswordHash is one valid hash with the current parameters, made
// once per process within a password slot, verified in place of a missing
// owner's hash.
func (s *Service) dummyPasswordHash(ctx context.Context) (string, error) {
	if err := s.acquirePasswordSlot(ctx); err != nil {
		return "", err
	}
	defer s.releasePasswordSlot()
	return s.dummyHash()
}

func cachedDummyHash() (string, error) {
	dummyHashOnce.Do(func() {
		raw := make([]byte, 24)
		if _, err := rand.Read(raw); err != nil {
			dummyHashErr = err
			return
		}
		dummyHashValue, dummyHashErr = HashPassword(hex.EncodeToString(raw))
	})
	return dummyHashValue, dummyHashErr
}

// consumeMobileFactor runs after the right password. Like the browser, it
// checks the factor budget only then. It accepts exactly the requested kind
// of factor and persists its single use, the cleared failure budgets and
// the owner revision with one CAS. A rejected factor spends the factor budget and
// leaves the password budget as it is. ErrConflict is returned only for a
// definite CAS mismatch; any other write error is a storage failure whose
// outcome is unknown and must not be replayed.
func (s *Service) consumeMobileFactor(ctx context.Context, owner *Owner, value string, kind factorKind, grant *mobileLoginGrant) (MobileFactorKind, error) {
	now := s.now().UTC()
	if grant != nil && !grant.current(*owner, now) {
		return "", ErrLoginChallengeExpired
	}
	owner.FactorFailures = recentFailures(owner.FactorFailures, now)
	if len(owner.FactorFailures) >= factorFailureLimit {
		s.recordMobileLogin(owner.ID, "rate_limited", "rejected")
		return "", ErrRateLimited
	}
	expected := owner.Revision
	accepted, recoveryUsed := s.matchFactor(owner, value, kind, now)
	if !accepted {
		s.recordFactorFailure(ctx, *owner)
		s.recordMobileLogin(owner.ID, "invalid_or_replayed_factor", "rejected")
		return "", ErrInvalidCredentials
	}
	if err := ensureMobileEpoch(owner); err != nil {
		return "", err
	}
	// Remove only on success. Recording a failed factor also saves the owner.
	if grant != nil {
		owner.MobileLoginGrants = activeMobileGrants(*owner, now, grant.Hash)
	}
	owner.Revision++
	owner.FactorFailures = nil
	owner.PasswordFailures = nil
	owner.MFA.LastUsedAt = &now
	owner.UpdatedAt = now
	if err := s.durable.ReplaceOwnerCAS(ctx, expected, *owner); err != nil {
		if errors.Is(err, ErrConflict) {
			return "", ErrConflict
		}
		return "", fmt.Errorf("consume second factor: %w", err)
	}
	action, used := "second_factor_verified", MobileFactorTOTP
	if recoveryUsed {
		action, used = "recovery_code_used", MobileFactorRecovery
	}
	s.record(AuditEvent{Action: action, ActorID: owner.ID, Outcome: "completed"})
	return used, nil
}

// issueMobileDevice snapshots the owner state confirmed by the factor CAS.
// A password, factor or device-epoch change ordered after that CAS makes
// the device invalid even when its insert lands later.
func (s *Service) issueMobileDevice(ctx context.Context, owner Owner, deviceInfo mobileDeviceInfo, kind MobileFactorKind) (MobileLoginResult, error) {
	id, err := randomID(mobileDeviceIDBytes)
	if err != nil {
		return MobileLoginResult{}, err
	}
	secret, err := randomToken()
	if err != nil {
		return MobileLoginResult{}, err
	}
	// Millisecond precision, as stored: the sign-in answer, the stored record
	// and later reads show the same instants.
	now := s.now().UTC().Truncate(time.Millisecond)
	device := MobileDevice{
		ID: id, OwnerID: owner.ID, Name: deviceInfo.Name, Platform: deviceInfo.Platform,
		Model: deviceInfo.Model, OSVersion: deviceInfo.OSVersion, AppVersion: deviceInfo.AppVersion,
		TokenHash: mobileTokenHash(id, secret), SessionVersion: owner.SessionVersion,
		FactorGeneration: owner.MFA.Generation, DeviceEpoch: owner.MobileDeviceEpoch, FactorKind: kind,
		CreatedAt: now, ExpiresAt: now.Add(MobileDeviceTTL),
	}
	if err := s.mobile.CreateMobileDevice(ctx, device); err != nil {
		s.recordMobileLogin(owner.ID, "device_not_stored", "failed")
		return MobileLoginResult{}, fmt.Errorf("create mobile device: %w", err)
	}
	s.record(AuditEvent{Action: "mobile_device_issued", ActorID: owner.ID, Outcome: "completed"})
	s.recordMobileLogin(owner.ID, "", "completed")
	return MobileLoginResult{Token: formatMobileToken(id, secret), Device: device, Owner: owner}, nil
}

// newMobileDeviceEpoch is a fresh random epoch. It is set by the first
// grant or device issuance when the owner has none, and by every
// "revoke all". An owner without an epoch accepts no device, so should a
// manual downgrade erase the field, every earlier device stays rejected and
// the next sign-in starts an epoch no earlier snapshot equals.
func newMobileDeviceEpoch() (string, error) { return randomID(mobileDeviceIDBytes) }

// mobileDeviceState is the one validity rule for a device: authentication,
// revalidation and the device list all use it.
func mobileDeviceState(device MobileDevice, owner Owner, now time.Time) MobileInvalidReason {
	switch {
	case device.RevokedAt != nil:
		return MobileRevoked
	case !now.Before(device.ExpiresAt):
		return MobileExpired
	case device.OwnerID != owner.ID || owner.SetupState != SetupActive || device.SessionVersion != owner.SessionVersion ||
		owner.MFA == nil || device.FactorGeneration != owner.MFA.Generation:
		return MobileCredentialsChanged
	case owner.MobileDeviceEpoch == "" || device.DeviceEpoch != owner.MobileDeviceEpoch:
		return MobileRevoked
	}
	return ""
}

// AuthenticateMobile checks a raw mobile bearer value. It only reads. A
// definite rejection is a *MobileAuthError (matching ErrInvalidSession);
// a storage failure is returned as another error and must not be answered
// as an invalid token.
func (s *Service) AuthenticateMobile(ctx context.Context, raw string) (Principal, error) {
	id, secret, ok := parseMobileToken(raw)
	if !ok {
		return Principal{}, mobileRejected(MobileInvalid)
	}
	return s.mobilePrincipal(ctx, id, mobileTokenHash(id, secret))
}

// RevalidateMobile repeats the check for an authenticated principal, for a
// long-lived request. It only reads.
func (s *Service) RevalidateMobile(ctx context.Context, principal Principal) error {
	if principal.Type != CredentialMobile || principal.Device == nil {
		return mobileRejected(MobileInvalid)
	}
	_, err := s.mobilePrincipal(ctx, principal.Device.ID, principal.Device.TokenHash)
	return err
}

func (s *Service) mobilePrincipal(ctx context.Context, id, tokenHash string) (Principal, error) {
	if s.mobile == nil {
		return Principal{}, errMobileUnavailable
	}
	device, err := s.mobile.MobileDeviceByID(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Principal{}, mobileRejected(MobileInvalid)
	}
	if err != nil {
		return Principal{}, fmt.Errorf("load mobile device: %w", err)
	}
	if device.ID != id || !equalHash(device.TokenHash, tokenHash) {
		return Principal{}, mobileRejected(MobileInvalid)
	}
	if device.RevokedAt != nil {
		return Principal{}, mobileRejected(MobileRevoked)
	}
	if !s.now().UTC().Before(device.ExpiresAt) {
		return Principal{}, mobileRejected(MobileExpired)
	}
	owner, err := s.repository.OwnerByID(ctx, device.OwnerID)
	if errors.Is(err, ErrNotFound) {
		return Principal{}, mobileRejected(MobileInvalid)
	}
	if err != nil {
		return Principal{}, fmt.Errorf("load owner: %w", err)
	}
	// The clock is read again: the owner read may cross the expiry.
	if reason := mobileDeviceState(device, owner, s.now().UTC()); reason != "" {
		return Principal{}, mobileRejected(reason)
	}
	expires := device.ExpiresAt
	return Principal{Type: CredentialMobile, Owner: owner, Device: &device, MFAEnabled: true, SessionExpiry: &expires}, nil
}

// RecordMobileDeviceUse records the last use of an admitted ordinary
// request, at most once per MobileLastUsedPeriod, with one conditional
// update and a short bound. It is never called for stream revalidation.
// The caller ignores its error: a failed record does not fail the request.
func (s *Service) RecordMobileDeviceUse(ctx context.Context, principal Principal) error {
	if s.mobile == nil || principal.Type != CredentialMobile || principal.Device == nil {
		return nil
	}
	now := s.now().UTC()
	staleBefore := now.Add(-MobileLastUsedPeriod)
	if last := principal.Device.LastUsedAt; last != nil && !last.Before(staleBefore) {
		return nil
	}
	touchCtx, cancel := context.WithTimeout(ctx, mobileTouchTimeout)
	defer cancel()
	return s.mobile.TouchMobileDevice(touchCtx, principal.Device.ID, now, staleBefore)
}

// MobileDeviceExpired reports whether the principal's device has reached its
// fixed expiry by the service clock, by the same rule as mobileDeviceState.
// The gate asks again after its own waits, so a handler never runs for a
// device that expired while the request was being authenticated.
func (s *Service) MobileDeviceExpired(principal Principal) bool {
	return principal.Device == nil || !s.now().UTC().Before(principal.Device.ExpiresAt)
}

// MobileDevices lists the owner's devices that would authenticate now.
func (s *Service) MobileDevices(ctx context.Context, ownerID string) ([]MobileDevice, error) {
	if s.mobile == nil {
		return nil, errMobileUnavailable
	}
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	if err != nil {
		return nil, fmt.Errorf("load owner: %w", err)
	}
	now := s.now().UTC()
	stored, err := s.mobile.MobileDevicesForOwner(ctx, ownerID, now)
	if err != nil {
		return nil, fmt.Errorf("list mobile devices: %w", err)
	}
	devices := make([]MobileDevice, 0, len(stored))
	for _, device := range stored {
		if mobileDeviceState(device, owner, now) == "" {
			devices = append(devices, device)
		}
	}
	return devices, nil
}

// RevokeCurrentMobileDevice signs out the device of an authenticated mobile
// principal; the device comes from the principal, never from input.
func (s *Service) RevokeCurrentMobileDevice(ctx context.Context, principal Principal) error {
	if principal.Type != CredentialMobile || principal.Device == nil {
		return ErrInvalidSession
	}
	return s.revokeMobileDevice(ctx, principal.Owner.ID, principal.Device.ID, MobileRevokedSelf)
}

// RevokeMobileDevice revokes one of the owner's devices. Revoking an absent
// or already revoked device succeeds.
func (s *Service) RevokeMobileDevice(ctx context.Context, ownerID, id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: device id", ErrInvalidInput)
	}
	return s.revokeMobileDevice(ctx, ownerID, id, MobileRevokedOwner)
}

func (s *Service) revokeMobileDevice(ctx context.Context, ownerID, id string, reason MobileRevocation) error {
	if s.mobile == nil {
		return errMobileUnavailable
	}
	if err := s.mobile.RevokeMobileDevice(ctx, ownerID, id, s.now().UTC(), reason); err != nil {
		return fmt.Errorf("revoke mobile device: %w", err)
	}
	s.record(AuditEvent{Action: "mobile_device_revoked", ActorID: ownerID, Reason: string(reason), Outcome: "completed"})
	return nil
}

// RevokeAllMobileDevices raises the owner's device epoch with one owner CAS.
// Every device issued under an older epoch is invalid from then on,
// including one whose factor CAS preceded this one and whose insert lands
// later. SessionVersion is not changed, so browser sessions stay signed in.
func (s *Service) RevokeAllMobileDevices(ctx context.Context, ownerID string) error {
	if s.durable == nil || s.mobile == nil {
		return errMobileUnavailable
	}
	for attempt := 0; attempt < mobileRevokeAttempts; attempt++ {
		owner, err := s.repository.OwnerByID(ctx, ownerID)
		if err != nil {
			return fmt.Errorf("load owner: %w", err)
		}
		expected := owner.Revision
		epoch, err := newMobileDeviceEpoch()
		if err != nil {
			return err
		}
		owner.Revision++
		owner.MobileDeviceEpoch = epoch
		owner.MobileLoginGrants = nil
		owner.UpdatedAt = s.now().UTC()
		err = s.durable.ReplaceOwnerCAS(ctx, expected, owner)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("revoke all mobile devices: %w", err)
		}
		s.record(AuditEvent{Action: "mobile_devices_revoked", ActorID: ownerID, Reason: "all", Outcome: "completed"})
		return nil
	}
	return ErrConflict
}
