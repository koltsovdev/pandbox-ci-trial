package conversation

import (
	"cmp"
	"context"
	"reflect"
	"slices"

	"github.com/koltsovdev/pandbox/internal/session"
)

// closedQuestionPage is how many closed questions the list serves.
const closedQuestionPage = 50

// QuestionRoom is one conversation with questions as the store holds it.
type QuestionRoom struct {
	Conversation Conversation
	Sandbox      *session.DisplayIdentity
	Repository   string
	// Outcomes are the finished states of its answer messages, by ID.
	Outcomes map[string]string
}

// QuestionView is a question with the place it was asked in.
type QuestionView struct {
	Action     *QuestionAction `json:"action,omitempty"`
	LastAction *QuestionAction `json:"last_action,omitempty"`
	Question
	ConversationID string                   `json:"conversation_id"`
	SessionID      string                   `json:"session_id"`
	Sandbox        *session.DisplayIdentity `json:"sandbox,omitempty"`
	Repository     string                   `json:"repository,omitempty"`
	// MessageState is the state of the message with the answer; empty when
	// it is no longer kept.
	MessageState string `json:"message_state,omitempty"`
	// Merge: the card of a merge request, without options.
	Merge *MergeRequest `json:"merge,omitempty"`
}

// QuestionList is what the owner's Questions page shows.
type QuestionList struct {
	AnswerMaxChars int            `json:"answer_max_chars"`
	ServerTime     string         `json:"server_time"`
	Pending        []QuestionView `json:"pending"`
	Open           []QuestionView `json:"open"`
	Closed         []QuestionView `json:"closed"`
	// Merges are the merge requests that wait for a decision. A page from
	// before them would take a card without options for a broken question.
	Merges []QuestionView `json:"merges"`
}

// Questions lists the questions of the owner's conversations and the merge
// requests that wait for a decision: the open ones that block a task first,
// then the others, each group oldest first; the closed ones newest first. A
// question closed by its conversation ending is listed only for a failed answer.
func (s *Service) Questions(ctx context.Context, ownerID string) (QuestionList, error) {
	list := QuestionList{AnswerMaxChars: maxMessageChars, Pending: []QuestionView{}, Open: []QuestionView{}, Closed: []QuestionView{}, Merges: []QuestionView{}}
	if s.questions == nil {
		list.ServerTime = QuestionTime(s.now())
		return list, nil
	}
	rooms, err := s.questions.QuestionRooms(ctx, ownerID)
	if err != nil {
		return list, err
	}
	now := s.now()
	list.ServerTime = QuestionTime(now)
	for _, room := range rooms {
		for _, question := range room.Conversation.Questions {
			if !isListedQuestion(question) {
				continue
			}
			view := room.view(question)
			if question.Action != nil {
				if question.pending() {
					view.Action = question.Action.View(now)
					list.Pending = append(list.Pending, view)
					continue
				}
				view.LastAction = question.Action.View(now)
			}
			if question.State == QuestionOpen {
				list.Open = append(list.Open, view)
			} else {
				list.Closed = append(list.Closed, view)
			}
		}
		for _, request := range room.Conversation.MergeRequests {
			if isOpenMerge(request) {
				view := room.view(Question{Number: request.Number, State: QuestionOpen, AskedAt: request.Since,
					QuestionForm: QuestionForm{Question: request.Title, BlocksTask: true}})
				view.Merge = &request
				if request.Action.Active() {
					view.Action = request.Action.View(now)
					list.Pending = append(list.Pending, view)
				} else {
					if request.Action != nil {
						view.LastAction = request.Action.View(now)
					}
					list.Merges = append(list.Merges, view)
				}
			}
		}
	}
	byUrgency := func(a, b QuestionView) int {
		if a.BlocksTask != b.BlocksTask {
			if a.BlocksTask {
				return -1
			}
			return 1
		}
		return cmp.Or(a.AskedAt.Compare(b.AskedAt), cmp.Compare(a.Number, b.Number))
	}
	slices.SortFunc(list.Pending, func(a, b QuestionView) int {
		return cmp.Or(a.Action.Deadline.Compare(b.Action.Deadline), cmp.Compare(a.Action.ID, b.Action.ID))
	})
	slices.SortFunc(list.Open, byUrgency)
	slices.SortFunc(list.Merges, byUrgency)
	slices.SortFunc(list.Closed, func(a, b QuestionView) int {
		return cmp.Or(b.ClosedAt.Compare(*a.ClosedAt), cmp.Compare(b.Number, a.Number))
	})
	s.showBranchChoices(ctx, ownerID, list.Pending, list.Merges)
	list.Closed = list.Closed[:min(len(list.Closed), closedQuestionPage)]
	return list, nil
}

func (room QuestionRoom) view(question Question) QuestionView {
	c := room.Conversation
	view := QuestionView{Question: question, ConversationID: c.ID, SessionID: c.SessionID, Sandbox: room.Sandbox, Repository: room.Repository}
	if question.MessageID != "" {
		view.MessageState = room.Outcomes[question.MessageID]
		if message, found := c.storedView(question.MessageID); found {
			view.MessageState = message.State
		}
	}
	return view
}

// MaxOpenCards bounds one conversation's question and merge request numbers.
const MaxOpenCards = openQuestionLimit + waitingMergeLimit

// OpenQuestions are the numbers of the conversation's open cards.
func (c Conversation) OpenQuestions() []int64 {
	var open []int64
	for _, question := range c.Questions {
		if question.State == QuestionOpen && !question.pending() {
			open = append(open, question.Number)
		}
	}
	for _, request := range c.MergeRequests {
		if request.Stage == MergeOpen && !request.Action.Active() {
			open = append(open, request.Number)
		}
	}
	return open
}

// questionCardsChanged compares the cards served by Questions. A number
// alone misses an answer's delivery and updates to a still-open merge.
func questionCardsChanged(before, after Conversation) bool {
	old := before.Questions
	for i := range after.Questions {
		q := &after.Questions[i]
		if !isListedQuestion(*q) {
			continue
		}
		j := slices.IndexFunc(old, isListedQuestion)
		if j < 0 || !reflect.DeepEqual(&old[j], q) {
			return true
		}
		old = old[j+1:]
		if q.MessageID != "" && answerInFlight(before.Inbox, q.MessageID) != answerInFlight(after.Inbox, q.MessageID) {
			return true
		}
	}
	if slices.ContainsFunc(old, isListedQuestion) {
		return true
	}

	previous := before.MergeRequests
	for _, request := range after.MergeRequests {
		if !isOpenMerge(request) {
			continue
		}
		i := slices.IndexFunc(previous, isOpenMerge)
		if i < 0 || !sameMergeCard(previous[i], request) {
			return true
		}
		previous = previous[i+1:]
	}
	return slices.ContainsFunc(previous, isOpenMerge)
}

// Finishing an answer removes it from the inbox. Its outcome is final,
// so moving it from Finished to the archive must not wake clients again.
func answerInFlight(inbox []InboxEntry, id string) string {
	for i := range inbox {
		if inbox[i].ID == id {
			return inbox[i].State
		}
	}
	return ""
}

func isListedQuestion(q Question) bool {
	return q.State == QuestionOpen || q.State == QuestionAnswered || q.State == QuestionWithdrawn ||
		q.State == QuestionRoomClosed && q.Action != nil && q.Action.State == AnswerFailed
}

func isOpenMerge(request MergeRequest) bool {
	return request.Stage == MergeOpen || request.Action.Active()
}

func sameMergeCard(a, b MergeRequest) bool {
	// A private backoff change must not wake all clients.
	action := func(m MergeRequest) QuestionAction {
		if m.Action == nil {
			return QuestionAction{}
		}
		v := *m.Action
		v.WaitingSince = v.waitingSince()
		v.ReadRetry = nil
		return v
	}
	return action(a) == action(b) && a.Number == b.Number && a.Since.Equal(b.Since) && a.Title == b.Title &&
		a.Host == b.Host && a.MergeMethod == b.MergeMethod && a.MergeForm == b.MergeForm && a.IID == b.IID && a.SHA == b.SHA &&
		a.SourceBranch == b.SourceBranch && a.TargetBranch == b.TargetBranch &&
		a.Files == b.Files && a.Additions == b.Additions && a.Deletions == b.Deletions &&
		a.CanDecide == b.CanDecide && a.CanDeleteBranch == b.CanDeleteBranch && a.Project == b.Project && reflect.DeepEqual(a.Pipeline, b.Pipeline)
}
