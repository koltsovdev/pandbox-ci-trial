package terminal

import (
	"context"
	"errors"
	"fmt"
)

func (a *closeAttempt) advance(ctx context.Context) (CloseOperation, error) {
	if a.operation.State == CloseDeleting {
		return a.service.applyCloseAnswer(ctx, a.repository, a.operation)
	}
	if a.operation.State == CloseStopping || (a.operation.State == CloseClosing && a.operation.TerminalID == "") {
		// Also a sandbox close saved closing before its
		// conversation is checked first.
		stopped, err := a.stopConversations(ctx)
		if err != nil {
			a.service.logPendingClose(a.operation, err)
			return a.operation, nil
		}
		if !stopped {
			return a.operation, nil
		}
	}
	if a.operation.State != CloseClosing {
		return a.operation, nil
	}
	automatic, err := a.automaticDelete(ctx)
	if err != nil {
		return a.closeFailure(ctx, err)
	}
	if automatic {
		return a.service.applyCloseAnswer(ctx, a.repository, a.operation)
	}
	finished, err := a.closeProcess(ctx)
	if err != nil {
		return a.closeFailure(ctx, err)
	}
	if !finished {
		return a.operation, nil
	}
	return a.publishCloseResult(ctx)
}

func (a *closeAttempt) automaticDelete(ctx context.Context) (bool, error) {
	if !a.operation.Last {
		return false, nil
	}
	enabled, err := a.service.closePolicy.DeleteOnLastTab(ctx, a.operation.OwnerID)
	if err != nil || !enabled {
		return false, err
	}
	if a.operation.TerminalID != "" {
		if err := a.service.persistAutomaticCloseIntent(ctx, a.operation.OwnerID, a.operation.TerminalID, a.operation.Key); err != nil {
			return false, err
		}
	}
	next := a.operation
	next.Answer, next.State = AnswerDelete, CloseDeleting
	if err := a.repository.SaveTabClose(ctx, next); err != nil {
		return false, err
	}
	a.operation = next
	return true, nil
}

func (a *closeAttempt) closeProcess(ctx context.Context) (bool, error) {
	op := a.operation
	if op.TerminalID == "" {
		return true, nil
	}
	record, err := a.service.Close(ctx, op.OwnerID, op.TerminalID, op.Key, op.Force)
	return record.ClosedAt != nil, err
}

func (a *closeAttempt) publishCloseResult(ctx context.Context) (CloseOperation, error) {
	next := a.operation
	next.State = CloseClosed
	if next.Last {
		next = a.service.closeQuestion(ctx, next)
	}
	if err := a.repository.SaveTabClose(ctx, next); err != nil {
		return a.closeFailure(ctx, err)
	}
	return next, nil
}

func (s *Service) closeQuestion(ctx context.Context, op CloseOperation) CloseOperation {
	op.State = CloseQuestion
	op.Question = "Delete the sandbox together with the last tab?"
	op.Answers = []CloseAnswer{AnswerDelete, AnswerKeep, AnswerDeleteAndRemember}
	bounded, cancel := context.WithTimeout(ctx, closeInspectionTimeout)
	defer cancel()
	report, err := s.sessions.CloseCheck(bounded, op.OwnerID, op.SessionID)
	if err != nil {
		op.InspectionUnavailable = true
	} else {
		op.Report = &report
	}
	return op
}

// A durable pending receipt is accepted, even when its dependency is down.
// Definitive rejections leave recovery and release the open-tab fence.
func (a *closeAttempt) closeFailure(ctx context.Context, cause error) (CloseOperation, error) {
	if errors.Is(cause, ErrConflict) || errors.Is(cause, ErrNotFound) {
		next := a.operation
		next.State = CloseFailed
		if err := a.repository.SaveTabClose(ctx, next); err == nil {
			return next, cause
		}
	}
	a.service.logPendingClose(a.operation, cause)
	return a.operation, nil
}

func (s *Service) logPendingClose(op CloseOperation, cause error) {
	s.logger.Warn("accepted sandbox close remains pending", "operation_id", op.ID,
		"session_id", op.SessionID, "error_type", fmt.Sprintf("%T", cause))
}
