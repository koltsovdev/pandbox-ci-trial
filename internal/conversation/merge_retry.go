package conversation

import (
	"errors"
	"fmt"
	"time"
)

// Only the reads share the batch timeout. Each card has its own absolute
// write limit, measured from the original end of its Undo countdown.
const (
	preflightTimeout = 8 * time.Second
	decisionMaxDelay = 10 * time.Minute
)

// Immutable and private to the stored action. Neither a restart nor a
// sibling waking the watch may shorten a host's requested pause.
type mergeReadRetry struct {
	Since time.Time     `bson:"since"`
	At    time.Time     `bson:"at,omitempty"`
	Delay time.Duration `bson:"delay,omitempty"`
}

func (a *QuestionAction) needsPreflight(now time.Time) bool {
	return a != nil && a.State == AnswerPending && a.Decision != MergeReturn && !now.Before(a.Deadline)
}

func (a *QuestionAction) due(now time.Time) bool {
	return a.needsPreflight(now) && (a.ReadRetry == nil || !now.Before(a.ReadRetry.At))
}

// Do not spend the last seconds on a read that cannot get a full budget.
func (a *QuestionAction) canStartRead(now time.Time) bool {
	return a.due(now) && !now.Add(preflightTimeout).After(a.Deadline.Add(decisionMaxDelay))
}

func (a QuestionAction) writeExpired(now time.Time) bool {
	return a.Decision != MergeReturn && !now.Before(a.Deadline.Add(decisionMaxDelay))
}

func (a QuestionAction) waitingSince() string {
	if a.Kind == mergeCommand && a.State == AnswerPending && a.ReadRetry != nil {
		return QuestionTime(a.ReadRetry.Since)
	}
	return ""
}

func (r *runner) retryDecision(m MergeRequest, err error) {
	a := *m.Action
	now := r.now()
	if a.writeExpired(now) {
		r.rejectDecision(&m, "decision_expired")
		return
	}
	next := mergeReadRetry{Since: now}
	if a.ReadRetry != nil {
		next = *a.ReadRetry
	}
	if a.Decision == MergeReturn {
		// Return stays on the ordinary watch. Only publish the first miss.
		if a.ReadRetry != nil {
			return
		}
	} else {
		switch {
		case next.Delay == 0:
			next.Delay = time.Second
		case next.Delay < 15*time.Second:
			next.Delay = min(15*time.Second, 2*next.Delay)
		default:
			next.Delay = 30 * time.Second
		}
		wait := next.Delay
		var pause interface{ RetryAfter(time.Time) time.Duration }
		if errors.As(err, &pause) {
			// Round up to the precision of the stored deadline.
			if remaining := pause.RetryAfter(now); remaining > 0 {
				wait = (remaining - time.Nanosecond).Truncate(time.Millisecond) + time.Millisecond
			}
		}
		limit := a.Deadline.Add(decisionMaxDelay)
		next.At = limit
		if wait <= limit.Sub(now)-preflightTimeout {
			next.At = now.Add(wait)
		}
	}
	a.State, a.StartedAt, a.ReadRetry = AnswerPending, time.Time{}, &next
	if m.Action.State == DecisionExecuting {
		m.Choice = nil
	}
	m.Action = &a
	r.replaceMergeRequest(m)
}

func expiredDecisionReason(decision string) string {
	outcome := "Not merged."
	if decision == MergeClose {
		outcome = "Not closed."
	}
	return fmt.Sprintf("%s Pandbox could not send it to GitLab within %g minutes. Decide again.", outcome, decisionMaxDelay.Minutes())
}
