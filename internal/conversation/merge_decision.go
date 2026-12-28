package conversation

import (
	"errors"
	"fmt"
	"slices"
	"sync"
)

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

func (e *MergeRefusedError) Error() string {
	verb := "merge"
	if e.Action == MergeClose {
		verb = "close"
	}
	text := "GitLab refused to " + verb
	if e.Status != "" {
		text += ": " + e.Status
	}
	return text
}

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

func (d *runningDecisions) active(conversationID string, number int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.running[decidedMerge{conversationID, number}] != nil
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
