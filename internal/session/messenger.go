package session

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/repositories"
)

type MessengerMode string

const (
	MessengerOff     MessengerMode = "off"
	MessengerAll     MessengerMode = "all"
	MessengerProject MessengerMode = "project"
)

// MessengerPosition is the common interpretation of the legacy all bit
// and the optional project scope. Unknown stored scopes fail closed.
func MessengerPosition(all bool, scope string) MessengerMode {
	switch {
	case scope == string(MessengerProject):
		return MessengerProject
	case scope == "" && all:
		return MessengerAll
	default:
		return MessengerOff
	}
}

func (r Record) MessengerMode() MessengerMode {
	return MessengerPosition(r.Messenger, r.MessengerScope)
}

func (mode MessengerMode) Enabled() bool { return mode == MessengerAll || mode == MessengerProject }

// Known reports one of the three positions.
func (mode MessengerMode) Known() bool { return mode == MessengerOff || mode.Enabled() }

// ValidMessengerCreate checks the optional wire scope and its repository
// before a create can have side effects. The repository ID is canonical.
func ValidMessengerCreate(all bool, scope, repository string) bool {
	if scope == "" {
		return true
	}
	_, err := repositories.ParseID(repository)
	return scope == string(MessengerProject) && !all && err == nil
}

type MessengerRepository interface {
	CompareAndSetSessionMessenger(ctx context.Context, ownerID, id string, from, to MessengerMode, revision int64, now time.Time) (bool, error)
}

// ChangeMessenger applies one conditional update to the sandbox's fields.
// A same-mode write advances the CAS revision before recovery can
// confirm the former mode; Off has no such write.
func (s *Service) ChangeMessenger(ctx context.Context, ownerID, id string, from, to MessengerMode, revision int64) (bool, error) {
	if !from.Known() || !to.Known() || !from.Enabled() && !to.Enabled() {
		return false, ErrInvalidInput
	}
	ctx, release := s.guardMutation(ctx)
	defer release()
	store, ok := s.repository.(MessengerRepository)
	if !ok {
		return false, errors.New("sandbox messenger repository is unavailable")
	}
	return store.CompareAndSetSessionMessenger(ctx, ownerID, id, from, to, revision, s.now().UTC())
}
