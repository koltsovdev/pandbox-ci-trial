package conversation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

// A late write may still take effect. Only a fresh, stable observation
// after this grace period can let the owner make another decision.
const decisionGrace = time.Minute

// A delayed comment is still useful. A stale instruction to write to
// the host requires a new explicit decision.
const decisionMaxDelay = 2 * time.Minute

func (a QuestionAction) writeExpired(now time.Time) bool {
	return a.Decision != MergeReturn && now.After(a.Deadline.Add(decisionMaxDelay))
}

func (in QuestionActionRequest) validDecision() bool {
	if strings.TrimSpace(in.Merge.SHA) == "" {
		return false
	}
	switch in.Merge.Action {
	case MergeKeepBranch, MergeDeleteBranch:
		return strings.TrimSpace(in.TargetBranch) != ""
	case MergeClose:
		return true
	case MergeReturn:
		return strings.TrimSpace(in.Merge.Text) != ""
	}
	return false
}

func (r *runner) validateDecision(m *MergeRequest, in QuestionActionRequest) error {
	if m == nil || m.Stage == MergeMerged || r.closing() || r.service.mergeWatches[m.Host] == nil {
		return ErrQuestionClosed
	}
	if in.Cancel {
		return nil
	}
	if m.Action.Active() {
		return &AnswerConflict{Action: *m.Action}
	}
	// A legacy request starting after this check must still pass
	// openMergeRequest on this same runner, where it will see the action.
	if r.service.mergeDecisions.active(r.conv.ID, m.Number) {
		return m.hostError(ErrMergeDeciding)
	}
	if in.Merge.Action == MergeReturn {
		return nil
	}
	if m.Stage != MergeOpen || in.Merge.SHA != m.SHA || in.TargetBranch != "" && in.TargetBranch != m.TargetBranch {
		return m.hostError(ErrMergeRequestChanged)
	}
	if !m.CanDecide {
		return m.hostError(ErrMergeForbidden)
	}
	return nil
}

func (r *runner) failDecision(m *MergeRequest, code, reason string) {
	// Until dispatch, Choice can still identify an earlier immediate
	// decision whose result the host is only now confirming.
	if m.Action.State != AnswerPending {
		m.Choice = nil
	}
	m.Action = r.finishActionWithReason(*m.Action, AnswerFailed, code, m.siteText(reason))
	m.UnseenFailure = true
}

// A direct refusal normally returns the open card immediately. ErrChanged
// can move it into checks, so wait for the watch to confirm visibility.
func (r *runner) rejectDecision(m *MergeRequest, code string) {
	r.rejectDecisionWithReason(m, code, mergeFailureReasons[code])
}

func (r *runner) rejectDecisionWithReason(m *MergeRequest, code, reason string) {
	r.failDecision(m, code, reason)
	if m.Stage == MergeOpen && code != "merge_request_changed" {
		m.UnseenFailure = false
	}
	r.replaceMergeRequest(*m)
}

// If the watch disappears with the agent's question, keep the failed
// comment under the same retention limit as other closed questions.
func (r *runner) closeDecision(m MergeRequest, state, reason string) {
	if m.Action.Active() {
		if m.Action.State == AnswerPending {
			m.Action = r.finishActionWithReason(*m.Action, AnswerFailed, reason, m.siteText(mergeFailureReasons[reason]))
		} else {
			m.Action = r.finishActionWithReason(*m.Action, AnswerFailed, "outcome_unconfirmed", m.siteText("The conversation ended before Pandbox could confirm the outcome. Check the merge request in GitLab."))
		}
	}
	if m.Action == nil || m.Action.State != AnswerFailed {
		return
	}
	q := Question{Number: m.Number, State: state, AskedAt: m.Since, QuestionForm: QuestionForm{Question: m.name(), BlocksTask: true}, Action: m.Action}
	now := r.now()
	q.ClosedAt, q.CloseReason = &now, m.Action.Reason
	r.keepRecentQuestions(append(r.conv.Questions, q))
}

func (r *runner) recoverDecisions() {
	for _, m := range r.conv.MergeRequests {
		if !m.Action.Active() || m.Action.State == AnswerPending {
			continue
		}
		if m.Action.State == DecisionExecuting {
			r.markChecking(m)
		}
		r.service.mergeWatches[m.Host].wakeUp()
	}
}

func (r *runner) markChecking(m MergeRequest) {
	a := *m.Action
	a.State = DecisionChecking
	m.Action = &a
	r.replaceMergeRequest(m)
	r.save()
}

func (a QuestionAction) matchesHead(seen *mergerequest.MergeRequest) bool {
	return a.SHA == seen.SHA && a.TargetBranch == seen.TargetBranch
}

func stableOpen(seen *mergerequest.MergeRequest) bool {
	if seen.State != mergerequest.MergeRequestOpened || seen.SHA == "" || seen.TargetBranch == "" {
		return false
	}
	switch seen.MergeStatus {
	case "checking", "unchecked", "preparing", "merging", "locked", "approvals_syncing", "merge_in_progress", "rebase_in_progress", "merge_after", "merge_when_pipeline_succeeds":
		return false
	}
	return true
}

// Only the watch may start a deferred change. The read must have started
// after the deadline. A read racing Undo or a different action is stale.
func (r *runner) observeDecision(m MergeRequest, seen *mergerequest.MergeRequest, permission *bool, started time.Time) error {
	a := m.Action
	if seen == nil {
		if a.State == AnswerPending {
			r.failDecision(&m, "gitlab_forbidden", mergeFailureReasons["gitlab_forbidden"])
			r.replaceMergeRequest(m)
			return nil
		}
		if a.State != DecisionChecking || started.Before(a.StartedAt.Add(decisionGrace)) {
			return nil
		}
		// The watch reports a missing token, rejected credentials or a
		// request no longer visible to the token. Transient errors bypass
		// this path entirely. Do not infer that the request is still open.
		r.failDecision(&m, "outcome_unconfirmed", "Pandbox lost access to GitLab. The outcome of the decision is unknown. Check the merge request in GitLab.")
		r.replaceMergeRequest(m)
		return r.endMergeRequest(m, mergeLost, m.siteText("Pandbox lost access to GitLab and stopped watching this merge request. The outcome of the decision is unknown."))
	}
	failAndObserve := func(code string) error {
		r.failDecision(&m, code, mergeFailureReasons[code])
		r.replaceMergeRequest(m)
		return r.observeWaiting(m, seen, m.CanDecide)
	}
	terminal := seen.State == mergerequest.MergeRequestMerged || seen.State == mergerequest.MergeRequestClosed
	changed := seen.SHA != "" && seen.SHA != a.SHA || seen.TargetBranch != "" && seen.TargetBranch != a.TargetBranch
	if terminal {
		matches := a.State != AnswerPending && a.matchesHead(seen) && (seen.State == mergerequest.MergeRequestClosed) == (a.Decision == MergeClose)
		if !matches {
			return failAndObserve("merge_request_changed")
		}
		return r.observeWaiting(m, seen, m.CanDecide)
	}
	if changed && a.Decision != MergeReturn {
		return failAndObserve("merge_request_changed")
	}
	if a.State != AnswerPending {
		if a.State == DecisionChecking && !started.Before(a.StartedAt.Add(decisionGrace)) && stableOpen(seen) && a.matchesHead(seen) {
			return failAndObserve("outcome_unconfirmed")
		}
		return nil
	}
	if a.writeExpired(r.now()) {
		r.rejectDecision(&m, "decision_expired")
		return nil
	}
	if seen.State != mergerequest.MergeRequestOpened || seen.SHA == "" {
		return nil
	}
	if a.Decision != MergeReturn && (seen.Draft || seen.Pipeline != nil && (!seen.Pipeline.Finished() || seen.Pipeline.Failed())) {
		return failAndObserve("merge_request_changed")
	}
	if started.Before(a.Deadline) {
		if a.Decision == MergeReturn && (seen.Draft || seen.Pipeline != nil && seen.Pipeline.Failed()) {
			return nil
		}
		return r.observeWaiting(m, seen, m.CanDecide)
	}
	if a.Decision != MergeReturn {
		if permission == nil || !a.matchesHead(seen) {
			r.rejectDecision(&m, "gitlab_unavailable")
			return nil
		}
		if !*permission || !seen.CanMerge {
			m.CanDecide = false
			r.rejectDecision(&m, "gitlab_forbidden")
			return nil
		}
	}
	if r.service.checkAnswer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	reason, err := r.service.checkAnswer(ctx, r.conv.OwnerID, a.Access)
	if err != nil {
		return err
	}
	if reason != "" {
		r.rejectDecision(&m, reason)
		return nil
	}
	if a.Decision == MergeReturn {
		return r.returnDeferred(m, seen)
	}
	return r.dispatchDecision(m, seen.MergeStatus)
}

func (r *runner) returnDeferred(m MergeRequest, seen *mergerequest.MergeRequest) error {
	a := m.Action
	comment := a.Text
	if seen.SHA != a.SHA {
		comment = fmt.Sprintf("The comment was about commit %s. A newer commit %s has since appeared. %s", a.SHA, seen.SHA, comment)
	}
	choice := &MergeChoice{Action: MergeReturn, SHA: a.SHA, Text: a.Text}
	key := a.messageKey()
	err := r.admitMergeMessage(m, key, mergeMessageFingerprint(key), mergeMessage{choice: choice,
		outcome: "returned to you: " + comment + "\nIt is still open. After the changes call " + requestMergeTool + " again.",
		settle: func() {
			r.finishAction(*a, AnswerExecuted, "")
			r.recordMergeRequest(Primary, m, mergeReturned, choice.data())
			r.dropMergeRequest(m.Number)
		},
	})
	if err != nil && r.currentAction(a) && !errors.Is(err, ErrUnconfirmed) && !errors.Is(err, ErrConflict) && !errors.Is(err, ErrBacklog) {
		r.rejectDecision(&m, admissionFailure(err))
	}
	return err
}

// The durable executing transition precedes the only host mutation.
// The worker never writes conversation state and cannot block other cards.
func (r *runner) dispatchDecision(m MergeRequest, mergeStatus string) error {
	a := *m.Action
	now := r.now()
	if a.writeExpired(now) {
		r.rejectDecision(&m, "decision_expired")
		return nil
	}
	a.State, a.StartedAt = DecisionExecuting, now
	a.Access = auth.DeferredAccess{}
	m.Action = &a
	m.Choice = &MergeChoice{Action: a.Decision, SHA: a.SHA, Text: a.Text}
	r.replaceMergeRequest(m)
	if err := r.save(); err != nil {
		if !r.fenced {
			r.markChecking(m)
		}
		return err
	}
	owner, watch := r.conv.OwnerID, r.service.mergeWatches[m.Host]
	r.service.wg.Go(func() {
		ctx, cancel := context.WithTimeout(r.ctx, mergeDecisionTimeout)
		defer cancel()
		// Persistence or scheduling can also have crossed the limit.
		expired := a.writeExpired(r.now())
		var err error
		switch {
		case expired:
		case a.Decision == MergeClose:
			err = watch.Close(ctx, owner, m.ref())
		default:
			err = watch.Merge(ctx, owner, m.ref(), a.SHA, a.Decision == MergeDeleteBranch)
		}
		r.postWait(r.ctx, func() {
			current := r.conv.mergeRequest(m.Number)
			if current == nil || current.Action != m.Action || r.fenced {
				return
			}
			switch {
			case expired:
				r.rejectDecision(current, "decision_expired")
			case errors.Is(err, mergerequest.ErrChanged):
				r.rejectDecision(current, "merge_request_changed")
			case errors.Is(err, mergerequest.ErrAuthorizationRejected), errors.Is(err, mergerequest.ErrResourceNotFound):
				r.rejectDecision(current, "gitlab_forbidden")
			case errors.Is(err, mergerequest.ErrRateLimited):
				r.rejectDecision(current, "gitlab_limited")
			case errors.Is(err, mergerequest.ErrInvalidRequest):
				r.rejectDecisionWithReason(current, "merge_refused", m.refusalReason(a.Decision, mergeStatus))
			default:
				r.markChecking(*current)
				watch.wakeUp()
				return
			}
			r.save()
		})
	})
	return nil
}
