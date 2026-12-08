package auth

import (
	"context"
	"errors"
)

func (s *Service) DeleteOnLastTab(ctx context.Context, ownerID string) (bool, error) {
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	return owner.DeleteSandboxOnLastTab, err
}

func (s *Service) SetDeleteOnLastTab(ctx context.Context, ownerID string, enabled bool) error {
	if s.durable == nil {
		return errors.New("durable owner repository is unavailable")
	}
	for range 8 {
		owner, err := s.repository.OwnerByID(ctx, ownerID)
		if err != nil {
			return err
		}
		revision := owner.Revision
		owner.Revision++
		owner.DeleteSandboxOnLastTab = enabled
		owner.ClosePreferenceRevision++
		owner.UpdatedAt = s.now().UTC()
		err = s.durable.ReplaceOwnerCAS(ctx, revision, owner)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}

// RememberClose only applies to the preference revision captured with the
// answer. A later account edit must win over replay of an older answer.
func (s *Service) ClosePreferenceRevision(ctx context.Context, ownerID string) (int64, error) {
	owner, err := s.repository.OwnerByID(ctx, ownerID)
	return owner.ClosePreferenceRevision, err
}
func (s *Service) RememberClose(ctx context.Context, ownerID string, expected int64) error {
	if s.durable == nil {
		return errors.New("durable owner repository is unavailable")
	}
	for range 8 {
		owner, err := s.repository.OwnerByID(ctx, ownerID)
		if err != nil {
			return err
		}
		if owner.ClosePreferenceRevision != expected {
			return nil
		}
		revision := owner.Revision
		owner.Revision++
		owner.ClosePreferenceRevision++
		owner.DeleteSandboxOnLastTab = true
		owner.UpdatedAt = s.now().UTC()
		err = s.durable.ReplaceOwnerCAS(ctx, revision, owner)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrConflict
}
