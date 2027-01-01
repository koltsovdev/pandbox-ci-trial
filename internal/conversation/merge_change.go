package conversation

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/mergerequest"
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
	case utf8.RuneCountInString(decision.Text) > maxMessageChars:
		return ErrAnswerTooLong
	}
	p, err := s.loadConversation(ctx, decision.OwnerID, decision.ConversationID, false, nil)
	if err != nil {
		return err
	}
	if p.Status.Terminal() || len(s.mergeWatches) == 0 {
		return ErrQuestionClosed
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		return err
	}
	end, err := s.mergeDecisions.begin(decision)
	if err != nil {
		if m := p.mergeRequest(decision.Number); m != nil {
			return m.hostError(err)
		}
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
	return request.hostError(s.changeMergeRequest(ctx, r, *request, decision))
}

// openMergeRequest returns the merge request the decision is about, nil when
// nothing is left to do on the host.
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
	if r.service.inputPaused(r.conv.SessionID) {
		return nil, ErrSandboxClosing
	}
	if decision.Action == MergeReturn {
		return nil, r.admitMergeMessage(*request, key, fingerprint, mergeMessage{
			choice:        &decision.MergeChoice,
			earlierCommit: decision.SHA != "" && request.SHA != "" && decision.SHA != request.SHA,
			outcome:       "returned to you: " + decision.Text + "\nIt is still open. After the changes call " + requestMergeTool + " again.",
			settle: func() {
				r.recordMergeRequest(Primary, *request, mergeReturned, decision.data())
				r.dropMergeRequest(request.Number)
			},
		})
	}
	if r.service.mergeWatches[request.Host] == nil {
		return nil, ErrQuestionClosed
	}
	if request.Stage != MergeOpen || request.SHA != decision.SHA {
		return nil, request.hostError(ErrMergeRequestChanged)
	}
	// Whoever reads the result, also after a restart, knows whose it is.
	request.Action, request.UnseenFailure = nil, false
	choice := decision.MergeChoice
	if request.CanDeleteBranch {
		choice.BranchChosenAt = r.now()
	}
	request.Choice = &choice
	r.replaceMergeRequest(*request)
	return request, r.confirmMemory()
}

// forgetMergeChoice: The host refused it, so a later result is not its own.
func (r *runner) forgetMergeChoice(number int64) {
	if request := r.conv.mergeRequest(number); request != nil && request.Choice != nil {
		request.Choice = nil
		r.replaceMergeRequest(*request)
		r.save()
	}
}

// changeMergeRequest asks the host for the change and reads the result: what
// the host shows then decides, whatever it answered.
func (s *Service) changeMergeRequest(ctx context.Context, r *runner, request MergeRequest, decision MergeDecision) error {
	api := s.mergeWatches[request.Host]
	wanted := mergerequest.MergeRequestMerged
	var err error
	if decision.Action == MergeClose {
		wanted = mergerequest.MergeRequestClosed
		err = api.Close(ctx, decision.OwnerID, request.ref())
	} else {
		err = api.Merge(ctx, decision.OwnerID, request.ref(), decision.SHA, decision.Action == MergeDeleteBranch)
	}
	var status string
	if !errors.Is(err, mergerequest.ErrRateLimited) {
		answers, readErr := api.ReadMergeRequests(ctx, decision.OwnerID, []mergerequest.MergeRequestQuery{request.query()})
		if readErr != nil || retryMergeRead(answers[0].Err) {
			api.wakeUp()
		} else {
			allowed := !errors.Is(err, mergerequest.ErrAuthorizationRejected)
			r.postWait(ctx, func() { r.observeMergeRequest(request, &answers[0], &allowed, time.Time{}, false) })
			if seen := answers[0].MergeRequest; seen != nil {
				if seen.State == wanted {
					return nil
				}
				status = seen.MergeStatus
			}
		}
	}
	refusal := decision.refusal(request, err, status)
	if refusal != nil && refusal != ErrUnconfirmed {
		r.postWait(ctx, func() { r.forgetMergeChoice(request.Number) })
	}
	return refusal
}

func (d MergeDecision) refusal(request MergeRequest, err error, status string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mergerequest.ErrRateLimited):
		return ErrMergeLimited
	case errors.Is(err, mergerequest.ErrChanged):
		return ErrMergeRequestChanged
	case errors.Is(err, mergerequest.ErrAuthorizationRejected), errors.Is(err, mergerequest.ErrResourceNotFound):
		return ErrMergeForbidden
	case errors.Is(err, mergerequest.ErrInvalidRequest):
		return request.Refusal(d.Action, status)
	default:
		return ErrUnconfirmed
	}
}
