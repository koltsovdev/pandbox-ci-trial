package conversation

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
)

const (
	AnswerPending   = "pending"
	AnswerCancelled = "cancelled"
	AnswerExecuted  = "executed"
	AnswerFailed    = "failed"

	answerCommand      = "question_answer"
	cancelBeforeAnswer = "question_undo"
	answerDelay        = 5 * time.Second
)

// QuestionAction is immutable. Deadline and Access are private, and only
// the pending action needs the revocation boundaries.
type QuestionAction struct {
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
	UndoUntil      string              `bson:"-" json:"undo_until,omitempty"`
	CanUndo        bool                `bson:"-" json:"can_undo"`
}

func QuestionTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

func (a QuestionAction) View(now time.Time) *QuestionAction {
	if !a.Deadline.IsZero() {
		a.UndoUntil = QuestionTime(a.Deadline)
	}
	a.CanUndo = a.State == AnswerPending && now.Before(a.Deadline)
	a.Access = auth.DeferredAccess{}
	return &a
}

func (q *Question) pending() bool { return q.Action != nil && q.Action.State == AnswerPending }

// AnswerCheck distinguishes explicit revocation from an ordinary sign-out.
type AnswerCheck func(context.Context, string, auth.DeferredAccess) (string, error)

func (s *Service) SetAnswerCheck(check AnswerCheck) { s.checkAnswer = check }

type QuestionActionRequest struct {
	AnswerRequest
	Access   auth.DeferredAccess
	Cancel   bool
	ActionID string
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

// ApplyQuestionAction admits a deferred answer or cancels by action ID
// or original key. Replay is also available after the runner has stopped.
func (s *Service) ApplyQuestionAction(ctx context.Context, in QuestionActionRequest) (QuestionAction, error) {
	in.Text = strings.TrimSpace(in.Text)
	if in.ActionID != "" {
		if !in.Cancel || len(in.ActionID) > maxKeyLength || in.IdempotencyKey != "" {
			return QuestionAction{}, ErrInvalidInput
		}
	} else if in.Number <= 0 || in.IdempotencyKey == "" || len(in.IdempotencyKey) > maxKeyLength ||
		!in.Cancel && (in.Choice < 0 || in.Choice == 0 && in.Text == "") {
		return QuestionAction{}, ErrInvalidInput
	}
	if len(in.Text) > questionAnswerBytes {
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
		if op.Kind == cancelBeforeAnswer {
			return &QuestionAction{Kind: "answer", ConversationID: c.ID, Number: in.Number, State: AnswerCancelled}, "", nil
		}
		if op.Kind != answerCommand || !in.Cancel && op.Fingerprint != in.fingerprint() {
			return nil, "", ErrIdempotencyConflict
		}
		id = op.OperationID
	}
	for _, q := range c.Questions {
		if q.Action != nil && q.Action.ID == id {
			return q.Action, id, nil
		}
	}
	outcome, found, err := s.storedOperation(ctx, c, id)
	if err != nil {
		return nil, "", err
	}
	if found && outcome.Kind == answerCommand && outcome.QuestionAction != nil {
		return outcome.QuestionAction, id, nil
	}
	if found || in.ActionID != "" {
		return nil, "", ErrQuestionNotFound
	}
	return nil, id, nil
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
			if !in.Cancel || existing.State != AnswerPending || !r.now().Before(existing.Deadline) {
				return resolvedAnswer(*existing, in.Cancel)
			}
			q := r.question(existing.Number)
			r.finishAnswer(q, AnswerCancelled, "")
			return r.saveAction(*q.Action)
		}
		q := r.question(in.Number)
		if id != "" && in.Cancel {
			if r.finishedCount() >= finishedAdmission || r.backlogged.Load() {
				return QuestionAction{}, ErrBacklog
			}
			// The answer reserved the key but never stored its pending state.
			// Record its cancellation without disturbing a later action.
			orphan := Question{Action: &QuestionAction{ID: id, Kind: "answer", ConversationID: r.conv.ID, Number: in.Number}}
			r.finishAnswer(&orphan, AnswerCancelled, "")
			return r.saveAction(*orphan.Action)
		}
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
		if r.finishedCount() >= finishedAdmission || r.backlogged.Load() {
			return QuestionAction{}, ErrBacklog
		}
		if id == "" {
			cmd := OperationCommand{ConversationID: r.conv.ID, OperationID: newMessageID(), Kind: answerCommand,
				Role: Primary, QuestionNumber: in.Number, IdempotencyKey: in.IdempotencyKey, Fingerprint: in.fingerprint(), CreatedAt: r.now()}
			if in.Cancel {
				cmd.Kind = cancelBeforeAnswer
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
				return QuestionAction{Kind: "answer", ConversationID: r.conv.ID, Number: in.Number, State: AnswerCancelled}, nil
			}
			id = cmd.OperationID
		}
		action := QuestionAction{ID: id, Kind: "answer", ConversationID: r.conv.ID, Number: in.Number,
			State: AnswerPending, Choice: in.Choice, Text: in.Text, Deadline: r.now().Add(answerDelay), Access: in.Access}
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
	a := *q.Action
	a.State, a.ReasonCode, a.Reason = state, reason, answerFailureReasons[reason]
	a.Access = auth.DeferredAccess{}
	q.Action = &a
	now := r.now()
	started := a.Deadline.Add(-answerDelay)
	if a.Deadline.IsZero() {
		started = now
	}
	op := Operation{ConversationID: r.conv.ID, ID: a.ID, Kind: answerCommand, Role: Primary, State: OperationCompleted,
		RequestedAt: started, CompletedAt: &now, QuestionAction: &a}
	if state == AnswerFailed {
		op.State = OperationFailed
	}
	r.conv.FinishedOperations = append(r.conv.FinishedOperations, op)
	r.dirty = true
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
		if q := r.question(a.Number); q == nil || q.Action != a {
			delete(s.retry, a)
		}
	}
	var first *QuestionAction
	var due time.Time
	for i := range r.conv.Questions {
		q := &r.conv.Questions[i]
		if !q.pending() {
			continue
		}
		at := q.Action.Deadline
		if retry, ok := s.retry[q.Action]; ok {
			at = retry
		}
		if first == nil || at.Before(due) || at.Equal(due) && q.Action.ID < first.ID {
			first, due = q.Action, at
		}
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

func (s *answerSchedule) execute(r *runner) {
	a := s.armed
	s.armed = nil
	r.executeAnswer(*a)
	// Unconfirmed storage or permission read. Never spin at an expired
	// deadline or turn an unknown save into a failure.
	if q := r.question(a.Number); q != nil && q.Action == a {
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
		key := strings.Repeat(":", maxKeyLength) + a.ID
		in := AnswerRequest{OwnerID: r.conv.OwnerID, ConversationID: r.conv.ID, Number: a.Number, Choice: a.Choice, Text: a.Text, IdempotencyKey: key}
		_, err = r.admitQuestionAnswer(in, q, true)
		switch {
		case err == nil, errors.Is(err, ErrUnconfirmed), errors.Is(err, ErrConflict), errors.Is(err, ErrBacklog):
			return
		case errors.Is(err, ErrInboxFull):
			reason = "inbox_full"
		case errors.Is(err, ErrUnavailable):
			reason = "conversation_not_active"
		case errors.Is(err, ErrStopped):
			reason = "conversation_stopped"
		case errors.Is(err, ErrMessageTooLarge):
			reason = "message_too_large"
		case errors.Is(err, ErrUnsupportedCommand):
			reason = "unsupported_command"
		default:
			reason = "answer_failed"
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
