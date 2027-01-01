package conversation

import (
	"net/url"

	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

// MessageAbout is what a message about a card says, taken when the message is
// composed and stored with it. The text stays what the agent reads, and no
// client has to take it apart. Exactly one of Decision and Update is set.
// Messages stored before, and a message after an edit, have none.
type MessageAbout struct {
	Card     MessageCard      `bson:"card" json:"card"`
	Decision *MessageDecision `bson:"decision,omitempty" json:"decision,omitempty"`
	Update   *MessageUpdate   `bson:"update,omitempty" json:"update,omitempty"`
}

const (
	cardQuestion     = "question"
	cardMergeRequest = "merge_request"
	gitlabHost       = "gitlab"

	// messageCardTextBytes bounds the question or title, as on a feed card.
	messageCardTextBytes = 512
	// messageFailedJobs of the failed jobs are named, the others counted.
	messageFailedJobs = 3
)

// MessageCard is the card the message is about. Text is absent for a merge
// request V1 never read.
type MessageCard struct {
	Kind      string `bson:"kind" json:"kind"`
	Text      string `bson:"text,omitempty" json:"text,omitempty"`
	Truncated bool   `bson:"truncated,omitempty" json:"truncated,omitempty"`
	// Of a merge request.
	Host      string `bson:"host,omitempty" json:"host,omitempty"`
	Reference int    `bson:"reference,omitempty" json:"reference,omitempty"`
	URL       string `bson:"url,omitempty" json:"url,omitempty"`
}

// The types of a decision.
const (
	decisionChoice = "choice"
	decisionYes    = "yes"
	decisionNo     = "no"
	decisionOwn    = "own"
	decisionMerge  = "merge"
	decisionClose  = "close"
	decisionReturn = "return"
)

// Source branch choices for a merge.
const (
	sourceBranchKeep   = "keep"
	sourceBranchDelete = "delete"
)

// MessageDecision is what the owner decided. Comment is the whole comment, or
// the answer in the owner's own words.
type MessageDecision struct {
	Type         string `bson:"type" json:"type"`
	Choice       int    `bson:"choice,omitempty" json:"choice,omitempty"`
	ChoiceLabel  string `bson:"choice_label,omitempty" json:"choice_label,omitempty"`
	Comment      string `bson:"comment,omitempty" json:"comment,omitempty"`
	TargetBranch string `bson:"target_branch,omitempty" json:"target_branch,omitempty"`
	// SourceBranch is what the owner asked for (delete or keep), not what
	// became of the branch.
	SourceBranch string `bson:"source_branch,omitempty" json:"source_branch,omitempty"`
	// EarlierCommit: a newer commit appeared after the comment was written.
	EarlierCommit bool `bson:"earlier_commit,omitempty" json:"earlier_commit,omitempty"`
}

// The types of an update.
const (
	updateMerged          = "merged"
	updateClosed          = "closed"
	updatePipeline        = "pipeline"
	updateNoPipeline      = "no_pipeline"
	updateFailed          = "failed"
	updateDraft           = "draft"
	updateStoppedWatching = "stopped_watching"
)

// Why V1 stopped watching a merge request.
const (
	stoppedTokenCannotRead = "token_cannot_read"
	stoppedNotConnected    = "not_connected"
	stoppedNotFound        = "not_found"
	stoppedReadFailed      = "read_failed"
	stoppedDecisionUnknown = "decision_unknown" // access was lost after a decision was sent
)

// MessageUpdate is what V1 itself reports about a merge request.
type MessageUpdate struct {
	Type         string `bson:"type" json:"type"`
	ReasonCode   string `bson:"reason_code,omitempty" json:"reason_code,omitempty"`
	TargetBranch string `bson:"target_branch,omitempty" json:"target_branch,omitempty"`
	// The finished pipeline. With FailedJobsMore both counts are lower bounds.
	Status              string   `bson:"status,omitempty" json:"status,omitempty"`
	FailedJobs          []string `bson:"failed_jobs,omitempty" json:"failed_jobs,omitempty"`
	FailedJobsCount     int      `bson:"failed_jobs_count,omitempty" json:"failed_jobs_count,omitempty"`
	OptionalFailedCount int      `bson:"optional_failed_count,omitempty" json:"optional_failed_count,omitempty"`
	FailedJobsMore      bool     `bson:"failed_jobs_more,omitempty" json:"failed_jobs_more,omitempty"`
	URL                 string   `bson:"url,omitempty" json:"url,omitempty"`
}

// aboutAnswer describes the owner's answer to the question. An answer without
// a choice is the owner's own, also to a yes/no question.
func (q Question) aboutAnswer(choice int, label, text string) *MessageAbout {
	decision := &MessageDecision{Type: decisionOwn, Comment: text}
	switch {
	case choice == 0:
	case !q.yesNo():
		decision.Type, decision.Choice, decision.ChoiceLabel = decisionChoice, choice, label
	case choice == 1:
		decision.Type = decisionYes
	default:
		decision.Type = decisionNo
	}
	card := MessageCard{Kind: cardQuestion}
	card.Text, card.Truncated = cutText(q.Question, messageCardTextBytes)
	return &MessageAbout{Card: card, Decision: decision}
}

// about describes a message about the merge request: the owner's decision
// when it has one, V1's update otherwise.
func (m mergeMessage) about(request MergeRequest) *MessageAbout {
	about := &MessageAbout{Card: request.messageCard(), Update: m.update}
	if m.choice != nil {
		about.Decision, about.Update = request.messageDecision(*m.choice), nil
		about.Decision.EarlierCommit = m.earlierCommit
	}
	return about
}

func (m MergeRequest) messageCard() MessageCard {
	card := MessageCard{Kind: cardMergeRequest, Host: gitlabHost, Reference: m.IID, URL: PublicLink(m.URL)}
	if m.Host == githubHost {
		card.Host = githubHost
	}
	card.Text, card.Truncated = cutText(m.Title, messageCardTextBytes)
	return card
}

func (m MergeRequest) messageDecision(choice MergeChoice) *MessageDecision {
	decision := &MessageDecision{Comment: choice.Text}
	switch choice.Action {
	case MergeKeepBranch, MergeDeleteBranch:
		decision.Type, decision.TargetBranch, decision.SourceBranch = decisionMerge, m.TargetBranch, sourceBranchKeep
		if choice.Action == MergeDeleteBranch {
			decision.SourceBranch = sourceBranchDelete
		}
	case MergeClose:
		decision.Type = decisionClose
	case MergeReturn:
		decision.Type = decisionReturn
	}
	return decision
}

// pipelineUpdate describes a finished pipeline.
func pipelineUpdate(kind string, pipeline mergerequest.Pipeline) *MessageUpdate {
	update := &MessageUpdate{Type: kind, Status: pipeline.Status, URL: PublicLink(pipeline.URL), FailedJobsCount: len(pipeline.FailedJobs),
		OptionalFailedCount: len(pipeline.OptionalFailedJobs), FailedJobsMore: pipeline.FailedJobsMore}
	for _, name := range pipeline.FailedJobs[:min(len(pipeline.FailedJobs), messageFailedJobs)] {
		update.FailedJobs = append(update.FailedJobs, bounded(name, messageCardTextBytes))
	}
	return update
}

func stoppedWatching(reason string) *MessageUpdate {
	return &MessageUpdate{Type: updateStoppedWatching, ReasonCode: reason}
}

// PublicLink is an HTTPS link without credentials, parameters and fragment,
// empty for any other.
func PublicLink(link string) string {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return ""
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}
