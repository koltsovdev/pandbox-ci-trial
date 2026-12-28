package conversation

import (
	"cmp"
	"context"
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
	Open   []QuestionView `json:"open"`
	Closed []QuestionView `json:"closed"`
	// Merges are the merge requests that wait for a decision. A page from
	// before them would take a card without options for a broken question.
	Merges []QuestionView `json:"merges"`
}

// Questions lists the questions of the owner's conversations and the merge
// requests that wait for a decision: the open ones that block a task first,
// then the others, each group oldest first; the closed ones newest first. A
// question its conversation closed by ending is not listed: nobody decided it.
func (s *Service) Questions(ctx context.Context, ownerID string) (QuestionList, error) {
	list := QuestionList{Open: []QuestionView{}, Closed: []QuestionView{}, Merges: []QuestionView{}}
	if s.questions == nil {
		return list, nil
	}
	rooms, err := s.questions.QuestionRooms(ctx, ownerID)
	if err != nil {
		return list, err
	}
	for _, room := range rooms {
		for _, question := range room.Conversation.Questions {
			switch question.State {
			case QuestionOpen:
				list.Open = append(list.Open, room.view(question))
			case QuestionAnswered, QuestionWithdrawn:
				list.Closed = append(list.Closed, room.view(question))
			}
		}
		for _, request := range room.Conversation.MergeRequests {
			if request.Stage == MergeOpen {
				view := room.view(Question{Number: request.Number, State: QuestionOpen, AskedAt: request.Since,
					QuestionForm: QuestionForm{Question: request.Title, BlocksTask: true}})
				view.Merge = &request
				list.Merges = append(list.Merges, view)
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
	slices.SortFunc(list.Open, byUrgency)
	slices.SortFunc(list.Merges, byUrgency)
	slices.SortFunc(list.Closed, func(a, b QuestionView) int {
		return cmp.Or(b.ClosedAt.Compare(*a.ClosedAt), cmp.Compare(b.Number, a.Number))
	})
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
		if question.State == QuestionOpen {
			open = append(open, question.Number)
		}
	}
	for _, request := range c.MergeRequests {
		if request.Stage == MergeOpen {
			open = append(open, request.Number)
		}
	}
	return open
}
