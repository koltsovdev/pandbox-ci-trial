package execution

import (
	"context"
	"errors"
	"fmt"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	providerHoldMin             = time.Second
	providerHoldMax             = 30 * time.Second
	providerIdleWake            = time.Hour
	providerMinimumWake         = time.Second
	providerSchedulePassTimeout = 3 * time.Minute
)

type providerHoldReason int

const (
	providerHeldByReadiness providerHoldReason = iota
	providerHeldByFence
	providerHeldByAdmission
)

// A due wait that cannot start yet is held with its own backoff, so it never
// makes the scheduler poll every second. Released admission lifts admission
// holds at once; a recovery pass still revisits every wait.
type providerHold struct {
	until  time.Time
	delay  time.Duration
	reason providerHoldReason
}

func (s *Service) holdProvider(id string, reason providerHoldReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdProviderLocked(id, reason)
}

func (s *Service) holdProviderLocked(id string, reason providerHoldReason) {
	if s.providerHolds == nil {
		s.providerHolds = map[string]providerHold{}
	}
	hold := s.providerHolds[id]
	hold.delay = min(max(2*hold.delay, providerHoldMin), providerHoldMax)
	hold.until = s.currentTime().Add(hold.delay)
	hold.reason = reason
	s.providerHolds[id] = hold
}

// Reserving and holding share s.mu, so a release cannot slip between a refused
// reservation and its admission hold.
func (s *Service) reserveProviderRetry(id, sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if acquired, err := s.reserveLocked(id, sessionID, true); err != nil || !acquired {
		s.holdProviderLocked(id, providerHeldByAdmission)
		return false
	}
	delete(s.providerHolds, id)
	return true
}

// The caller holds s.mu; foreground capacity was just released.
func (s *Service) wakeAdmissionHeldProvidersLocked() {
	woke := false
	for id, hold := range s.providerHolds {
		if hold.reason == providerHeldByAdmission {
			hold.until = time.Time{}
			s.providerHolds[id] = hold
			woke = true
		}
	}
	if woke {
		s.wakeProviderSchedulerLocked()
	}
}

// A newly persisted wait has a due time the sleeping scheduler has not seen.
func (s *Service) wakeProviderScheduler() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakeProviderSchedulerLocked()
}

func (s *Service) wakeProviderSchedulerLocked() {
	select {
	case s.providerWakeLocked() <- struct{}{}:
	default:
	}
}

func (s *Service) providerWakeLocked() chan struct{} {
	if s.providerWake == nil {
		s.providerWake = make(chan struct{}, 1)
	}
	return s.providerWake
}

// The previous attempt must be terminal, committed and drained before a new
// runtime ID is allocated. An unreachable or undrained process holds the wait.
func (s *Service) providerFenceDrained(ctx context.Context, sandbox session.Record, r Record) bool {
	var observed agentExecutionResponse
	process := providerProcess(r)
	request := map[string]any{"type": "execution.inspect", "request_id": appRuntime.NewRequestID("provider-fence"), "runtime_incarnation": r.RuntimeIncarnation, "execution_id": process.ID}
	if err := appRuntime.CallAgent(ctx, s.runtime.(appRuntime.AgentRuntime), sandbox.RuntimeIdentity(), request, &observed); err != nil {
		s.logger.WarnContext(ctx, "provider_retry_fence_unavailable", "execution_id", r.ID, "attempt", r.Provider.Attempt, "error", err)
		return false
	}
	remote := observed.Execution
	return remote.ID == process.ID && remote.RuntimeIncarnation == r.RuntimeIncarnation && remote.Status.Terminal() && remote.ResourceState == "drained" && remote.OutputComplete
}

// providerDueAt is when a durable wait next needs the scheduler: its attempt
// time, postponed by a hold, but never later than its deadline.
func (s *Service) providerDueAt(r Record) (time.Time, bool) {
	if r.Status != StateRetryWaiting || r.Provider == nil || r.Provider.NextAttemptAt == nil {
		return time.Time{}, false
	}
	due := *r.Provider.NextAttemptAt
	s.mu.Lock()
	if hold, held := s.providerHolds[r.ID]; held && hold.until.After(due) {
		due = hold.until
	}
	s.mu.Unlock()
	if r.DeadlineAt != nil && r.DeadlineAt.Before(due) {
		due = *r.DeadlineAt
	}
	return due, true
}

// NextProviderWake restores a single manager scheduler from durable waits. No
// execution slot or per-execution goroutine is held during a capacity delay.
func (s *Service) NextProviderWake(ctx context.Context) time.Duration {
	records, err := s.repository.ListIncompleteExecutions(ctx)
	if err != nil {
		return providerMinimumWake
	}
	delay := providerIdleWake
	waiting := map[string]bool{}
	for _, r := range records {
		if due, ok := s.providerDueAt(r); ok {
			waiting[r.ID] = true
			delay = min(delay, max(providerMinimumWake, due.Sub(s.now())))
		}
	}
	s.retireProviderHolds(waiting)
	return delay
}

// retireProviderHolds forgets the holds of executions that no longer wait.
func (s *Service) retireProviderHolds(waiting map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.providerHolds {
		if !waiting[id] {
			delete(s.providerHolds, id)
		}
	}
}

// ReconcileProviderWaits starts due provider retries outside the global
// Reconcile: it takes no inventory, never closes admission, and visits only
// waits whose attempt time and hold have elapsed.
func (s *Service) ReconcileProviderWaits(ctx context.Context) error {
	if err := s.beginOperation(); err != nil {
		return err
	}
	defer s.creating.Done()
	ctx, release := s.guardMutation(ctx)
	defer release()
	records, err := s.repository.ListIncompleteExecutions(ctx)
	if err != nil {
		return fmt.Errorf("list incomplete executions: %w", err)
	}
	var result error
	for _, r := range records {
		result = errors.Join(result, s.reconcileDueProviderWait(ctx, r))
	}
	return result
}

// reconcileDueProviderWait reconciles one wait whose attempt time and hold have
// elapsed; any other record is left to its own owner.
func (s *Service) reconcileDueProviderWait(ctx context.Context, r Record) error {
	if due, ok := s.providerDueAt(r); !ok || due.After(s.now()) {
		return nil
	}
	sandbox, err := s.sessions.Get(ctx, r.OwnerID, r.SessionID)
	if err != nil {
		return err
	}
	return s.reconcileProvider(ctx, sandbox, r)
}

// RunProviderScheduler wakes on the next durable wait or on released
// admission until ctx ends.
func (s *Service) RunProviderScheduler(ctx context.Context) {
	s.mu.Lock()
	wake := s.providerWakeLocked()
	s.mu.Unlock()
	timer := time.NewTimer(s.NextProviderWake(ctx))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-wake:
		}
		timer.Reset(s.runProviderSchedulePass(ctx))
	}
}

// runProviderSchedulePass starts the due waits within one bounded pass and
// returns the delay until the next durable wait.
func (s *Service) runProviderSchedulePass(ctx context.Context) time.Duration {
	passCtx, cancel := context.WithTimeout(ctx, providerSchedulePassTimeout)
	defer cancel()
	if err := s.ReconcileProviderWaits(passCtx); err != nil && ctx.Err() == nil {
		s.logger.WarnContext(ctx, "provider_retry_schedule_pending", "error", err)
	}
	return s.NextProviderWake(passCtx)
}
