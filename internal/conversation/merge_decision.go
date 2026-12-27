package conversation

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
)

// mergeDecisionTimeout bounds one decision: the change and the read.
const mergeDecisionTimeout = 40 * time.Second

// The decisions of the user.
const (
	MergeKeepBranch   = "merge"
	MergeDeleteBranch = "merge_delete_branch"
	MergeClose        = "close"
	MergeReturn       = "return"
)

var (
	// ErrMergeRequestChanged: the card showed another commit.
	ErrMergeRequestChanged = errors.New("merge request has changed")
	// ErrMergeDeciding: GitLab still works on another decision about it.
	ErrMergeDeciding = errors.New("another decision about the merge request is being carried out")
	// ErrMergeForbidden: the connected token may not do this.
	ErrMergeForbidden = errors.New("GitLab does not allow the token to change the merge request")
	// ErrMergeLimited: GitLab asked V1 to wait.
	ErrMergeLimited = errors.New("GitLab is limiting requests")
)

// MergeRefusedError is GitLab's refusal of a decision, of a merge with its
// merge status.
type MergeRefusedError struct{ Action, Status string }

func (e *MergeRefusedError) Error() string { return "GitLab refused to " + e.Action + ": " + e.Status }

// MergeChoice is what the user decided about the commit SHA. Text is a
// comment; a return needs one.
type MergeChoice struct {
	Action string `bson:"action"`
	SHA    string `bson:"sha"`
	Text   string `bson:"text,omitempty"`
}

type MergeDecision struct {
	MergeChoice
	OwnerID        string
	ConversationID string
	Number         int64
	IdempotencyKey string
}

// of returns the choice when it is one of the actions: GitLab may show
// what somebody else did meanwhile.
func (d *MergeChoice) of(actions ...string) *MergeChoice {
	if d == nil || !slices.Contains(actions, d.Action) {
		return nil
	}
	return d
}

func (d *MergeChoice) place() string {
	if d == nil {
		return " on GitLab"
	}
	return ""
}

func (d *MergeChoice) comment() string {
	if d == nil || d.Text == "" {
		return "."
	}
	return ". " + d.Text
}

func (d *MergeChoice) data() map[string]any {
	if d == nil || d.Text == "" {
		return nil
	}
	return map[string]any{"answer": d.Text}
}

// message is the key and the fingerprint of the message the decision leads to.
func (d MergeDecision) message() (key, fingerprint string) {
	switch d.Action {
	case MergeReturn:
		return d.IdempotencyKey, messageFingerprint(Primary, "merge_return", d.Text, []string{fmt.Sprint(d.Number)})
	case MergeClose:
		key = mergeMessageKey(d.Number, mergeClosed)
	default:
		key = mergeMessageKey(d.Number, MergeMerged)
	}
	return key, mergeMessageFingerprint(key)
}

func (d MergeDecision) valid() bool {
	switch d.Action {
	case MergeReturn:
		return d.Number > 0 && d.Text != "" && d.IdempotencyKey != "" && len(d.IdempotencyKey) <= maxKeyLength
	case MergeKeepBranch, MergeDeleteBranch, MergeClose:
		return d.Number > 0 && d.SHA != ""
	}
	return false
}

// runningDecisions are the decisions GitLab works on. A second one about the
// same merge request would answer for the first.
type runningDecisions struct {
	mu      sync.Mutex
	running map[decidedMerge]*runningDecision
}

type decidedMerge struct {
	conversationID string
	number         int64
}

type runningDecision struct {
	choice MergeChoice
	count  int // the page may repeat it
}

// begin refuses a decision that differs from the running one. end is called
// when its result is known, or known to be unknown.
func (d *runningDecisions) begin(decision MergeDecision) (end func(), err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	about := decidedMerge{decision.ConversationID, decision.Number}
	running := d.running[about]
	switch {
	case running == nil:
		running = &runningDecision{choice: decision.MergeChoice}
		if d.running == nil {
			d.running = map[decidedMerge]*runningDecision{}
		}
		d.running[about] = running
	case running.choice != decision.MergeChoice:
		return nil, ErrMergeDeciding
	}
	running.count++
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if running.count--; running.count == 0 {
			delete(d.running, about)
		}
	}, nil
}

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
		return nil, r.admitMergeMessage(*request, &decision.MergeChoice, "returned to you: "+decision.Text+"\nIt is still open. After the changes call "+requestMergeTool+" again.",
			key, fingerprint, func() {
				r.recordMergeRequest(Primary, *request, mergeReturned, decision.data())
				r.dropMergeRequest(request.Number)
			})
	}
	if request.Stage != MergeOpen || request.SHA != decision.SHA {
		return nil, ErrMergeRequestChanged
	}
	// Whoever reads the result, also after a restart, knows whose it is.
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
	limited, status := errors.Is(err, gitlab.ErrRateLimited), ""
	if !limited {
		answers, readErr := s.mergeRequests.ReadMergeRequests(ctx, decision.OwnerID, []gitlab.MergeRequestQuery{request.query()})
		if readErr != nil {
			s.wakeMergeWatch()
		} else {
			r.postWait(ctx, func() { r.observeMergeRequest(request, &answers[0], !errors.Is(err, gitlab.ErrAuthorizationRejected)) })
			if seen := answers[0].MergeRequest; seen != nil {
				if seen.State == wanted {
					return nil
				}
				status = seen.MergeStatus
			}
		}
	}
	var refusal error
	switch {
	case err == nil:
		return nil
	case limited:
		refusal = ErrMergeLimited
	case errors.Is(err, gitlab.ErrChanged):
		refusal = ErrMergeRequestChanged
	case errors.Is(err, gitlab.ErrAuthorizationRejected), errors.Is(err, gitlab.ErrResourceNotFound):
		refusal = ErrMergeForbidden
	case errors.Is(err, gitlab.ErrInvalidRequest):
		refused := &MergeRefusedError{Action: decision.Action}
		if decision.Action != MergeClose {
			refused.Status = strings.ReplaceAll(status, "_", " ")
		}
		refusal = refused
	default:
		return ErrUnconfirmed
	}
	r.postWait(ctx, func() { r.forgetMergeChoice(request.Number) })
	return refusal
}
