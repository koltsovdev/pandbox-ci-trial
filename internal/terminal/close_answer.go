package terminal

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/session"
)

func (s *Service) AnswerClose(ctx context.Context, ownerID, sessionID, id, answer string) (CloseOperation, error) {
	ctx, cancel := s.guardMutation(ctx)
	defer cancel()
	choice := CloseAnswer(answer)
	if !choice.valid() || id == "" || len(id) > CloseKeyLimit {
		return CloseOperation{}, ErrInvalidCloseRequest
	}
	repository, ok := s.repository.(CloseRepository)
	if !ok || s.closePolicy == nil {
		return CloseOperation{}, ErrClosePolicyUnavailable
	}
	release, err := s.acquireWorkspaceOperation(ctx, ownerID, sessionID)
	if err != nil {
		return CloseOperation{}, err
	}
	defer release()
	op, err := repository.LoadTabClose(ctx, id)
	if err != nil {
		return op, err
	}
	if op.OwnerID != ownerID || op.SessionID != sessionID {
		return CloseOperation{}, ErrNotFound
	}
	return s.answerLoadedClose(ctx, repository, op, choice)
}

func (s *Service) answerLoadedClose(ctx context.Context, repository CloseRepository, op CloseOperation, answer CloseAnswer) (CloseOperation, error) {
	if op.Answer != "" && op.Answer != answer {
		return op, ErrConflict
	}
	if op.State == CloseDeleted || op.State == CloseKept {
		return op, nil
	}
	if op.State != CloseQuestion && op.State != CloseDeleting {
		return op, ErrConflict
	}
	if answer != AnswerKeep {
		if err := s.validateCloseConsent(ctx, op); err != nil {
			return op, err
		}
	}
	next, err := s.acceptCloseAnswer(ctx, repository, op, answer)
	if err != nil {
		return op, err
	}
	return s.applyCloseAnswer(ctx, repository, next)
}

func (s *Service) validateCloseConsent(ctx context.Context, op CloseOperation) error {
	tabs, err := s.repository.ListTerminals(ctx, op.SessionID)
	if err != nil {
		return err
	}
	for _, tab := range tabs {
		if tab.RejectedBeforeAcceptance() {
			continue
		}
		// Consent cannot delete work opened after its question.
		if tab.CreatedAt.After(op.CreatedAt) || tab.ClosedAt == nil && tab.CloseOperationID == "" {
			return ErrConflict
		}
	}
	return nil
}

func (s *Service) acceptCloseAnswer(ctx context.Context, repository CloseRepository, op CloseOperation, answer CloseAnswer) (CloseOperation, error) {
	if op.Answer == "" && answer == AnswerDeleteAndRemember {
		revision, err := s.closePolicy.ClosePreferenceRevision(ctx, op.OwnerID)
		if err != nil {
			return op, err
		}
		op.PreferenceRevision = revision
	}
	op.Answer, op.State = answer, CloseDeleting
	if answer == AnswerKeep {
		op.State = CloseKept
	}
	return op, repository.SaveTabClose(ctx, op)
}

func (s *Service) applyCloseAnswer(ctx context.Context, repository CloseRepository, op CloseOperation) (CloseOperation, error) {
	if op.State == CloseKept {
		return op, nil
	}
	if err := s.deleteAfterClose(ctx, op); err != nil {
		if !errors.Is(err, session.ErrOperationPending) {
			s.logPendingClose(op, err)
		}
		return op, nil
	}
	completed := op
	completed.State = CloseDeleted
	if err := repository.SaveTabClose(ctx, completed); err != nil {
		s.logPendingClose(op, err)
		return op, nil
	}
	return completed, nil
}

func (s *Service) deleteAfterClose(ctx context.Context, op CloseOperation) error {
	if op.Answer == AnswerDeleteAndRemember {
		if err := s.closePolicy.RememberClose(ctx, op.OwnerID, op.PreferenceRevision); err != nil {
			return err
		}
	}
	_, err := s.sessions.Delete(ctx, op.OwnerID, op.SessionID, true)
	return err
}
