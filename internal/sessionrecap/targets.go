package sessionrecap

import (
	"context"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type recapTarget struct {
	tab      *terminal.Record
	previous *recap.Record
}

func (b sourceBindings) targets(s session.Record, source recap.Source) []recapTarget {
	if s.LaunchMode == session.LaunchHeadless {
		return []recapTarget{{previous: s.Recap}}
	}
	var targets []recapTarget
	for _, tab := range b.terminals[source.ThreadID] {
		targets = append(targets, recapTarget{tab: &tab, previous: tab.Recap})
	}
	return targets
}

// Advancing the marker independently preserves observed turns when the bounded
// window moves before the next scheduled summary can be published.
func (w *Worker) advanceCadence(ctx context.Context, s session.Record, bindings sourceBindings, source recap.Source) ([]recapTarget, error) {
	targets := bindings.targets(s, source)
	updated := targets[:0]
	for _, target := range targets {
		previous := target.previous
		if source.Native != nil && previous != nil && previous.ThreadID == source.ThreadID && previous.Cadence != nil {
			count := recap.CountCompleted(previous, source)
			if count.Count > previous.Cadence.Count {
				write, cancel := context.WithTimeout(ctx, 3*time.Second)
				ok, err := w.Repository.AdvanceRecapCadence(write, s, target.tab, bindings.conversation, previous, *count)
				cancel()
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				baseline := *previous
				baseline.Cadence = count
				target.previous = &baseline
			}
		}
		updated = append(updated, target)
	}
	return updated, nil
}

// A resumed conversation can be visible in several live tabs. Generate once
// when any projection is due, using its newest previous recap as context.
func planRefresh(targets []recapTarget, source recap.Source, now time.Time) (previous *recap.Record, due, idle bool) {
	for _, target := range targets {
		cadence, targetIdle := recap.Due(target.previous, source, now)
		due, idle = due || cadence || targetIdle, idle || targetIdle
		candidate := target.previous
		if candidate != nil && candidate.ThreadID == source.ThreadID && (previous == nil || candidate.UpdatedAt.After(previous.UpdatedAt)) {
			previous = candidate
		}
	}
	return
}

type recapRefresh struct {
	session      session.Record
	executionID  string
	conversation *recap.ConversationSource
	targets      []recapTarget
	source       recap.Source
	observedAt   time.Time
	idle         bool
}

// Each projection retains its own generation/runtime/binding fence. A tab
// rebound during inference must not prevent still-bound siblings from updating.
func (w *Worker) saveTargets(ctx context.Context, refresh recapRefresh, value string) (saved, rejected int, err error) {
	defer func() {
		if saved != 0 && w.Changed != nil {
			w.Changed(refresh.session.OwnerID)
		}
	}()
	for _, target := range refresh.targets {
		result := checkpoint(target.previous, refresh.source, value, refresh.executionID, refresh.observedAt, refresh.idle)
		ok, saveErr := w.saveTarget(ctx, refresh, target, result)
		if ok {
			saved++
		} else if saveErr == nil {
			rejected++
		}
		if saveErr != nil {
			return saved, rejected, saveErr
		}
	}
	return saved, rejected, nil
}

func (w *Worker) saveTarget(ctx context.Context, refresh recapRefresh, target recapTarget, result *recap.Record) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if refresh.conversation != nil {
		return w.Repository.(recapConversationRepository).SaveConversationRecap(ctx, refresh.session, *refresh.conversation, result)
	}
	return w.Repository.SaveSessionRecap(ctx, refresh.session, target.tab, result)
}
