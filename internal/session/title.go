package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/terminaltitle"
)

var ErrInvalidTitle = errors.New("invalid session title")

// ErrRenameSuperseded: the outcome of a rename was not confirmed, and the
// stored session now carries another title than before and than the one
// requested. A newer rename won; Rename returns the stored session with it.
var ErrRenameSuperseded = errors.New("session rename superseded")

// renameReadbackTimeout bounds the read that settles an unconfirmed rename.
const renameReadbackTimeout = 5 * time.Second

func (s *Service) Rename(ctx context.Context, owner, id, title string) (Record, error) {
	title, valid := terminaltitle.Normalize(title)
	if !valid {
		return Record{}, ErrInvalidTitle
	}
	ctx, release := s.guardMutation(ctx)
	defer release()
	repo, ok := s.repository.(interface {
		UpdateSessionTitle(context.Context, string, string, string) (Record, error)
	})
	if !ok {
		return Record{}, errors.New("session title update is unavailable")
	}
	before, err := s.ownedSession(ctx, owner, id)
	if err != nil {
		return Record{}, err
	}
	saved, err := repo.UpdateSessionTitle(ctx, owner, id, title)
	if err == nil {
		return publicRecord(saved), nil
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) {
		return Record{}, err
	}
	return s.settleRename(ctx, owner, id, title, before.Title, err)
}

// settleRename reads back a rename whose write failed without a definite
// answer: the store may have committed it with its acknowledgement lost.
// The stored title decides. The requested one: the rename is confirmed.
// Another than before: a newer rename won (ErrRenameSuperseded, with the
// stored session). The one before, or no answer: the write stays
// unconfirmed. The title before can also be a newer rename back to it, so
// that outcome is not a failure either. A read-back error keeps only the
// write error's identity: a missing session after an unconfirmed write is
// not a definite not-found answer.
func (s *Service) settleRename(ctx context.Context, owner, id, title, previous string, writeErr error) (Record, error) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renameReadbackTimeout)
	defer cancel()
	stored, err := s.ownedSession(readCtx, owner, id)
	switch {
	case err != nil:
		return Record{}, fmt.Errorf("%w (read back: %s)", writeErr, err.Error())
	case stored.Title == title:
		return publicRecord(stored), nil
	case stored.Title != previous:
		return publicRecord(stored), ErrRenameSuperseded
	default:
		return Record{}, writeErr
	}
}

func (s *Service) ownedSession(ctx context.Context, owner, id string) (Record, error) {
	record, err := s.repository.SessionByID(ctx, id)
	if err != nil {
		return Record{}, err
	}
	if record.OwnerID != owner {
		return Record{}, ErrNotFound
	}
	return record, nil
}
