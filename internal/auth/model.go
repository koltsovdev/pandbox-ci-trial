package auth

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrAlreadyConfigured     = errors.New("owner is already configured")
	ErrSetupRequired         = errors.New("owner password setup is required")
	ErrInvalidCredentials    = errors.New("invalid credentials")
	ErrLoginChallengeExpired = errors.New("login challenge expired")
	ErrInvalidSession        = errors.New("invalid session")
	ErrInvalidInput          = errors.New("invalid authentication input")
	ErrMFARequired           = errors.New("two-factor authentication is required")
	ErrRecentAuthRequired    = errors.New("recent authentication is required")
	ErrRateLimited           = errors.New("too many second-factor attempts")
	ErrConflict              = errors.New("authentication state changed")
	// ErrNotFound marks a definitely absent record, as opposed to a storage
	// failure; mobile authentication answers the two differently.
	ErrNotFound            = errors.New("authentication record not found")
	ErrTwoFactorNotEnabled = errors.New("two-factor authentication is not enabled")
)

const OwnerID = "owner"

type SetupState string

const (
	SetupPasswordRequired SetupState = "password_setup_required"
	SetupActive           SetupState = "active"
)

type GrantPurpose string

const (
	GrantPasswordSetup GrantPurpose = "password_setup"
	GrantLoginMFA      GrantPurpose = "login_mfa"
)

// Grant is embedded in the singleton owner document so consuming a bootstrap
// credential/factor and authorizing its narrowly-scoped successor is one CAS.
// Only domain-separated one-way hashes are persisted; 128-bit bearer values
// are returned once and never stored in plaintext.
type Grant struct {
	Hash            string       `bson:"hash" json:"-"`
	Purpose         GrantPurpose `bson:"purpose" json:"-"`
	ExpiresAt       time.Time    `bson:"expires_at" json:"-"`
	SecurityVersion int64        `bson:"security_version" json:"-"`
	Generation      int64        `bson:"generation" json:"-"`
}

type PendingMFA struct {
	Ciphertext []byte    `bson:"ciphertext" json:"-"`
	Generation int64     `bson:"generation" json:"-"`
	ExpiresAt  time.Time `bson:"expires_at" json:"-"`
}

type ActiveMFA struct {
	Ciphertext               []byte     `bson:"ciphertext" json:"-"`
	Generation               int64      `bson:"generation" json:"-"`
	LastAcceptedStep         int64      `bson:"last_accepted_step" json:"-"`
	RecoveryHashes           []string   `bson:"recovery_hashes" json:"-"`
	EnabledAt                time.Time  `bson:"enabled_at,omitempty" json:"-"`
	RecoveryCodesGeneratedAt time.Time  `bson:"recovery_codes_generated_at,omitempty" json:"-"`
	LastUsedAt               *time.Time `bson:"last_used_at,omitempty" json:"-"`
}

// MarshalJSON exposes only user-facing factor metadata. The encrypted TOTP
// secret, generation, replay counter and recovery-code hashes never cross the
// API boundary.
func (m ActiveMFA) MarshalJSON() ([]byte, error) {
	type summary struct {
		Type                     string     `json:"type"`
		EnabledAt                *time.Time `json:"enabled_at,omitempty"`
		RecoveryCodesRemaining   int        `json:"recovery_codes_remaining"`
		RecoveryCodesGeneratedAt *time.Time `json:"recovery_codes_generated_at,omitempty"`
		LastUsedAt               *time.Time `json:"last_used_at,omitempty"`
	}
	var enabledAt, generatedAt *time.Time
	if !m.EnabledAt.IsZero() {
		enabledAt = &m.EnabledAt
	}
	if !m.RecoveryCodesGeneratedAt.IsZero() {
		generatedAt = &m.RecoveryCodesGeneratedAt
	}
	return json.Marshal(summary{Type: "totp", EnabledAt: enabledAt, RecoveryCodesRemaining: len(m.RecoveryHashes), RecoveryCodesGeneratedAt: generatedAt, LastUsedAt: m.LastUsedAt})
}

type Owner struct {
	ClosePreferenceRevision int64       `bson:"close_preference_revision" json:"-"`
	DeleteSandboxOnLastTab  bool        `bson:"delete_sandbox_on_last_tab" json:"delete_sandbox_on_last_tab"`
	ID                      string      `bson:"_id" json:"id"`
	Username                string      `bson:"username" json:"username"`
	PasswordHash            string      `bson:"password_hash,omitempty" json:"-"`
	SetupState              SetupState  `bson:"setup_state" json:"setup_state"`
	SessionVersion          int64       `bson:"session_version" json:"-"`
	Revision                int64       `bson:"revision" json:"-"`
	BootstrapGeneration     int64       `bson:"bootstrap_generation,omitempty" json:"-"`
	BootstrapHash           string      `bson:"bootstrap_hash,omitempty" json:"-"`
	BootstrapExpiresAt      *time.Time  `bson:"bootstrap_expires_at,omitempty" json:"-"`
	Grant                   *Grant      `bson:"grant,omitempty" json:"-"`
	PendingMFA              *PendingMFA `bson:"pending_mfa,omitempty" json:"-"`
	MFA                     *ActiveMFA  `bson:"mfa,omitempty" json:"mfa,omitempty"`
	FactorFailures          []time.Time `bson:"factor_failures,omitempty" json:"-"`
	PasswordFailures        []time.Time `bson:"password_failures,omitempty" json:"-"`
	CreatedAt               time.Time   `bson:"created_at" json:"created_at"`
	UpdatedAt               time.Time   `bson:"updated_at" json:"updated_at"`
	// MobileDeviceEpoch is a random value replaced by "revoke all mobile
	// devices". A device issued under another epoch is invalid; web sessions
	// are unaffected.
	MobileDeviceEpoch string             `bson:"mobile_device_epoch,omitempty" json:"-"`
	MobileLoginGrants []mobileLoginGrant `bson:"mobile_login_grants,omitempty" json:"-"`
}

func (o Owner) MFAEnabled() bool { return o.MFA != nil }

type WebSession struct {
	ID                 string     `bson:"_id"`
	OwnerID            string     `bson:"owner_id"`
	TokenHash          string     `bson:"token_hash"`
	SessionVersion     int64      `bson:"session_version"`
	FactorGeneration   int64      `bson:"factor_generation"`
	CreatedAt          time.Time  `bson:"created_at"`
	FullLoginAt        time.Time  `bson:"full_login_at"`
	PasswordVerifiedAt time.Time  `bson:"password_verified_at"`
	MFAVerifiedAt      *time.Time `bson:"mfa_verified_at,omitempty"`
	ExpiresAt          time.Time  `bson:"expires_at"`
}

type ServiceToken struct {
	ID         string     `bson:"_id" json:"id"`
	Name       string     `bson:"name" json:"name"`
	TokenHash  string     `bson:"token_hash" json:"-"`
	Scopes     []string   `bson:"scopes" json:"scopes"`
	CreatedAt  time.Time  `bson:"created_at" json:"created_at"`
	LastUsedAt *time.Time `bson:"last_used_at,omitempty" json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `bson:"revoked_at,omitempty" json:"revoked_at,omitempty"`
}

type CredentialType string

const (
	CredentialBrowser       CredentialType = "browser"
	CredentialPasswordSetup CredentialType = "password_setup"
	CredentialLoginMFA      CredentialType = "login_mfa"
	CredentialService       CredentialType = "service"
	CredentialMobile        CredentialType = "mobile_device"
)

type Principal struct {
	Type             CredentialType `json:"credential_type"`
	Owner            Owner          `json:"owner"`
	Session          *WebSession    `json:"-"`
	Device           *MobileDevice  `json:"-"`
	MFAEnabled       bool           `json:"mfa_enabled"`
	MFARequired      bool           `json:"mfa_required"`
	RecentUntil      *time.Time     `json:"recent_until,omitempty"`
	TokenActionUntil *time.Time     `json:"token_action_until,omitempty"`
	RecheckAt        *time.Time     `json:"recheck_at,omitempty"`
	SessionExpiry    *time.Time     `json:"session_expires_at,omitempty"`
}

type Repository interface {
	OwnerCount(context.Context) (int64, error)
	CreateOwner(context.Context, Owner) error
	OwnerByUsername(context.Context, string) (Owner, error)
	OwnerByID(context.Context, string) (Owner, error)
	ResetOwnerPassword(context.Context, string, string, time.Time) error
	CreateWebSession(context.Context, WebSession) error
	WebSessionByTokenHash(context.Context, string, time.Time) (WebSession, error)
	DeleteWebSession(context.Context, string) error
	DeleteWebSessionsForOwner(context.Context, string) error
	CreateServiceToken(context.Context, ServiceToken) error
	ServiceTokenByHash(context.Context, string) (ServiceToken, error)
	TouchServiceToken(context.Context, string, time.Time) error
	ListServiceTokens(context.Context) ([]ServiceToken, error)
	RevokeServiceToken(context.Context, string, time.Time) error
}

type DurableRepository interface {
	Repository
	// ReplaceOwnerCAS returns a *writeoutcome.UnconfirmedError for a write whose
	// result is unknown, and ErrConflict for a revision that is no longer current.
	ReplaceOwnerCAS(context.Context, int64, Owner) error
	RotateWebSession(context.Context, string, WebSession) error
}
