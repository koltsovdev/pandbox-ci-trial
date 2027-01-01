package conversation

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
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
	// ErrMergeDeciding: The host still works on another decision about it.
	ErrMergeDeciding = errors.New("another decision about the merge request is being carried out")
	// ErrMergeForbidden: the connected token may not do this.
	ErrMergeForbidden = errors.New("GitLab does not allow the token to change the merge request")
	// ErrMergeLimited: The host asked V1 to wait.
	ErrMergeLimited = errors.New("GitLab is limiting requests")
)

// Keep the wire codes shared while naming the site that refused the request.
// Substitute only in fixed messages, never in agent or repository content.
var pullRequestWords = strings.NewReplacer("GitLab", "GitHub", "merge request", "pull request",
	"its pipeline runs again", "its checks run again", "The pipeline", "The checks", "Pipeline not found", "Checks not found")

func (m MergeRequest) siteText(text string) string {
	if m.Host == githubHost {
		return pullRequestWords.Replace(text)
	}
	return text
}

type pullRequestError struct{ error }

func (e pullRequestError) Unwrap() error { return e.error }
func (e pullRequestError) Error() string { return pullRequestWords.Replace(e.error.Error()) }

func (m MergeRequest) hostError(err error) error {
	if err != nil && m.Host == githubHost {
		return pullRequestError{err}
	}
	return err
}

// MergeErrorText preserves GitLab messages for existing clients.
func MergeErrorText(err error, text string) string {
	var pr pullRequestError
	if errors.As(err, &pr) {
		return pullRequestWords.Replace(text)
	}
	return text
}

// The merge status explains a refusal only after the host has rejected
// the write. The token may be allowed to bypass a blocked check.
func (m MergeRequest) refusalReason(action, status string) string {
	fallback := m.siteText(mergeFailureReasons["merge_refused"])
	if action == MergeClose || status == "" || status == "unknown" || status == "checking" || status == "mergeable" {
		return fallback
	}
	if m.Host == githubHost {
		switch status {
		case "dirty":
			return "GitHub did not merge it: it has conflicts with the target branch."
		case "behind":
			return "GitHub did not merge it: the branch is out of date with the target branch."
		case "blocked":
			return "GitHub did not merge it: the rules of the repository block it, for example a missing review or check."
		default:
			return fallback
		}
	}
	return "GitLab did not merge it: " + strings.ReplaceAll(status, "_", " ") + "."
}

// MergeRefusedError carries a GitHub explanation or the legacy GitLab merge status.
type MergeRefusedError struct{ Action, Status, Reason string }

// Refusal describes a rejected immediate decision using the latest merge status.
func (m MergeRequest) Refusal(action, status string) *MergeRefusedError {
	refused := &MergeRefusedError{Action: action}
	if m.Host == githubHost {
		refused.Reason = m.refusalReason(action, status)
	} else if action != MergeClose {
		refused.Status = strings.ReplaceAll(status, "_", " ")
	}
	return refused
}

func (e *MergeRefusedError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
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
	// BranchChosenAt is when the user decided on a card that offered to
	// delete the branch. Zero: there was no such choice to remember.
	BranchChosenAt time.Time `bson:"branch_chosen_at,omitempty"`
}

type MergeDecision struct {
	MergeChoice
	OwnerID        string
	ConversationID string
	Number         int64
	IdempotencyKey string
}

// of returns the choice when it is one of the actions: the host may show
// what somebody else did meanwhile.
func (d *MergeChoice) of(actions ...string) *MergeChoice {
	if d == nil || !slices.Contains(actions, d.Action) {
		return nil
	}
	return d
}

func (d *MergeChoice) place(site string) string {
	if d == nil {
		return " on " + site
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

// runningDecisions are the decisions the host works on. A second one about the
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
