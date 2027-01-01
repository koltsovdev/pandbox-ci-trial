package auth

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

func TestClosePreferenceIsDurableAndReplayedRememberCannotUndoAccountEdit(t *testing.T) {
	repository := newMemoryRepository()
	service, err := NewService(repository)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Bootstrap(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	enabled, err := service.DeleteOnLastTab(t.Context(), OwnerID)
	if err != nil || enabled {
		t.Fatalf("default=%v %v", enabled, err)
	}
	revision, err := service.ClosePreferenceRevision(t.Context(), OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if err = service.RememberClose(t.Context(), OwnerID, revision); err != nil {
		t.Fatal(err)
	}
	recreated, err := NewService(repository)
	if err != nil {
		t.Fatal(err)
	}
	enabled, err = recreated.DeleteOnLastTab(t.Context(), OwnerID)
	if err != nil || !enabled {
		t.Fatalf("persisted=%v %v", enabled, err)
	}
	if err = recreated.SetDeleteOnLastTab(t.Context(), OwnerID, nil, false); err != nil {
		t.Fatal(err)
	}
	if err = recreated.RememberClose(t.Context(), OwnerID, revision); err != nil {
		t.Fatal(err)
	}
	enabled, err = recreated.DeleteOnLastTab(t.Context(), OwnerID)
	if err != nil || enabled {
		t.Fatalf("old remember overwrote later account choice: %v %v", enabled, err)
	}
}

// closePreferenceFixture counts what the account notifier hears.
func closePreferenceFixture(t *testing.T) (*mobileFixture, *int) {
	t.Helper()
	f, heard := newMobileFixture(t, true), 0
	f.service.SetAccountNotifier(func(string) { heard++ })
	return f, &heard
}

func TestClosePreferenceTellsOfWhatItSaved(t *testing.T) {
	f, heard := closePreferenceFixture(t)
	want := func(what string, count int) {
		t.Helper()
		if *heard != count {
			t.Fatalf("%s was heard %d times, want %d", what, *heard, count)
		}
		*heard = 0
	}
	for _, enabled := range []bool{true, true, false} {
		if err := f.service.SetDeleteOnLastTab(f.ctx, OwnerID, nil, enabled); err != nil {
			t.Fatal(err)
		}
		want("a choice", 1)
	}
	revision := f.owner().ClosePreferenceRevision
	for _, count := range []int{1, 0} {
		if err := f.service.RememberClose(f.ctx, OwnerID, revision); err != nil {
			t.Fatal(err)
		}
		want("a remembered answer", count)
	}

	refused := errors.New("the store is closed to writes")
	f.repo.beforeCAS = func() error { return refused }
	if err := f.service.SetDeleteOnLastTab(f.ctx, OwnerID, nil, true); !errors.Is(err, refused) {
		t.Fatal(err)
	}
	want("a write that was not attempted", 0)
	calls := f.repo.casCalls
	f.repo.beforeCAS = func() error { return ErrConflict }
	if err := f.service.SetDeleteOnLastTab(f.ctx, OwnerID, nil, true); !errors.Is(err, ErrConflict) || f.repo.casCalls != calls+closePreferenceAttempts {
		t.Fatalf("%v after %d writes", err, f.repo.casCalls-calls)
	}
	want("a conflict", 0)
}

// The answer to the write is lost after it was saved: the devices are told,
// the write is not repeated, and a replay that finds it saved is silent.
func TestClosePreferenceTellsOfAnUnconfirmedWrite(t *testing.T) {
	for name, save := range map[string]func(*Service, context.Context, int64) error{
		"choice": func(s *Service, ctx context.Context, _ int64) error {
			return s.SetDeleteOnLastTab(ctx, OwnerID, nil, true)
		},
		"remembered": func(s *Service, ctx context.Context, revision int64) error {
			return s.RememberClose(ctx, OwnerID, revision)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, heard := closePreferenceFixture(t)
			lost := errors.New("the answer was lost")
			f.repo.beforeCAS = func() error {
				saved := f.owner()
				expected := saved.Revision
				saved.Revision++
				saved.ClosePreferenceRevision++
				saved.DeleteSandboxOnLastTab = true
				if err := f.repo.memoryRepository.ReplaceOwnerCAS(f.ctx, expected, saved); err != nil {
					return err
				}
				return &writeoutcome.UnconfirmedError{Err: lost}
			}
			before, calls := f.owner().ClosePreferenceRevision, f.repo.casCalls
			if err := save(f.service, f.ctx, before); !errors.Is(err, lost) || *heard != 1 || f.repo.casCalls != calls+1 {
				t.Fatalf("%v, heard %d times after %d writes", err, *heard, f.repo.casCalls-calls)
			}
			f.repo.beforeCAS = nil
			if err := f.service.RememberClose(f.ctx, OwnerID, before); err != nil || *heard != 1 || !f.owner().DeleteSandboxOnLastTab {
				t.Fatalf("replay = %v, heard %d times", err, *heard)
			}
		})
	}
}

// A revocation that wins the first write ends a device's request; the
// browser's goes on.
func TestClosePreferenceChecksTheDeviceAtEveryWrite(t *testing.T) {
	for _, fromDevice := range []bool{true, false} {
		f, heard := closePreferenceFixture(t)
		login, err := f.service.MobileLogin(f.ctx, f.input(f.freshCode()))
		if err != nil {
			t.Fatal(err)
		}
		principal, err := f.service.AuthenticateMobile(f.ctx, login.Token)
		if err != nil {
			t.Fatal(err)
		}
		f.repo.beforeCAS = func() error {
			f.repo.beforeCAS = nil
			return f.service.RevokeAllMobileDevices(f.ctx, OwnerID)
		}
		device := principal.Device
		if !fromDevice {
			device = nil
		}
		err = f.service.SetDeleteOnLastTab(f.ctx, OwnerID, device, true)
		var rejected *MobileAuthError
		if fromDevice && (!errors.As(err, &rejected) || rejected.Reason != MobileRevoked || f.owner().DeleteSandboxOnLastTab || *heard != 0) {
			t.Fatalf("device: %v, heard %d times", err, *heard)
		}
		if !fromDevice && (err != nil || !f.owner().DeleteSandboxOnLastTab || *heard != 1) {
			t.Fatalf("browser: %v, heard %d times", err, *heard)
		}
	}
}
