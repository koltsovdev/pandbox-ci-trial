package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// Questions an agent puts to the user. A question lives in the document of
// its conversation, so one save closes it and admits the answer as a user
// message: the two cannot disagree.

// The journal events of the two question tools.
const (
	questionAskRequest   = "user.question.ask"
	questionCloseRequest = "user.question.close"
)

const (
	// openQuestionLimit bounds the open questions of one agent.
	openQuestionLimit = 3
	// closedQuestionLimit is how many closed questions a conversation keeps.
	closedQuestionLimit = 20
)

// The states of a question. Only an answered one is the user's decision.
const (
	QuestionOpen       = "open"
	QuestionAnswered   = "answered"
	QuestionWithdrawn  = "withdrawn"   // by its agent (close_question)
	QuestionRoomClosed = "room_closed" // its conversation ended first
)

// questionAnswerLabel is the first line of a message with the user's decision.
const questionAnswerLabel = "Answer from the Questions page:"

var (
	ErrQuestionNotFound = errors.New("question not found")
	// ErrQuestionClosed: the question has an answer already, was withdrawn
	// or its conversation ended.
	ErrQuestionClosed = errors.New("question is closed")
	// ErrAnswerTooLong: the stored answer is bounded with its question.
	ErrAnswerTooLong = errors.New("answer is too long")
)

// Question is one stored question. A closed one keeps its wording, images
// and outcome. The feed event keeps the whole form.
type Question struct {
	// Action is immutable once assigned. A save replaces the whole value.
	Action       *QuestionAction `bson:"action,omitempty" json:"-"`
	Number       int64           `bson:"number" json:"number"`
	QuestionForm `bson:",inline"`
	Images       []QuestionImage `bson:"images,omitempty" json:"images,omitempty"`
	State        string          `bson:"state" json:"state"`
	AskedAt      time.Time       `bson:"asked_at" json:"asked_at"`
	ClosedAt     *time.Time      `bson:"closed_at,omitempty" json:"closed_at,omitempty"`
	// Choice is the chosen option's number, 0 when the user wrote an answer
	// of their own. Answer is that answer, or the comment on the choice.
	Choice      int    `bson:"choice,omitempty" json:"choice,omitempty"`
	ChoiceLabel string `bson:"choice_label,omitempty" json:"choice_label,omitempty"`
	Answer      string `bson:"answer,omitempty" json:"answer,omitempty"`
	MessageID   string `bson:"message_id,omitempty" json:"message_id,omitempty"`
	CloseReason string `bson:"close_reason,omitempty" json:"close_reason,omitempty"`
}

// QuestionStore holds what the questions of all conversations share.
type QuestionStore interface {
	// NextQuestionNumber returns a number the owner has not used yet.
	NextQuestionNumber(ctx context.Context, ownerID string) (int64, error)
	// QuestionRooms reads the owner's conversations that have questions or
	// watched merge requests, with what a QuestionView shows of each.
	QuestionRooms(ctx context.Context, ownerID string) ([]QuestionRoom, error)
	BranchChoices
}

// SetQuestionStore enables questions; it is called before recovery.
func (s *Service) SetQuestionStore(store QuestionStore) { s.questions = store }

// AsksQuestions reports whether the conversation was created with questions
// to the user.
func (c Conversation) AsksQuestions() bool {
	return c.Configuration != nil && c.Configuration.AskQuestions
}

// questionTools reports whether the next process of role gets the question
// tools and their rules.
func (r *runner) questionTools(role Role) bool {
	return role == Primary && r.conv.AsksQuestions() && r.service.questions != nil && r.runtimeOffers(appRuntime.CapabilityUserQuestionsV1)
}

type questionRequestEvent struct {
	Type          string          `json:"type"`
	PeerRequestID string          `json:"peer_request_id"`
	DeadlineAt    time.Time       `json:"deadline_at"`
	Arguments     json.RawMessage `json:"arguments"`

	form    questionInput
	images  []QuestionImage
	refusal execution.PeerDecision
}

// questionRequest applies one call of the question tools by role's current
// process. The question, its event and the answer to the call are saved
// together; a call read again after a restart gets the saved answer.
func (r *runner) questionRequest(from Role, sequence uint64, request *questionRequestEvent) {
	a := r.conv.Participant(from)
	if sequence <= a.Cursor || !request.DeadlineAt.After(r.service.now()) {
		return
	}
	executionID := a.ExecutionID
	if decision, seen := a.peerOutcome(request.PeerRequestID); seen {
		r.replyPeer(from, executionID, request.PeerRequestID, decision)
		return
	}
	if a.peerBacklogFull() {
		r.replyPeer(from, executionID, request.PeerRequestID, execution.PeerDecision{Code: "peer_backlog", Message: "Too many requests wait behind unfinished output; try again later."})
		return
	}
	r.touch()
	var decision execution.PeerDecision
	switch code, reason := r.questionRefusal(from); {
	case code != "":
		decision = execution.PeerDecision{Code: code, Message: reason}
	case request.Type == questionAskRequest:
		decision = r.askQuestion(from, request)
	case request.Type == mergeRequestRequest:
		decision = r.requestMerge(from, request.Arguments)
	default:
		decision = r.withdrawQuestion(from, request.Arguments)
	}
	a.rememberPeer(request.PeerRequestID, sequence, decision)
	r.dirty = true
	r.afterSave(func() { r.replyPeer(from, executionID, request.PeerRequestID, decision) })
	r.save()
}

// questionRefusal checks what does not depend on the arguments.
func (r *runner) questionRefusal(from Role) (code, reason string) {
	a := r.conv.Participant(from)
	if from != Primary || r.fenced || r.ctx.Err() != nil || r.conv.Status != StatusActive || r.closing() ||
		a.Ending != nil || a.StartTools == nil || !a.StartTools.Questions {
		return "questions_unavailable", "This agent cannot put questions to the user."
	}
	return "", ""
}

func (r *runner) questionLimitRefusal() string {
	var open []string
	for _, question := range r.conv.Questions {
		if question.State == QuestionOpen {
			open = append(open, fmt.Sprintf("#%d", question.Number))
		}
	}
	if len(open) >= openQuestionLimit {
		return fmt.Sprintf(
			"No question was created: %s are still open, the limit is %d. Wait for an answer, or call %s for one that is no longer needed.",
			strings.Join(open, ", "), openQuestionLimit, closeQuestionTool)
	}
	return ""
}

func invalidQuestion(reason string) execution.PeerDecision {
	return execution.PeerDecision{Code: "invalid_question", Message: "No question was created. " + reason}
}

func (r *runner) askQuestion(from Role, request *questionRequestEvent) execution.PeerDecision {
	if request.refusal.Code != "" {
		return request.refusal
	}
	if reason := r.questionLimitRefusal(); reason != "" {
		return execution.PeerDecision{Code: "too_many_questions", Message: reason}
	}
	if len(request.images) != len(request.form.sources) {
		// Preparation may have skipped a full queue before an answer freed a slot.
		return execution.PeerDecision{Code: "export_unavailable", Message: "No question was created. The images were not prepared. Try again later."}
	}
	number, err := r.nextQuestionNumber()
	if err != nil {
		return execution.PeerDecision{Code: "store_unavailable", Message: "No question was created: Pandbox could not number it. Try again later."}
	}
	if !request.DeadlineAt.After(r.service.now()) {
		return execution.PeerDecision{Code: "expired", Message: "No question was created. The request expired."}
	}
	question := Question{Number: number, QuestionForm: request.form.QuestionForm, Images: request.images, State: QuestionOpen, AskedAt: r.now()}
	r.conv.Questions = append(slices.Clone(r.conv.Questions), question)
	r.record(EventUserQuestion, from, question.askedData())
	return execution.PeerDecision{OK: true, Message: fmt.Sprintf(
		"Question #%d is open. The answer arrives later as a user message. Do not wait or poll: do work that does not depend on it, or end your turn.", number)}
}

func (r *runner) nextQuestionNumber() (int64, error) {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	number, err := r.service.questions.NextQuestionNumber(ctx, r.conv.OwnerID)
	if err != nil {
		r.service.logger.Warn("conversation could not number a question", "conversation_id", r.conv.ID, "error", err)
	}
	return number, err
}

func (r *runner) withdrawQuestion(from Role, arguments json.RawMessage) execution.PeerDecision {
	number, reason, refusal := readQuestionClose(arguments)
	if refusal != "" {
		return execution.PeerDecision{Code: "invalid_request", Message: refusal}
	}
	if request := r.conv.mergeRequest(number); request != nil {
		if request.Action.Active() && request.Action.State != AnswerPending {
			return execution.PeerDecision{Code: "decision_in_progress", Message: "A decision is already being checked in " + request.site() + "."}
		}
		r.closeDecision(*request, QuestionWithdrawn, "question_withdrawn")
		r.recordMergeRequest(from, *request, QuestionWithdrawn, map[string]any{"close_reason": reason})
		r.dropMergeRequest(number)
		if request.Host == githubHost {
			return execution.PeerDecision{OK: true, Message: fmt.Sprintf("Question #%d is closed. Pandbox stopped watching %s. Nothing changed in GitHub.", number, request.reference())}
		}
		return execution.PeerDecision{OK: true, Message: fmt.Sprintf("Merge request #%d is not watched any more. Nothing changed in GitLab.", number)}
	}
	question := r.question(number)
	switch {
	case question == nil:
		return execution.PeerDecision{Code: "unknown_question", Message: fmt.Sprintf("You have no question #%d.", number)}
	case question.State == QuestionAnswered:
		return execution.PeerDecision{Code: "question_answered", Message: fmt.Sprintf("The user has already answered #%d: the answer is a message in this chat.", number)}
	case question.State != QuestionOpen:
		return execution.PeerDecision{Code: "question_closed", Message: fmt.Sprintf("Question #%d is already closed.", number)}
	}
	r.closeQuestion(from, number, QuestionWithdrawn, func(q *Question) { q.CloseReason = reason })
	return execution.PeerDecision{OK: true, Message: fmt.Sprintf("Question #%d is closed.", number)}
}

// question finds the current question by number. It returns
// nil when it has none.
func (r *runner) question(number int64) *Question {
	for i := range r.conv.Questions {
		if r.conv.Questions[i].Number == number {
			return &r.conv.Questions[i]
		}
	}
	return nil
}

// closeQuestion ends an open question and records it. finish sets what the
// state needs. The stored list keeps the wording and the outcome of the
// newest closed questions only.
func (r *runner) closeQuestion(role Role, number int64, state string, finish func(*Question)) {
	questions := slices.Clone(r.conv.Questions)
	index := slices.IndexFunc(questions, func(q Question) bool { return q.Number == number })
	now := r.now()
	closed := &questions[index]
	if closed.pending() && state != QuestionAnswered {
		code := "question_withdrawn"
		if state == QuestionRoomClosed {
			code = "room_closed"
		}
		r.finishAnswer(closed, AnswerFailed, code)
	}
	closed.QuestionForm = QuestionForm{Question: closed.Question, BlocksTask: closed.BlocksTask}
	closed.State, closed.ClosedAt = state, &now
	if finish != nil {
		finish(closed)
	}
	r.record(EventUserQuestion, role, closed.closedData())
	// In the order of their end, so the oldest ones leave first.
	last := questions[index]
	questions = append(slices.Delete(questions, index, index+1), last)
	r.keepRecentQuestions(questions)
}

func (r *runner) keepRecentQuestions(questions []Question) {
	excess := -closedQuestionLimit
	for _, question := range questions {
		if question.State != QuestionOpen {
			excess++
		}
	}
	r.conv.Questions = slices.DeleteFunc(questions, func(q Question) bool {
		if q.State == QuestionOpen || excess <= 0 {
			return false
		}
		excess--
		return true
	})
	r.dirty = true
}

// closeRoomQuestions ends the open questions and the watched merge requests of
// a conversation that ends.
func (r *runner) closeRoomQuestions() {
	r.closeRoomMergeRequests()
	for _, question := range r.conv.Questions {
		if question.State == QuestionOpen {
			r.closeQuestion(Primary, question.Number, QuestionRoomClosed, nil)
		}
	}
}

// AnswerRequest is the user's decision on one question: an option by its
// number, a text of their own, or an option with a comment.
type AnswerRequest struct {
	OwnerID        string
	ConversationID string
	Number         int64
	Choice         int
	Text           string
	IdempotencyKey string
}

func (request AnswerRequest) fingerprint() string {
	return messageFingerprint(Primary, "question", request.Text, []string{strconv.FormatInt(request.Number, 10), strconv.Itoa(request.Choice)})
}

// AnswerQuestion closes an open question with the user's decision and
// admits it as a user message, in one save. A question that is closed
// already answers ErrQuestionClosed; a repeated key answers its message.
func (s *Service) AnswerQuestion(ctx context.Context, request AnswerRequest) (Message, error) {
	request.Text = strings.TrimSpace(request.Text)
	switch {
	case request.Number <= 0 || request.Choice < 0 || request.Choice == 0 && request.Text == "" ||
		request.IdempotencyKey == "" || len(request.IdempotencyKey) > maxKeyLength:
		return Message{}, ErrInvalidInput
	case utf8.RuneCountInString(request.Text) > maxMessageChars:
		return Message{}, ErrAnswerTooLong
	}
	p, err := s.loadConversation(ctx, request.OwnerID, request.ConversationID, false, nil)
	if err != nil {
		return Message{}, err
	}
	if p.Status.Terminal() {
		m, found, err := s.replayStoredKey(ctx, p, request.IdempotencyKey, request.fingerprint())
		if err == nil && !found {
			err = ErrQuestionClosed
		}
		return m, err
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		return Message{}, err
	}
	// As in SendMessage: a caller that left never reads the answer.
	answer := make(chan Message, 1)
	err = r.call(ctx, func() error {
		m, err := r.answerQuestion(request)
		answer <- m
		return err
	})
	if !commandAnswered(err) {
		return Message{}, err
	}
	return <-answer, err
}

func (r *runner) answerQuestion(request AnswerRequest) (Message, error) {
	if err := r.confirmMemory(); err != nil {
		return Message{}, err
	}
	question := r.question(request.Number)
	if question == nil {
		return Message{}, ErrQuestionNotFound
	}
	if question.State != QuestionOpen || question.pending() {
		ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
		defer cancel()
		m, replayed, err := r.replayKey(ctx, request.IdempotencyKey, request.fingerprint(),
			func(MessagePayload) (Message, error) { return Message{}, ErrQuestionClosed })
		if !replayed {
			if question.pending() {
				return Message{}, &AnswerConflict{Action: *question.Action}
			}
			err = ErrQuestionClosed
		}
		return m, err
	}
	return r.admitQuestionAnswer(request, question, false)
}

func (r *runner) admitQuestionAnswer(request AnswerRequest, question *Question, deferred bool) (Message, error) {
	if request.Choice > len(question.Options) {
		return Message{}, ErrInvalidInput
	}
	label := ""
	if request.Choice > 0 {
		label = question.Options[request.Choice-1].Label
	}
	return r.sendWithAdmission(SendRequest{To: Primary, Text: answerText(*question, request.Choice, label, request.Text), Delivery: DeliverySteer,
		FromWeb: true, IdempotencyKey: request.IdempotencyKey, question: request.Number,
		about: question.aboutAnswer(request.Choice, label, request.Text)}, request.fingerprint(),
		func(payload MessagePayload) (Message, error) {
			// A sandbox that waits for its recovery fails the message at
			// once: the question stays open for a later answer.
			if r.admissionRecoveryRequired(Primary) {
				return Message{}, ErrUnavailable
			}
			return r.admitWith(payload, func() {
				r.closeQuestion(Primary, request.Number, QuestionAnswered, func(q *Question) {
					if deferred {
						// Keep the full action in the archive. The card stores its text in Answer.
						action := *r.finishAction(*q.Action, AnswerExecuted, "")
						action.Text = ""
						q.Action = &action
					} else {
						q.Action = nil
					}
					q.Choice, q.ChoiceLabel, q.Answer, q.MessageID = request.Choice, label, request.Text, payload.MessageID
				})
			})
		})
}

// answerText is what the agent reads: V1 writes the label, and the text
// makes sense without the question at hand.
func answerText(question Question, choice int, label, text string) string {
	decision := text
	if choice > 0 {
		if decision = label; !question.yesNo() {
			decision = fmt.Sprintf("%d. %s", choice, label)
		}
		if text != "" {
			decision = strings.TrimRight(decision, ".") + ". " + text
		}
	}
	return fmt.Sprintf("%s\n#%d %s → %s", questionAnswerLabel, question.Number, question.Question, decision)
}

// askedData is the whole form as the event of the feed carries it.
func (q Question) askedData() map[string]any {
	options := make([]map[string]any, 0, len(q.Options))
	for _, option := range q.Options {
		options = append(options, map[string]any{"label": option.Label, "pros": option.Pros, "cons": option.Cons, "effort_hours": option.EffortHours})
	}
	data := map[string]any{"question_id": q.Number, "phase": "asked", "question": q.Question, "context": q.Context, "problem": q.Problem,
		"options": options, "recommended": q.Recommended, "reason": q.Reason, "blocks_task": q.BlocksTask}
	if q.Details != "" {
		data["details"] = q.Details
	}
	return data
}

// closedData names the question again: its first event can be older than
// the kept history.
func (q Question) closedData() map[string]any {
	data := map[string]any{"question_id": q.Number, "phase": q.State, "question": q.Question}
	if q.State == QuestionAnswered {
		data["message_id"] = q.MessageID
	}
	if q.Choice > 0 {
		data["choice"], data["choice_label"] = q.Choice, q.ChoiceLabel
	}
	for name, value := range map[string]string{"answer": q.Answer, "close_reason": q.CloseReason} {
		if value != "" {
			data[name] = value
		}
	}
	return data
}
