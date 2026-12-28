package auth

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const maxMobileLoginGrants = 5

// Device metadata is supplied once, with the password. It never authorizes
// a device and cannot be changed when exchanging the grant.
type mobileDeviceInfo struct {
	Name       string         `bson:"name"`
	Platform   MobilePlatform `bson:"platform"`
	Model      string         `bson:"model,omitempty"`
	OSVersion  string         `bson:"os_version,omitempty"`
	AppVersion string         `bson:"app_version,omitempty"`
}

// The browser has its own Owner.Grant. Keeping mobile grants in the owner
// too lets one revision check consume both a grant and a factor.
type mobileLoginGrant struct {
	Hash             string           `bson:"hash" json:"-"`
	ExpiresAt        time.Time        `bson:"expires_at"`
	SessionVersion   int64            `bson:"session_version"`
	FactorGeneration int64            `bson:"factor_generation"`
	DeviceEpoch      string           `bson:"device_epoch"`
	Device           mobileDeviceInfo `bson:"device"`
}

func (g mobileLoginGrant) current(owner Owner, now time.Time) bool {
	return g.ExpiresAt.After(now) && owner.SetupState == SetupActive && owner.MFA != nil &&
		g.SessionVersion == owner.SessionVersion && g.FactorGeneration == owner.MFA.Generation &&
		g.DeviceEpoch != "" && g.DeviceEpoch == owner.MobileDeviceEpoch
}

// Preserve issuance order even when two grants have the same timestamp.
// Build a new slice so a failed CAS cannot affect a previous snapshot.
func activeMobileGrants(owner Owner, now time.Time, consumed string) []mobileLoginGrant {
	var grants []mobileLoginGrant
	for _, g := range owner.MobileLoginGrants {
		if g.Hash != consumed && g.current(owner, now) {
			grants = append(grants, g)
		}
	}
	return grants
}

func ensureMobileEpoch(owner *Owner) error {
	if owner.MobileDeviceEpoch != "" {
		return nil
	}
	epoch, err := newMobileDeviceEpoch()
	if err == nil {
		owner.MobileDeviceEpoch = epoch
	}
	return err
}

// ValidateStart runs before charging the shared login attempt limiter.
func (input MobileLoginInput) ValidateStart() error {
	_, err := input.validateStart()
	return err
}

func (input MobileLoginInput) validateStart() (mobileLogin, error) {
	if input.Code != "" || input.RecoveryCode != "" {
		return mobileLogin{}, ErrInvalidInput
	}
	return input.validatePasswordStep()
}

// StartMobileLogin returns a short-lived secret once. PasswordFailures
// survive this step, even if another device starts a login concurrently.
func (s *Service) StartMobileLogin(ctx context.Context, input MobileLoginInput) (string, time.Time, error) {
	login, err := input.validateStart()
	if err != nil {
		return "", time.Time{}, err
	}
	for attempt := 0; attempt < mobileLoginAttempts; attempt++ {
		owner, err := s.verifyMobilePassword(ctx, login)
		if err != nil {
			return "", time.Time{}, err
		}
		if err := ensureMobileEpoch(&owner); err != nil {
			return "", time.Time{}, err
		}
		raw, err := randomToken()
		if err != nil {
			return "", time.Time{}, err
		}
		now := s.now().UTC().Truncate(time.Millisecond)
		grant := mobileLoginGrant{Hash: hashPurpose("mobile-login", raw), ExpiresAt: now.Add(LoginChallengeTTL),
			SessionVersion: owner.SessionVersion, FactorGeneration: owner.MFA.Generation, DeviceEpoch: owner.MobileDeviceEpoch, Device: login.device}
		grants := activeMobileGrants(owner, now, "")
		if len(grants) >= maxMobileLoginGrants {
			grants = grants[len(grants)-maxMobileLoginGrants+1:]
		}
		owner.MobileLoginGrants = append(grants, grant)
		expected := owner.Revision
		owner.Revision++
		owner.UpdatedAt = now
		err = s.durable.ReplaceOwnerCAS(ctx, expected, owner)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return "", time.Time{}, fmt.Errorf("save mobile login grant: %w", err)
		}
		s.record(AuditEvent{Action: "mobile_login_started", ActorID: owner.ID, Outcome: "completed"})
		return raw, grant.ExpiresAt, nil
	}
	return "", time.Time{}, ErrConflict
}

// CompleteMobileLogin exchanges a grant and exactly one factor. A racing
// owner write requires a fresh read of both, including the grant deadline.
func (s *Service) CompleteMobileLogin(ctx context.Context, raw, code, recovery string) (MobileLoginResult, error) {
	factor, kind, err := mobileFactor(code, recovery)
	if err != nil || raw == "" {
		return MobileLoginResult{}, ErrInvalidInput
	}
	if len(raw) != mobileSecretLength {
		return MobileLoginResult{}, ErrLoginChallengeExpired
	}
	if s.durable == nil || s.cipher == nil || s.mobile == nil {
		return MobileLoginResult{}, errMobileUnavailable
	}
	hash := hashPurpose("mobile-login", raw)
	for attempt := 0; attempt < mobileLoginAttempts; attempt++ {
		owner, err := s.repository.OwnerByID(ctx, OwnerID)
		if errors.Is(err, ErrNotFound) {
			return MobileLoginResult{}, ErrLoginChallengeExpired
		}
		if err != nil {
			return MobileLoginResult{}, fmt.Errorf("load owner: %w", err)
		}
		var grant *mobileLoginGrant
		for i := range owner.MobileLoginGrants {
			if equalHash(owner.MobileLoginGrants[i].Hash, hash) {
				grant = &owner.MobileLoginGrants[i]
				break
			}
		}
		if grant == nil {
			return MobileLoginResult{}, ErrLoginChallengeExpired
		}
		used, err := s.consumeMobileFactor(ctx, &owner, factor, kind, grant)
		if errors.Is(err, ErrConflict) {
			continue
		}
		if err != nil {
			return MobileLoginResult{}, err
		}
		return s.issueMobileDevice(ctx, owner, grant.Device, used)
	}
	return MobileLoginResult{}, ErrConflict
}
