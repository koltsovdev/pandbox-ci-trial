package auth

import (
	"errors"
	"slices"
	"testing"
)

// The notifier hears of every saved change of the recovery codes and of
// nothing else, and the audit keeps its line.
func TestRecoveryCodesNotifier(t *testing.T) {
	audited := func(events []AuditEvent, action string) int {
		count := 0
		for _, event := range events {
			if event.Action == action {
				count++
			}
		}
		return count
	}
	for name, test := range map[string]struct {
		act    func(*mobileFixture) error
		action string
		want   int
	}{
		"browser sign-in": {func(f *mobileFixture) error {
			login, err := f.service.Login(f.ctx, "owner", mobileTestPassword)
			if err != nil {
				return err
			}
			_, err = f.service.CompleteLoginMFA(f.ctx, login.GrantToken, f.recovery[0])
			return err
		}, "recovery_code_used", 1},
		"browser recheck": {func(f *mobileFixture) error {
			_, err := f.service.Recheck(f.ctx, f.browser, f.recovery[0])
			return err
		}, "recovery_code_used", 1},
		"device sign-in": {func(f *mobileFixture) error {
			input := f.input("")
			input.RecoveryCode = f.recovery[0]
			_, err := f.service.MobileLogin(f.ctx, input)
			return err
		}, "recovery_code_used", 1},
		"device sign-in whose device was not stored": {func(f *mobileFixture) error {
			f.repo.createErr = errors.New("storage offline")
			input := f.input("")
			input.RecoveryCode = f.recovery[0]
			if _, err := f.service.MobileLogin(f.ctx, input); !errors.Is(err, f.repo.createErr) {
				return errors.New("the device was stored")
			}
			return nil
		}, "recovery_code_used", 1},
		"new codes": {func(f *mobileFixture) error {
			_, err := f.service.RegenerateRecoveryCodes(f.ctx, f.principal())
			return err
		}, "recovery_codes_regenerated", 1},
		"a code of the app": {func(f *mobileFixture) error {
			_, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode()))
			return err
		}, "second_factor_verified", 0},
		"a wrong recovery code": {func(f *mobileFixture) error {
			input := f.input("")
			input.RecoveryCode = "wrong-code"
			if _, err := f.service.MobileLogin(f.ctx, input); !errors.Is(err, ErrInvalidCredentials) {
				return errors.New("a wrong code was accepted")
			}
			return nil
		}, "recovery_code_used", 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMobileFixture(t, true)
			var heard []string
			remaining := -1
			f.service.SetRecoveryCodesNotifier(func(ownerID string) {
				heard = append(heard, ownerID)
				// What a device reads on the event is already saved.
				owner, err := f.repo.OwnerByID(f.ctx, ownerID)
				if err != nil {
					t.Error(err)
				}
				remaining = len(owner.MFA.RecoveryHashes)
			})
			total := len(f.recovery)
			if err := test.act(f); err != nil {
				t.Fatal(err)
			}
			want := slices.Repeat([]string{OwnerID}, test.want)
			if !slices.Equal(heard, want) {
				t.Fatalf("heard %q, want %q", heard, want)
			}
			if test.action == "recovery_code_used" && test.want == 1 && remaining != total-1 {
				t.Fatalf("%d codes when heard, want %d", remaining, total-1)
			}
			if wantAudit := max(test.want, map[string]int{"second_factor_verified": 1}[test.action]); audited(f.events, test.action) != wantAudit {
				t.Fatalf("audit = %+v, want %d of %s", f.events, wantAudit, test.action)
			}
		})
	}
}
