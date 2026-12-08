package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/recap"
)

func (r Record) VisibleRecap() *recap.Record {
	if !recap.Enabled(r.RecapEnabled) {
		return nil
	}
	return r.Recap
}

// MarshalJSON uses the public recap projection while retaining the stored summary.
func (r Record) MarshalJSON() ([]byte, error) {
	type public Record
	r.Recap = r.VisibleRecap()
	return json.Marshal(public(r))
}

func (s *Service) SetRecapEnabled(ctx context.Context, owner, id string, expected int64, enabled bool) (Record, error) {
	ctx, release := s.guardMutation(ctx)
	defer release()
	current, err := s.Get(ctx, owner, id)
	if err != nil {
		return Record{}, err
	}
	if current.EffectivePurpose() != PurposeWorkspace || !agents.IsAgent(current.LaunchKind) {
		return Record{}, ErrConflict
	}
	if expected < 0 || expected == math.MaxInt64 || current.RecapSettingRevision != expected {
		return current, recap.ErrRevisionConflict
	}
	repo, ok := s.repository.(interface {
		UpdateTerminalRecapSetting(context.Context, Record, bool) (Record, error)
	})
	if !ok {
		return Record{}, errors.New("terminal recap setting is unavailable")
	}
	saved, err := repo.UpdateTerminalRecapSetting(ctx, current, enabled)
	if err == nil {
		s.notifySession(saved)
	}
	return saved, err
}
