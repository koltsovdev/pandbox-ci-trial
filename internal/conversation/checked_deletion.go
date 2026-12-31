package conversation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// Poll within one check budget, leaving time to persist the intent before the tentative pause expires.
const (
	deletionPauseTimeout = 30 * time.Second
	deletionCheckTimeout = 5 * time.Second
	deletionPollInterval = 25 * time.Millisecond
)

func (s *Service) DeletionActivity(ctx context.Context, owner, id string) (session.DeletionActivity, error) {
	return s.checkDeletion(ctx, owner, id, "")
}

// PauseForDeletion checks all participants and closes input in the same runner
// command. Terminal inspection must finish while runtime admission is open.
func (s *Service) PauseForDeletion(ctx context.Context, owner, id, operation string) error {
	_, err := s.checkDeletion(ctx, owner, id, operation)
	if err != nil {
		s.ResumeAfterDeletion(id, operation)
	}
	return err
}

// A late admission reply must not restore a pause the controller already lifted.
type tentativePause string

func (s *Service) ConfirmDeletion(id, operation string) {
	s.deletionPauses.CompareAndSwap(id, tentativePause(operation), operation)
}

func (s *Service) RestoreDeletion(id, operation string) {
	s.deletionPauses.Store(id, operation)
}

func (s *Service) ResumeAfterDeletion(id, operation string) {
	s.deletionPauses.CompareAndDelete(id, tentativePause(operation))
	s.deletionPauses.CompareAndDelete(id, operation)
}

func (s *Service) pauseDeletionInput(ctx context.Context, id, operation string) error {
	pause := tentativePause(operation)
	if existing, loaded := s.deletionPauses.LoadOrStore(id, pause); loaded {
		if existing == pause {
			return ctx.Err()
		}
		return session.ErrSessionBusy
	}
	// A canceled request may have stopped waiting for its runner command.
	if err := ctx.Err(); err != nil {
		s.deletionPauses.CompareAndDelete(id, pause)
		return err
	}
	// Only a tentative pause can expire. A durable intent owns admission
	// until its controller reopens the sandbox or finishes deletion.
	time.AfterFunc(deletionPauseTimeout, func() { s.deletionPauses.CompareAndDelete(id, pause) })
	return nil
}

func (s *Service) inputPaused(id string) bool {
	_, paused := s.deletionPauses.Load(id)
	return paused
}

func (s *Service) checkDeletion(ctx context.Context, owner, id, operation string) (session.DeletionActivity, error) {
	ctx, cancel := context.WithTimeout(ctx, deletionCheckTimeout)
	defer cancel()
	for {
		state, err := s.checkDeletionOnce(ctx, owner, id, operation)
		if !errors.Is(err, ErrRecovering) && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrStopped) {
			return state, err
		}
		// Recovery or a runner transition may have changed which conversation is open.
		select {
		case <-ctx.Done():
			return session.DeletionActivity{}, ctx.Err()
		case <-time.After(deletionPreparationRetryPause):
		}
	}
}

func (s *Service) checkDeletionOnce(ctx context.Context, owner, id, operation string) (session.DeletionActivity, error) {
	empty := session.DeletionActivity{}
	cid, err := s.OpenConversationID(ctx, owner, id)
	if err != nil {
		return empty, err
	}
	if cid == "" {
		if operation != "" {
			err = s.pauseDeletionInput(ctx, id, operation)
		}
		return empty, err
	}
	r, err := s.liveRunner(cid)
	if err != nil {
		return empty, err
	}
	stopping := false
	for {
		var state session.DeletionActivity
		var wait bool
		err := r.call(ctx, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := r.confirmMemory(); err != nil {
				return err
			}
			if stopping {
				for _, a := range r.conv.Participants {
					if a.Ending != nil {
						wait = true
						continue
					}
					if a.State != AgentIdle && a.State != AgentUnavailable {
						return session.ErrAgentWorking
					}
				}
				return nil
			}
			state, wait = r.deletionActivity()
			if operation == "" || wait {
				return nil
			}
			if state.DecisionPending {
				return session.ErrDecisionPending
			}
			if state.AgentWorking {
				return session.ErrAgentWorking
			}
			if err := s.pauseDeletionInput(ctx, id, operation); err != nil {
				return err
			}
			r.batch(func() {
				for _, role := range r.conv.Roles() {
					if r.conv.Participant(role).State == AgentReady {
						r.endAgent(role, AgentIdle, "sandbox_closing")
						wait = true
					}
				}
			})
			stopping = true
			return nil
		})
		if err != nil {
			return empty, err
		}
		if !wait {
			return state, nil
		}
		select {
		case <-ctx.Done():
			return empty, ctx.Err()
		case <-time.After(deletionPollInterval):
		}
	}
}

func (r *runner) deletionActivity() (session.DeletionActivity, bool) {
	c := &r.conv
	state := session.DeletionActivity{ConversationID: c.ID, MessageSeq: c.MessageSeq}
	for _, q := range c.Questions {
		if q.pending() {
			state.DecisionPending = true
		}
	}
	for _, mr := range c.MergeRequests {
		if mr.Action.Active() || r.service.mergeDecisions.active(c.ID, mr.Number) {
			state.DecisionPending = true
		}
	}
	state.AgentWorking = c.Status != StatusActive || r.closing() || len(c.Participants) == 0
	if turn := c.ControlledTurn; c.ServiceControlled && (turn == nil || (!turn.Released && r.now().Before(turn.Deadline))) {
		state.AgentWorking = true
	}
	checking := false
	for i := range c.Participants {
		a := &c.Participants[i]
		if t := a.LastTurn; t != nil {
			state.LastTurns[a.Role.index()] = fmt.Sprintf("%d/%s", t.Generation, t.TurnID)
		}
		if err := r.checkParticipantIdle(a, false); err != nil {
			var refusal *SelectionChangeRefusal
			if errors.As(err, &refusal) && refusal.Code == checkingBackgroundWork {
				checking = true
			} else {
				state.AgentWorking = true
			}
		}
	}
	return state, checking && !state.AgentWorking && !state.DecisionPending
}
