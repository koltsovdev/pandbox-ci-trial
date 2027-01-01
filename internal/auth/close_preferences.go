package auth

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

// closePreferenceAttempts bounds the writes of one choice: each lost race to
// another change of the owner takes one.
const closePreferenceAttempts = 8

func (s *Service) DeleteOnLastTab(ctx context.Context, ownerID string) (bool, error) {
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	return owner.DeleteSandboxOnLastTab, err
}

// SetDeleteOnLastTab saves the owner's choice. device is the mobile device it
// comes from, nil for a browser: every attempt checks it against the owner it
// is about to replace. A revocation of all devices, a new password or second
// factor and the device's expiry so end the request with a *MobileAuthError. A
// revocation of this device alone is not seen here; the caller checks the device
// after reading the body.
func (s *Service) SetDeleteOnLastTab(ctx context.Context, ownerID string, device *MobileDevice, enabled bool) error {
	return s.saveClosePreference(ctx, ownerID, func(owner *Owner) (bool, error) {
		if device != nil {
			if reason := mobileDeviceState(*device, *owner, s.now().UTC()); reason != "" {
				return false, mobileRejected(reason)
			}
		}
		owner.DeleteSandboxOnLastTab = enabled
		return true, nil
	})
}

// ClosePreferenceRevision is what RememberClose compares: it only applies to
// the preference revision captured with the answer. A later account edit must
// win over replay of an older answer.
func (s *Service) ClosePreferenceRevision(ctx context.Context, ownerID string) (int64, error) {
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	return owner.ClosePreferenceRevision, err
}

func (s *Service) RememberClose(ctx context.Context, ownerID string, expected int64) error {
	return s.saveClosePreference(ctx, ownerID, func(owner *Owner) (bool, error) {
		owner.DeleteSandboxOnLastTab = true
		return owner.ClosePreferenceRevision == expected, nil
	})
}

// saveClosePreference applies change to the owner just read, again after each
// lost race; change returns false when there is nothing to save. The account
// notifier hears of a write that was saved or may have been: a repeat of the
// request could find it saved and write nothing.
func (s *Service) saveClosePreference(ctx context.Context, ownerID string, change func(*Owner) (bool, error)) error {
	if s.durable == nil {
		return errors.New("durable owner repository is unavailable")
	}
	for range closePreferenceAttempts {
		owner, err := s.repository.OwnerByID(ctx, ownerID)
		if err != nil {
			return err
		}
		if save, err := change(&owner); err != nil || !save {
			return err
		}
		revision := owner.Revision
		owner.Revision++
		owner.ClosePreferenceRevision++
		owner.UpdatedAt = s.now().UTC()
		err = s.durable.ReplaceOwnerCAS(ctx, revision, owner)
		if writeoutcome.MayHaveSaved(err) {
			s.notifyAccount(ownerID)
		}
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}
