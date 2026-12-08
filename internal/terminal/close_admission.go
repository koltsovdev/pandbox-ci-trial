package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

type closeAttempt struct {
	service    *Service
	repository CloseRepository
	operation  CloseOperation
}

func (s *Service) loadCloseAttempt(ctx context.Context, request closeRequest) (*closeAttempt, error) {
	repository, ok := s.repository.(CloseRepository)
	if !ok {
		return nil, ErrClosePolicyUnavailable
	}
	identity := request.terminalID
	if identity == "" {
		identity = request.sessionID + ":" + request.key
	}
	op, err := repository.LoadTabClose(ctx, closeOperationID(request.ownerID, identity))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if errors.Is(err, ErrNotFound) || op.State == CloseFailed {
		op, err = s.acceptTabClose(ctx, repository, request, identity)
		if err != nil {
			return nil, err
		}
	}
	if request.force && op.State == CloseClosing && !op.Force {
		op.Force = true
		if err := repository.SaveTabClose(ctx, op); err != nil {
			return nil, err
		}
	}
	return &closeAttempt{s, repository, op}, nil
}

func (s *Service) acceptTabClose(ctx context.Context, repository CloseRepository, request closeRequest, identity string) (CloseOperation, error) {
	last, err := s.lastClosingTab(ctx, repository, request)
	if err != nil {
		return CloseOperation{}, err
	}
	// A sandbox close is first saved stopping: its open
	// conversation is looked up and stopped only after that save, so no
	// close is ever closing while a conversation may run. A tab closes as
	// before.
	state := CloseClosing
	if request.terminalID == "" {
		state = CloseStopping
	}
	op := CloseOperation{
		ID: closeOperationID(request.ownerID, identity), OwnerID: request.ownerID,
		SessionID: request.sessionID, TerminalID: request.terminalID, Key: request.key,
		Force: request.force, State: state, Last: last, CreatedAt: s.now().UTC(),
	}
	return op, repository.SaveTabClose(ctx, op)
}

func (s *Service) lastClosingTab(ctx context.Context, repository CloseRepository, request closeRequest) (bool, error) {
	tabs, err := s.repository.ListTerminals(ctx, request.sessionID)
	if err != nil {
		return false, err
	}
	for _, tab := range tabs {
		if tab.ID == request.terminalID || tab.EffectivePurpose() != PurposeWorkspace || tab.ClosedAt != nil || tab.RejectedBeforeAcceptance() {
			continue
		}
		other, err := repository.LoadTabClose(ctx, closeOperationID(request.ownerID, tab.ID))
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if other.State == CloseKept || other.State == CloseFailed {
			return false, nil
		}
	}
	return true, nil
}

func closeOperationID(ownerID, identity string) string {
	sum := sha256.Sum256([]byte(ownerID + ":" + identity))
	return hex.EncodeToString(sum[:])
}
