package conversation

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/auth"
)

const (
	AnswerPending     = "pending"
	DecisionExecuting = "executing"
	DecisionChecking  = "checking"
	AnswerCancelled   = "cancelled"
	AnswerExecuted    = "executed"
	AnswerFailed      = "failed"

	mergeCommand       = "merge_decision"
	cancelBeforeMerge  = "merge_undo"
	answerCommand      = "question_answer"
	cancelBeforeAnswer = "question_undo"
	answerDelay        = 5 * time.Second

	// Reserve room for pending outcomes even if the archive stops accepting writes.
	actionTextLimit = 4 << 20
)

// QuestionAction is immutable. Deadline and Access are private, and the
// access check is retained until a write can no longer return to pending.
type QuestionAction struct {
	ReadRetry    *mergeReadRetry `bson:"read_retry,omitempty" json:"-"`
	Decision     string          `bson:"decision,omitempty" json:"action,omitempty"`
	SHA          string          `bson:"sha,omitempty" json:"sha,omitempty"`
	TargetBranch string          `bson:"target_branch,omitempty" json:"target_branch,omitempty"`
	StartedAt    time.Time       `bson:"started_at,omitempty" json:"-"`
	// BranchOffered: the card let the user choose what happens to the branch.
	BranchOffered  bool                `bson:"branch_offered,omitempty" json:"-"`
	ID             string              `bson:"action_id,omitempty" json:"action_id,omitempty"`
	Kind           string              `bson:"kind" json:"kind"`
	ConversationID string              `bson:"conversation_id" json:"conversation_id"`
	Number         int64               `bson:"number" json:"number"`
	State          string              `bson:"state" json:"state"`
	Choice         int                 `bson:"choice,omitempty" json:"choice,omitempty"`
	ChoiceLabel    string              `bson:"choice_label,omitempty" json:"choice_label,omitempty"`
	Text           string              `bson:"text,omitempty" json:"text,omitempty"`
	ReasonCode     string              `bson:"reason_code,omitempty" json:"reason_code,omitempty"`
	Reason         string              `bson:"reason,omitempty" json:"reason,omitempty"`
	Deadline       time.Time           `bson:"deadline,omitempty" json:"-"`
	Access         auth.DeferredAccess `bson:"access,omitempty" json:"-"`
	WaitingSince   string              `bson:"-" json:"waiting_since,omitempty"`
	UndoUntil      string              `bson:"-" json:"undo_until,omitempty"`
	CanUndo        bool                `bson:"-" json:"can_undo"`
}

func QuestionTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

func (a QuestionAction) canUndo(now time.Time) bool {
	return a.State == AnswerPending && (a.Kind == mergeCommand || now.Before(a.Deadline))
}

func (a QuestionAction) View(now time.Time) *QuestionAction {
	if !a.Deadline.IsZero() {
		a.UndoUntil = QuestionTime(a.Deadline)
	}
	a.CanUndo = a.canUndo(now)
	a.WaitingSince = a.waitingSince()
	a.Access = auth.DeferredAccess{}
	a.ReadRetry = nil
	return &a
}

func (q *Question) pending() bool { return q.Action != nil && q.Action.State == AnswerPending }

// AnswerCheck distinguishes explicit revocation from an ordinary sign-out.
type AnswerCheck func(context.Context, string, auth.DeferredAccess) (string, error)

func (s *Service) SetAnswerCheck(check AnswerCheck) { s.checkAnswer = check }

type QuestionActionRequest struct {
	// Merge distinguishes a merge decision (or Undo by its key) from an answer.
	Merge        *MergeChoice
	TargetBranch string
	AnswerRequest
	Access   auth.DeferredAccess
	Cancel   bool
	ActionID string
}

func (in QuestionActionRequest) commandKinds() (kind, command, undo string) {
	if in.Merge != nil {
		return mergeCommand, mergeCommand, cancelBeforeMerge
	}
	return "answer", answerCommand, cancelBeforeAnswer
}

func (in QuestionActionRequest) fingerprint() string {
	if in.Merge != nil {
		return messageFingerprint(Primary, mergeCommand, in.Text, []string{strconv.FormatInt(in.Number, 10), in.Merge.Action, in.Merge.SHA, in.TargetBranch})
	}
	return in.AnswerRequest.fingerprint()
}

func (a *QuestionAction) Active() bool {
	return a != nil && (a.State == AnswerPending || a.State == DecisionExecuting || a.State == DecisionChecking)
}

type AnswerConflict struct {
	Action  QuestionAction
	Expired bool
}

func (e *AnswerConflict) Error() string {
	if e.Expired {
		return "undo expired"
	}
	return "answer already pending"
}

// ApplyQuestionAction admits an answer or decision, or cancels by action ID
// or original key. Replay is also available after the runner has stopped.
func (s *Service) ApplyQuestionAction(ctx context.Context, in QuestionActionRequest) (QuestionAction, error) {
	if in.Merge != nil {
		in.Text = in.Merge.Text
		if !in.Cancel && !in.validDecision() {
			return QuestionAction{}, ErrInvalidInput
		}
	}
	in.Text = strings.TrimSpace(in.Text)
	if in.ActionID != "" {
		if !in.Cancel || len(in.ActionID) > maxKeyLength || in.IdempotencyKey != "" {
			return QuestionAction{}, ErrInvalidInput
		}
	} else if in.Number <= 0 || in.IdempotencyKey == "" || len(in.IdempotencyKey) > maxKeyLength ||
		!in.Cancel && in.Merge == nil && (in.Choice < 0 || in.Choice == 0 && in.Text == "") {
		return QuestionAction{}, ErrInvalidInput
	}
	if utf8.RuneCountInString(in.Text) > maxMessageChars {
		return QuestionAction{}, ErrAnswerTooLong
	}
	c, err := s.loadConversation(ctx, in.OwnerID, in.ConversationID, false, nil)
	if err != nil {
		return QuestionAction{}, err
	}
	if c.Status.Terminal() {
		a, _, err := s.lookupAnswer(ctx, c, in)
		if err != nil {
			return QuestionAction{}, err
		}
		if a == nil {
			return QuestionAction{}, ErrQuestionClosed
		}
		return resolvedAnswer(*a, in.Cancel)
	}
	r, err := s.liveRunner(c.ID)
	if err != nil {
		return QuestionAction{}, err
	}
	result := make(chan QuestionAction, 1)
	err = r.call(ctx, func() error {
		action, err := r.applyQuestionAction(in)
		result <- action
		return err
	})
	if !commandAnswered(err) {
		return QuestionAction{}, err
	}
	return <-result, err
}

func resolvedAnswer(a QuestionAction, cancel bool) (QuestionAction, error) {
	if cancel && a.State != AnswerCancelled {
		return QuestionAction{}, &AnswerConflict{Action: a, Expired: true}
	}
	return a, nil
}

// lookupAnswer checks the shared key space before any card lock. A command
// without a saved action is a reservation left by an interrupted admission.
func (s *Service) lookupAnswer(ctx context.Context, c Conversation, in QuestionActionRequest) (*QuestionAction, string, error) {
	id := in.ActionID
	if id == "" {
		command, err := s.repository.CommandByKey(ctx, c.ID, in.IdempotencyKey)
		if errors.Is(err, ErrNotFound) {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", ErrUnconfirmed
		}
		op := command.Operation
		if op == nil || op.QuestionNumber != in.Number {
			return nil, "", ErrIdempotencyConflict
		}
		kind, commandKind, undoKind := in.commandKinds()
		if op.Kind == undoKind {
			return &QuestionAction{Kind: kind, ConversationID: c.ID, Number: in.Number, State: AnswerCancelled}, "", nil
		}
		if op.Kind != commandKind || !in.Cancel && op.Fingerprint != in.fingerprint() {
			return nil, "", ErrIdempotencyConflict
		}
		id = op.OperationID
	}
	for _, q := range c.Questions {
		if q.Action != nil && q.Action.ID == id {
			if q.State == QuestionAnswered && q.Action.State == AnswerExecuted {
				action := *q.Action
				action.Text = q.Answer
				return &action, id, nil
			}
			return q.Action, id, nil
		}
	}
	for _, mr := range c.MergeRequests {
		if mr.Action != nil && mr.Action.ID == id {
			return mr.Action, id, nil
		}
	}
	outcome, found, err := s.storedOperation(ctx, c, id)
	if err != nil {
		return nil, "", err
	}
	if found && outcome.QuestionAction != nil {
		return outcome.QuestionAction, id, nil
	}
	if found || in.ActionID != "" {
		return nil, "", ErrQuestionNotFound
	}
	return nil, id, nil
}

// actionTextBytes counts unarchived outcomes and the actions that will join
// them. A completed action still on its card is already counted in the archive
// queue or has been archived.
func (c *Conversation) actionTextBytes() int {
	total := 0
	for _, op := range c.FinishedOperations {
		if op.QuestionAction != nil {
			total += len(op.QuestionAction.Text)
		}
	}
	for _, q := range c.Questions {
		if q.Action.Active() {
			total += len(q.Action.Text)
		}
	}
	for _, mr := range c.MergeRequests {
		if mr.Action.Active() {
			total += len(mr.Action.Text)
		}
	}
	return total
}

func (r *runner) applyQuestionAction(in QuestionActionRequest) (QuestionAction, error) {
	if err := r.confirmMemory(); err != nil {
		return QuestionAction{}, err
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	for attempt := 0; attempt < 2; attempt++ {
		existing, id, err := r.service.lookupAnswer(ctx, r.conv, in)
		if err != nil {
			return QuestionAction{}, err
		}
		if existing != nil {
			if !in.Cancel || !existing.canUndo(r.now()) {
				return resolvedAnswer(*existing, in.Cancel)
			}
			if existing.Kind == mergeCommand {
				mr := r.conv.mergeRequest(existing.Number)
				mr.Action = r.finishAction(*existing, AnswerCancelled, "")
				r.replaceMergeRequest(*mr)
				return r.saveAction(*mr.Action)
			}
			q := r.question(existing.Number)
			r.finishAnswer(q, AnswerCancelled, "")
			return r.saveAction(*q.Action)
		}
		if !in.Cancel && r.service.inputPaused(r.conv.SessionID) {
			return QuestionAction{}, ErrSandboxClosing
		}
		kind, commandKind, undoKind := in.commandKinds()
		if id != "" && in.Cancel {
			if r.finishedCount() >= finishedAdmission || r.backlogged.Load() {
				return QuestionAction{}, ErrBacklog
			}
			// The answer reserved the key but never stored its pending state.
			// Record its cancellation without disturbing a later action.
			orphan := QuestionAction{ID: id, Kind: kind, ConversationID: r.conv.ID, Number: in.Number}
			return r.saveAction(*r.finishAction(orphan, AnswerCancelled, ""))
		}
		q := r.question(in.Number)
		var mr *MergeRequest
		if in.Merge != nil {
			mr = r.conv.mergeRequest(in.Number)
			if err := r.validateDecision(mr, in); err != nil {
				return QuestionAction{}, err
			}
		} else {
			if q == nil {
				return QuestionAction{}, ErrQuestionNotFound
			}
			if q.State != QuestionOpen || r.closing() {
				return QuestionAction{}, ErrQuestionClosed
			}
			if !in.Cancel && q.pending() {
				return QuestionAction{}, &AnswerConflict{Action: *q.Action}
			}
			if in.Choice > len(q.Options) {
				return QuestionAction{}, ErrInvalidInput
			}
		}
		if r.finishedCount() >= finishedAdmission || r.backlogged.Load() {
			return QuestionAction{}, ErrBacklog
		}
		if !in.Cancel && r.conv.actionTextBytes()+len(in.Text) > actionTextLimit {
			return QuestionAction{}, ErrBacklog
		}
		if id == "" {
			cmd := OperationCommand{ConversationID: r.conv.ID, OperationID: newMessageID(), Kind: commandKind,
				Role: Primary, QuestionNumber: in.Number, IdempotencyKey: in.IdempotencyKey, Fingerprint: in.fingerprint(), CreatedAt: r.now()}
			if in.Cancel {
				cmd.Kind = undoKind
			}
			inserted, err := r.service.repository.InsertOperationCommand(ctx, cmd)
			if err != nil {
				return QuestionAction{}, ErrUnconfirmed
			}
			// Another reservation may have won. Read it back before deciding.
			if !inserted {
				continue
			}
			if in.Cancel {
				return QuestionAction{Kind: kind, ConversationID: r.conv.ID, Number: in.Number, State: AnswerCancelled}, nil
			}
			id = cmd.OperationID
		}
		action := QuestionAction{ID: id, Kind: kind, ConversationID: r.conv.ID, Number: in.Number,
			State: AnswerPending, Choice: in.Choice, Text: in.Text, Deadline: r.now().Add(answerDelay), Access: in.Access}
		if mr != nil {
			action.Decision, action.SHA, action.TargetBranch = in.Merge.Action, in.Merge.SHA, cmp.Or(in.TargetBranch, mr.TargetBranch)
			action.BranchOffered = mr.CanDeleteBranch
			mr.Action, mr.UnseenFailure = &action, false
			r.replaceMergeRequest(*mr)
			return r.saveAction(action)
		}
		if action.Choice > 0 {
			action.ChoiceLabel = q.Options[action.Choice-1].Label
		}
		q.Action = &action
		return r.saveAction(action)
	}
	return QuestionAction{}, ErrUnconfirmed
}

func (r *runner) saveAction(action QuestionAction) (QuestionAction, error) {
	r.dirty = true
	if err := r.save(); err != nil {
		return QuestionAction{}, ErrUnconfirmed
	}
	return action, nil
}

// finishAnswer joins the card transition and the replayable outcome in
// one runner save. Only the ordinary operation archiver removes the latter.
func (r *runner) finishAnswer(q *Question, state, reason string) {
	q.Action = r.finishAction(*q.Action, state, reason)
}

func (r *runner) finishAction(a QuestionAction, state, reason string) *QuestionAction {
	return r.finishActionWithReason(a, state, reason, answerFailureReasons[reason])
}

func (r *runner) finishActionWithReason(a QuestionAction, state, code, reason string) *QuestionAction {
	a.State, a.ReasonCode, a.Reason = state, code, reason
	a.Access = auth.DeferredAccess{}
	a.ReadRetry = nil
	now := r.now()
	started := a.Deadline.Add(-answerDelay)
	if a.Deadline.IsZero() {
		started = now
	}
	commandKind := answerCommand
	if a.Kind == mergeCommand {
		commandKind = mergeCommand
	}
	op := Operation{ConversationID: r.conv.ID, ID: a.ID, Kind: commandKind, Role: Primary, State: OperationCompleted,
		RequestedAt: started, CompletedAt: &now, QuestionAction: &a}
	if state == AnswerFailed {
		op.State = OperationFailed
	}
	r.conv.FinishedOperations = append(r.conv.FinishedOperations, op)
	r.dirty = true
	return &a
}

const outcomeUnconfirmed = "outcome_unconfirmed"

var mergeFailureReasons = map[string]string{
	"merge_request_changed":   "The merge request changed or was decided in GitLab. Check its current state.",
	"merge_refused":           "GitLab refused the decision. Check the merge request before trying again.",
	"gitlab_forbidden":        "GitLab did not allow this decision.",
	outcomeUnconfirmed:        "GitLab did not confirm the decision. Check the merge request in GitLab before deciding again.",
	"question_withdrawn":      "The agent withdrew the merge request before the decision was sent.",
	"room_closed":             "The conversation ended before the decision was sent.",
	"device_revoked":          "The owner revoked the device. The decision was not sent.",
	"device_missing":          "The device record expired. The decision was not sent.",
	"credentials_changed":     "Sign-in settings changed. The decision was not sent.",
	"inbox_full":              "The agent's inbox is full. Try returning the merge request again later.",
	"conversation_not_active": "The agent cannot receive the comment right now.",
	"conversation_stopped":    "The conversation stopped before the comment was sent.",
	"message_too_large":       "The comment is too large for the agent.",
	"unsupported_command":     "The agent does not support returning a merge request.",
	"answer_failed":           "The comment could not be sent to the agent.",
}

var answerFailureReasons = map[string]string{
	"question_withdrawn":      "The agent withdrew the question before the answer was sent.",
	"room_closed":             "The conversation ended before the answer was sent.",
	"device_revoked":          "The owner revoked the device. The answer was not sent.",
	"device_missing":          "The device record expired. The answer was not sent.",
	"credentials_changed":     "Sign-in settings changed. The answer was not sent.",
	"inbox_full":              "The agent's inbox is full. Try answering again later.",
	"conversation_not_active": "The agent cannot receive the answer right now.",
	"conversation_stopped":    "The conversation stopped before the answer was sent.",
	"message_too_large":       "The answer is too large for the agent.",
	"unsupported_command":     "The agent does not support this command.",
	"answer_failed":           "The answer could not be sent.",
}

// A runner needs at most one timer. Recovery derives the schedule from
// the stored deadlines. Retry delays are local to the affected answer.
type answerSchedule struct {
	timer *time.Timer
	armed *QuestionAction
	retry map[*QuestionAction]time.Time
}

func (s *answerSchedule) stop() {
	if s.timer != nil {
		s.timer.Stop()
	}
}

func (s *answerSchedule) next(r *runner) <-chan time.Time {
	// A withdrawal or room close may have ended an action between retries.
	for a := range s.retry {
		if !r.currentAction(a) {
			delete(s.retry, a)
		}
	}
	var first *QuestionAction
	var due time.Time
	consider := func(a *QuestionAction) {
		at := a.Deadline
		if a.ReadRetry != nil && !a.ReadRetry.At.IsZero() {
			at = a.ReadRetry.At
		}
		if retry, ok := s.retry[a]; ok {
			if retry.IsZero() {
				return
			}
			at = retry
		}
		if first == nil || at.Before(due) || at.Equal(due) && a.ID < first.ID {
			first, due = a, at
		}
	}
	for i := range r.conv.MergeRequests {
		a := r.conv.MergeRequests[i].Action
		if a != nil && a.State == AnswerPending {
			consider(a)
		}
	}
	for i := range r.conv.Questions {
		q := &r.conv.Questions[i]
		if !q.pending() {
			continue
		}
		consider(q.Action)
	}
	if first != s.armed {
		s.stop()
		s.armed = first
		if first != nil {
			s.timer = time.NewTimer(due.Sub(r.now()))
		}
	}
	if first == nil {
		return nil
	}
	return s.timer.C
}

func (r *runner) currentAction(a *QuestionAction) bool {
	if a.Kind == mergeCommand {
		m := r.conv.mergeRequest(a.Number)
		return m != nil && m.Action == a
	}
	q := r.question(a.Number)
	return q != nil && q.Action == a
}

func (s *answerSchedule) execute(r *runner) {
	a := s.armed
	s.armed = nil
	if a.Kind == mergeCommand {
		// Wake the host watch once per deadline. Only a
		// fresh observation can dispatch the decision or reconcile it.
		if s.retry == nil {
			s.retry = make(map[*QuestionAction]time.Time)
		}
		if a.writeExpired(r.now()) {
			if err := r.confirmMemory(); err != nil {
				s.retry[a] = r.now().Add(time.Second)
				return
			}
			if m := r.conv.mergeRequest(a.Number); m != nil && m.Action == a {
				r.rejectDecision(m, "decision_expired")
				r.save()
			}
			return
		}
		s.retry[a] = time.Time{}
		if a.Decision != MergeReturn {
			// A failed local save can leave the same pending pointer in place
			// without scheduling a fresh attempt. Bound this fallback too.
			s.retry[a] = minTime(r.now().Add(mergeWatchPeriod), a.Deadline.Add(decisionMaxDelay))
		}
		if m := r.conv.mergeRequest(a.Number); m != nil && m.Action == a {
			watch := r.service.mergeWatches[m.Host]
			if a.Decision == MergeReturn {
				if a.ReadRetry == nil {
					watch.wakeUp()
				}
			} else if watch != nil {
				wakeWatch(watch.preflight)
			}
		}
		return
	}
	r.executeAnswer(*a)
	// Unconfirmed storage or permission read. Never spin at an expired
	// deadline or turn an unknown save into a failure.
	if r.currentAction(a) {
		if s.retry == nil {
			s.retry = make(map[*QuestionAction]time.Time)
		}
		s.retry[a] = r.now().Add(time.Second)
	}
}

func (r *runner) executeAnswer(a QuestionAction) {
	if r.confirmMemory() != nil || r.fenced {
		return
	}
	q := r.question(a.Number)
	if q == nil || !q.pending() || q.Action.ID != a.ID || r.now().Before(a.Deadline) {
		return
	}
	if r.service.checkAnswer == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
	defer cancel()
	reason, err := r.service.checkAnswer(ctx, r.conv.OwnerID, a.Access)
	if err != nil {
		return
	}
	if reason == "" {
		// This namespace exceeds the maximum external key length. Only this
		// action can replay its immutable message payload after a lost write.
		key := a.messageKey()
		in := AnswerRequest{OwnerID: r.conv.OwnerID, ConversationID: r.conv.ID, Number: a.Number, Choice: a.Choice, Text: a.Text, IdempotencyKey: key}
		_, err = r.admitQuestionAnswer(in, q, true)
		switch {
		case err == nil, errors.Is(err, ErrUnconfirmed), errors.Is(err, ErrConflict), errors.Is(err, ErrBacklog), errors.Is(err, ErrSandboxClosing):
			return
		default:
			reason = admissionFailure(err)
		}
	}
	// A wake may itself have produced an outcome after admission.
	q = r.question(a.Number)
	if q == nil || !q.pending() || q.Action.ID != a.ID {
		return
	}
	r.finishAnswer(q, AnswerFailed, reason)
	r.save()
}

func (a QuestionAction) messageKey() string { return strings.Repeat(":", maxKeyLength) + a.ID }

func admissionFailure(err error) string {
	switch {
	case errors.Is(err, ErrInboxFull):
		return "inbox_full"
	case errors.Is(err, ErrUnavailable):
		return "conversation_not_active"
	case errors.Is(err, ErrStopped):
		return "conversation_stopped"
	case errors.Is(err, ErrMessageTooLarge):
		return "message_too_large"
	case errors.Is(err, ErrUnsupportedCommand):
		return "unsupported_command"
	default:
		return "answer_failed"
	}
}
