package auth

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func (f *mobileFixture) startMobile() string {
	f.t.Helper()
	grant, expires, err := f.service.StartMobileLogin(f.ctx, f.input(""))
	if err != nil || !expires.Equal(f.now.Add(5*time.Minute)) {
		f.t.Fatalf("start: expires=%s, err=%v", expires, err)
	}
	return grant
}

func (f *mobileFixture) wantExchangeError(grant, recovery string, want error) {
	f.t.Helper()
	result, err := f.service.CompleteMobileLogin(f.ctx, grant, "", recovery)
	if !errors.Is(err, want) || result.Token != "" {
		f.t.Fatalf("exchange: err=%v, want %v and no token", err, want)
	}
}

func TestMobileTwoStepLogin(t *testing.T) {
	f := newMobileFixture(t, true)
	web, err := f.service.Login(f.ctx, "owner", mobileTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	input := f.input("")
	input.Password = "wrong"
	if _, _, err := f.service.StartMobileLogin(f.ctx, input); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatal(err)
	}
	input.Password = mobileTestPassword
	input.Model, input.OSVersion, input.AppVersion = " Phone ", "26.1", "1.2"
	grant, _, err := f.service.StartMobileLogin(f.ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(grant)
	owner := f.owner()
	if err != nil || len(raw) != 32 || len(owner.MobileLoginGrants) != 1 ||
		owner.MobileLoginGrants[0].Hash != hashPurpose("mobile-login", grant) ||
		len(owner.PasswordFailures) != 1 || len(f.repo.devices) != 0 {
		t.Fatal("password step did not store just the grant hash and preserve the failure budget")
	}
	f.wantExchangeError(web.GrantToken, f.recovery[0], ErrLoginChallengeExpired)
	if _, err := f.service.CompleteLoginMFA(f.ctx, grant, f.recovery[0]); !errors.Is(err, ErrLoginChallengeExpired) {
		t.Fatalf("browser accepted mobile challenge: %v", err)
	}
	f.wantExchangeError(grant, "wrong", ErrInvalidCredentials)
	if owner := f.owner(); len(owner.PasswordFailures) != 1 || len(owner.FactorFailures) != 1 {
		t.Fatal("wrong factor changed password budget or spent no factor attempt")
	}
	code := f.freshCode()
	result, err := f.service.CompleteMobileLogin(f.ctx, grant, code, "")
	if err != nil {
		t.Fatal(err)
	}
	d := f.repo.devices[result.Device.ID]
	if d.Name != input.DeviceName || d.Platform != input.Platform || d.Model != "Phone" || d.OSVersion != input.OSVersion || d.AppVersion != input.AppVersion {
		t.Fatal("device does not match password step")
	}
	if owner := f.owner(); len(owner.PasswordFailures)+len(owner.FactorFailures)+len(owner.MobileLoginGrants) != 0 {
		t.Fatal("completed exchange retained failures or a used grant")
	}
	f.wantExchangeError(grant, f.recovery[0], ErrLoginChallengeExpired)
	if _, err := f.service.CompleteLoginMFA(f.ctx, web.GrantToken, code); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("browser replay: %v", err)
	}
	if _, err := f.service.CompleteLoginMFA(f.ctx, web.GrantToken, f.recovery[0]); err != nil {
		t.Fatalf("browser challenge lost: %v", err)
	}
}

func TestMobileTwoStepGrantLimit(t *testing.T) {
	f := newMobileFixture(t, true)
	first := f.startMobile()
	second := f.startMobile()
	f.now = f.now.Add(time.Minute)
	for range 4 {
		f.startMobile()
	}
	if len(f.owner().MobileLoginGrants) != 5 {
		t.Fatal("expected five grants")
	}
	f.wantExchangeError(first, f.recovery[0], ErrLoginChallengeExpired)
	f.wantExchangeError(second, "wrong", ErrInvalidCredentials)
	f.now = f.now.Add(4 * time.Minute)
	f.wantExchangeError(second, f.recovery[0], ErrLoginChallengeExpired)
	f.startMobile()
	grants := f.owner().MobileLoginGrants
	if len(grants) != 5 || !grants[0].ExpiresAt.After(f.now) {
		t.Fatal("expired grants were not pruned first")
	}
}

func TestMobileTwoStepFactorLimit(t *testing.T) {
	f := newMobileFixture(t, true)
	web, err := f.service.Login(f.ctx, "owner", mobileTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	for range factorFailureLimit - 1 {
		if _, err := f.service.CompleteLoginMFA(f.ctx, web.GrantToken, "wrong"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatal(err)
		}
	}
	f.now = f.now.Add(2 * time.Minute)
	grant := f.startMobile()
	f.wantExchangeError(grant, "wrong", ErrInvalidCredentials)
	f.wantExchangeError(grant, f.recovery[0], ErrRateLimited)
	f.now = f.now.Add(4 * time.Minute)
	if _, err := f.service.CompleteMobileLogin(f.ctx, grant, "", f.recovery[0]); err != nil {
		t.Fatalf("rate limit consumed grant or recovery code: %v", err)
	}
}

func TestMobileTwoStepInvalidation(t *testing.T) {
	for name, invalidate := range map[string]func(*mobileFixture) error{
		"password":   func(f *mobileFixture) error { return f.service.ResetPassword(f.ctx, "a new strong password") },
		"factor":     func(f *mobileFixture) error { f.repo.owner.MFA.Generation++; return nil },
		"revoke all": func(f *mobileFixture) error { return f.service.RevokeAllMobileDevices(f.ctx, OwnerID) },
		"expires during conflict": func(f *mobileFixture) error {
			f.repo.beforeCAS = func() error {
				f.repo.beforeCAS = nil
				f.now = f.now.Add(5 * time.Minute)
				return ErrConflict
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMobileFixture(t, true)
			grant := f.startMobile()
			if err := invalidate(f); err != nil {
				t.Fatal(err)
			}
			f.wantExchangeError(grant, f.recovery[0], ErrLoginChallengeExpired)
			if len(f.repo.devices) != 0 || len(f.owner().FactorFailures) != 0 {
				t.Fatal("invalidated exchange affected device or failure state")
			}
		})
	}
}

func TestMobileTwoStepShape(t *testing.T) {
	f := newMobileFixture(t, true)
	for _, change := range []func(*MobileLoginInput){
		func(i *MobileLoginInput) { i.Model = strings.Repeat("x", 65) },
		func(i *MobileLoginInput) { i.OSVersion = "1\n2" },
		func(i *MobileLoginInput) { i.AppVersion = "a\u202eb" },
		func(i *MobileLoginInput) { i.Code = "123456" },
	} {
		input := f.input("")
		change(&input)
		if _, _, err := f.service.StartMobileLogin(f.ctx, input); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid password step: %v", err)
		}
	}
	if f.verifications != 0 || f.repo.writes != 0 {
		t.Fatal("malformed request reached password verification or storage")
	}
}

// Device insertion follows the owner CAS. A failed insert must not
// resurrect either credential or consume a different device's grant.
func TestMobileTwoStepInsertFailure(t *testing.T) {
	f := newMobileFixture(t, true)
	grant, other := f.startMobile(), f.startMobile()
	f.repo.createErr = errors.New("device store down")
	f.wantExchangeError(grant, f.recovery[0], f.repo.createErr)
	f.repo.createErr = nil
	f.wantExchangeError(grant, f.recovery[1], ErrLoginChallengeExpired)
	f.wantExchangeError(other, f.recovery[0], ErrInvalidCredentials)
	if _, err := f.service.CompleteMobileLogin(f.ctx, other, "", f.recovery[1]); err != nil {
		t.Fatal(err)
	}
}
