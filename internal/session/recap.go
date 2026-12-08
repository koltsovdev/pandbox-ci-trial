package session

import (
	"context"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/recap"
)

// SetRecapChangeNotifier wires the read-model notification before the service
// starts accepting updates.
func (s *Service) SetRecapChangeNotifier(changed func(string)) { s.recapChanged = changed }

func (r Record) VisibleRecap() *recap.Record {
	if r.TaskDescription != "" || !recap.Enabled(r.RecapEnabled) {
		return nil
	}
	return r.Recap
}

func (s *Service) BeginRecapHeader(ctx context.Context, owner, id, summary string) (context.Context, func(), error) {
	repo, ok := s.repository.(interface {
		BeginRecapHeader(context.Context, string, string, string) (context.Context, func(), error)
	})
	if !ok {
		return nil, nil, errors.New("session recap header dispatch is unavailable")
	}
	return repo.BeginRecapHeader(ctx, owner, id, summary)
}

func (s *Service) SetRecapEnabled(ctx context.Context, owner, id string, expected int64, enabled bool) (Record, error) {
	ctx, release := s.guardMutation(ctx)
	defer release()
	current, err := s.Get(ctx, owner, id)
	if err != nil {
		return Record{}, err
	}
	if !current.IsHeadless() || current.Status == StateDeleted {
		return Record{}, ErrInvalidInput
	}
	if expected < 0 || expected == math.MaxInt64 || current.RecapSettingRevision != expected {
		return current, recap.ErrRevisionConflict
	}
	repo, ok := s.repository.(interface {
		UpdateSessionRecapSetting(context.Context, Record, bool) (Record, error)
	})
	if !ok {
		return Record{}, errors.New("session recap setting is unavailable")
	}
	saved, err := repo.UpdateSessionRecapSetting(ctx, current, enabled)
	if err == nil && s.recapChanged != nil {
		s.recapChanged(owner)
	}
	return publicRecord(saved), err
}
