package session

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/koltsovdev/pandbox/internal/recap"
)

// A lookup distinguishes an existing session, an observed reservation and
// ErrNotFound. Observing a reservation alone does not confirm durability.
type CreationLookup interface {
	SessionByIdempotencyKey(context.Context, string) (Record, error)
}

type CreationReservation struct {
	OwnerID            string
	RequestFingerprint string
}

func (*CreationReservation) Error() string { return "session creation key reserved" }

// ErrCreationNotAdmitted requires a confirmed write for this exact request.
var ErrCreationNotAdmitted = errors.New("session creation permanently refused")

type CreationResolver interface {
	ResolveSessionCreation(ctx context.Context, owner, key, fingerprint string) (Record, error)
}

func prepareCreation(request CreateRequest) (CreateRequest, string, error) {
	request.RepositoryID = strings.TrimSpace(request.RepositoryID)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	request.ProfileID = strings.TrimSpace(request.ProfileID)
	if request.LaunchMode == "" {
		request.LaunchMode = LaunchInteractive
	}
	if request.TaskDescription != recap.Normalize(request.TaskDescription) {
		return CreateRequest{}, "", ErrInvalidInput
	}
	request.AgentSelection = cloneAgentSelection(request.AgentSelection)
	if request.InitialTerminal != nil {
		request.InitialTerminal = cloneInitialTerminal(request.InitialTerminal)
		if request.InitialTerminal.LaunchKind == "" {
			request.InitialTerminal.LaunchKind = inferredInitialLaunchKind(request.InitialTerminal.Argv)
		}
		if request.InitialTerminal.Columns == 0 {
			request.InitialTerminal.Columns = 120
		}
		if request.InitialTerminal.Rows == 0 {
			request.InitialTerminal.Rows = 32
		}
	}
	if err := validateCreate(request); err != nil {
		return CreateRequest{}, "", err
	}
	if request.Checkout != nil {
		checkout := *request.Checkout
		request.Checkout = &checkout
	}
	request.Capabilities = normalizedCapabilities(request.Capabilities)
	fingerprint, err := createRequestFingerprint(request)
	if err != nil {
		return CreateRequest{}, "", fmt.Errorf("fingerprint session request: %w", err)
	}
	return request, fingerprint, nil
}

// ResolveCreation settles a lost create response without starting or
// advancing a sandbox. Even failed and deleted sessions remain admissions.
func (s *Service) ResolveCreation(ctx context.Context, request CreateRequest) (Record, error) {
	ctx, release := s.guardMutation(ctx)
	defer release()
	request, fingerprint, err := prepareCreation(request)
	if err != nil {
		return Record{}, err
	}
	record, err := s.resolveCreation(ctx, request, fingerprint)
	if err != nil {
		return Record{}, err
	}
	return publicRecord(record), nil
}

func (s *Service) lookupCreation(ctx context.Context, request CreateRequest, fingerprint string) (Record, error) {
	record, err := s.repository.SessionByIdempotencyKey(ctx, request.IdempotencyKey)
	var reserved *CreationReservation
	if errors.As(err, &reserved) {
		if reserved.OwnerID != request.OwnerID || reserved.RequestFingerprint != fingerprint {
			return Record{}, ErrInvalidInput
		}
		// A replay must pass the same write barrier as an explicit resolve.
		return s.resolveCreation(ctx, request, fingerprint)
	}
	if err != nil {
		return Record{}, err
	}
	return matchingSession(record, request, fingerprint)
}

func (s *Service) resolveCreation(ctx context.Context, request CreateRequest, fingerprint string) (Record, error) {
	resolver, ok := s.repository.(CreationResolver)
	if !ok {
		return Record{}, errors.New("session creation resolution unavailable")
	}
	if err := s.checkMutation(); err != nil {
		return Record{}, err
	}
	record, err := resolver.ResolveSessionCreation(ctx, request.OwnerID, request.IdempotencyKey, fingerprint)
	var reserved *CreationReservation
	switch {
	case errors.As(err, &reserved):
		if reserved.OwnerID != request.OwnerID || reserved.RequestFingerprint != fingerprint {
			return Record{}, ErrInvalidInput
		}
		return Record{}, ErrCreationNotAdmitted
	case errors.Is(err, ErrNotFound):
		// Never let a missing write result authorize Create to proceed.
		return Record{}, errors.New("session creation outcome missing")
	case err != nil:
		return Record{}, err
	}
	return matchingSession(record, request, fingerprint)
}

func matchingSession(record Record, request CreateRequest, fingerprint string) (Record, error) {
	if strings.TrimSpace(record.ID) == "" {
		return Record{}, errors.New("session creation returned an empty identity")
	}
	if record.OwnerID != request.OwnerID || record.RequestFingerprint != fingerprint {
		return Record{}, ErrInvalidInput
	}
	return record, nil
}
