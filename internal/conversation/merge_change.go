package conversation

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
)

// mergeDecisionTimeout bounds one decision: the change and the read.
const mergeDecisionTimeout = 40 * time.Second

// DecideMergeRequest applies the user's decision on an open card. After an
// unconfirmed one the same decision can be repeated.
func (s *Service) DecideMergeRequest(ctx context.Context, decision MergeDecision) error {
	decision.Text = strings.TrimSpace(decision.Text)
	switch {
	case !decision.valid():
		return ErrInvalidInput
	case len(decision.Text) > questionAnswerBytes:
		return ErrAnswerTooLong
	}
	p, err := s.loadConversation(ctx, decision.OwnerID, decision.ConversationID, false, nil)
	if err != nil {
		return err
	}
	if p.Status.Terminal() || s.mergeRequests == nil {
		return ErrQuestionClosed
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		return err
	}
	end, err := s.mergeDecisions.begin(decision)
	if err != nil {
		return err
	}
	defer end()
	return s.applyMergeDecision(ctx, r, decision)
}

func (s *Service) applyMergeDecision(ctx context.Context, r *runner, decision MergeDecision) error {
	// A page that closes with its click must not stop the decision halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeDecisionTimeout)
	defer cancel()
	opened := make(chan *MergeRequest, 1)
	if err := r.call(ctx, func() error {
		request, err := r.openMergeRequest(decision)
		opened <- request
		return err
	}); err != nil {
		return err
	}
	request := <-opened
	if request == nil {
		return nil // decided already, or returned
	}
	return s.changeMergeRequest(ctx, r, *request, decision)
}

// openMergeRequest returns the merge request the decision is about, nil when
// nothing is left to do in GitLab.
func (r *runner) openMergeRequest(decision MergeDecision) (*MergeRequest, error) {
	if err := r.confirmMemory(); err != nil {
		return nil, err
	}
	request := r.conv.mergeRequest(decision.Number)
	if request != nil && request.Action.Active() {
		return nil, &AnswerConflict{Action: *request.Action}
	}
	key, fingerprint := decision.message()
	if request == nil || request.Stage == MergeMerged {
		ctx, cancel := context.WithTimeout(r.ctx, saveTimeout)
		defer cancel()
		_, replayed, err := r.replayKey(ctx, key, fingerprint, func(MessagePayload) (Message, error) { return Message{}, ErrQuestionClosed })
		if !replayed {
			err = ErrQuestionClosed
		}
		return nil, err
	}
	if decision.Action == MergeReturn {
		return nil, r.admitMergeMessage(*request, key, fingerprint, mergeMessage{
			choice:  &decision.MergeChoice,
			outcome: "returned to you: " + decision.Text + "\nIt is still open. After the changes call " + requestMergeTool + " again.",
			settle: func() {
				r.recordMergeRequest(Primary, *request, mergeReturned, decision.data())
				r.dropMergeRequest(request.Number)
			},
		})
	}
	if request.Stage != MergeOpen || request.SHA != decision.SHA {
		return nil, ErrMergeRequestChanged
	}
	// Whoever reads the result, also after a restart, knows whose it is.
	request.Action, request.UnseenFailure = nil, false
	request.Choice = &decision.MergeChoice
	r.replaceMergeRequest(*request)
	return request, r.confirmMemory()
}

// forgetMergeChoice: GitLab refused it, so a later result is not its own.
func (r *runner) forgetMergeChoice(number int64) {
	if request := r.conv.mergeRequest(number); request != nil && request.Choice != nil {
		request.Choice = nil
		r.replaceMergeRequest(*request)
		r.save()
	}
}

// changeMergeRequest asks GitLab for the change and reads the result: what
// GitLab shows then decides, whatever it answered.
func (s *Service) changeMergeRequest(ctx context.Context, r *runner, request MergeRequest, decision MergeDecision) error {
	wanted := gitlab.MergeRequestMerged
	var err error
	if decision.Action == MergeClose {
		wanted = gitlab.MergeRequestClosed
		err = s.mergeRequests.Close(ctx, decision.OwnerID, request.ref())
	} else {
		err = s.mergeRequests.Merge(ctx, decision.OwnerID, request.ref(), decision.SHA, decision.Action == MergeDeleteBranch)
	}
	var status string
	if !errors.Is(err, gitlab.ErrRateLimited) {
		answers, readErr := s.mergeRequests.ReadMergeRequests(ctx, decision.OwnerID, []gitlab.MergeRequestQuery{request.query()})
		if readErr != nil {
			s.wakeMergeWatch()
		} else {
			allowed := !errors.Is(err, gitlab.ErrAuthorizationRejected)
			r.postWait(ctx, func() { r.observeMergeRequest(request, &answers[0], &allowed, time.Time{}) })
			if seen := answers[0].MergeRequest; seen != nil {
				if seen.State == wanted {
					return nil
				}
				status = seen.MergeStatus
			}
		}
	}
	refusal := decision.refusal(err, status)
	if refusal != nil && refusal != ErrUnconfirmed {
		r.postWait(ctx, func() { r.forgetMergeChoice(request.Number) })
	}
	return refusal
}

func (d MergeDecision) refusal(err error, status string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, gitlab.ErrRateLimited):
		return ErrMergeLimited
	case errors.Is(err, gitlab.ErrChanged):
		return ErrMergeRequestChanged
	case errors.Is(err, gitlab.ErrAuthorizationRejected), errors.Is(err, gitlab.ErrResourceNotFound):
		return ErrMergeForbidden
	case errors.Is(err, gitlab.ErrInvalidRequest):
		refused := &MergeRefusedError{Action: d.Action}
		if d.Action != MergeClose {
			refused.Status = strings.ReplaceAll(status, "_", " ")
		}
		return refused
	default:
		return ErrUnconfirmed
	}
}
