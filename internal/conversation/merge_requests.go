package conversation

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
)

// Merge requests an agent asks the user to accept. V1 watches each one in
// GitLab: the user gets a card once its pipeline has passed, and the agent a
// message about every outcome. Only what GitLab shows decides an outcome: a
// button of the card asks GitLab for the change and then reads it like the
// watch does, so a click, a decision on the GitLab site and a restart between
// the two end the same way.

// The stages of a watched merge request. One without a stage is not kept.
const (
	MergeChecks = "checks" // its pipeline has not finished
	MergeOpen   = "open"   // the user has its card
	MergeMerged = "merged" // the pipeline of the target branch is awaited
)

// The further phases its events in the feed name.
const (
	mergeClosed   = "closed"
	mergeReturned = "returned"
	mergeFailed   = "failed"
	mergeDraft    = "draft"
	mergeLost     = "lost"
)

// MergeRequests is GitLab as the watch needs it.
type MergeRequests interface {
	ParseMergeRequestURL(link string) (gitlab.MergeRequestRef, error)
	ReadMergeRequests(ctx context.Context, ownerID string, queries []gitlab.MergeRequestQuery) ([]gitlab.MergeRequestAnswer, error)
	ReadPipelineJobs(ctx context.Context, ownerID, project string, id int64) (jobs []gitlab.PipelineJob, more bool, err error)
	CanDecide(ctx context.Context, ownerID string) (bool, error)
	Merge(ctx context.Context, ownerID string, ref gitlab.MergeRequestRef, sha string, deleteBranch bool) error
	Close(ctx context.Context, ownerID string, ref gitlab.MergeRequestRef) error
}

// MergeForm is what the agent tells the user about the merge request.
type MergeForm struct {
	URL       string `bson:"url" json:"url"`
	Done      string `bson:"done" json:"done"`
	Checked   string `bson:"checked" json:"checked"`
	Attention string `bson:"attention" json:"attention"`
}

// MergeRequest is one watched merge request. It lives in the document of its
// conversation until the last message about it is admitted.
type MergeRequest struct {
	// UnseenFailure keeps the comment until a failed decision is shown
	// on an open card or admitted with the end of the watch.
	UnseenFailure bool            `bson:"unseen_failure,omitempty" json:"-"`
	Action        *QuestionAction `bson:"action,omitempty" json:"-"`
	Number        int64           `bson:"number" json:"-"` // from the numbers of the questions
	Project       string          `bson:"project" json:"-"`
	IID           int             `bson:"iid" json:"iid"`
	MergeForm     `bson:",inline"`
	Stage         string `bson:"stage" json:"-"`
	// Since is when the stage began, or its commit was first seen.
	Since time.Time `bson:"since" json:"-"`
	// What GitLab showed last; empty before the first read.
	Title        string `bson:"title,omitempty" json:"-"`
	SourceBranch string `bson:"source_branch,omitempty" json:"source_branch"`
	TargetBranch string `bson:"target_branch,omitempty" json:"target_branch"`
	SHA          string `bson:"sha,omitempty" json:"sha"`
	Files        int    `bson:"files,omitempty" json:"files"`
	Additions    int    `bson:"additions,omitempty" json:"additions"`
	Deletions    int    `bson:"deletions,omitempty" json:"deletions"`
	// CanDecide: the connected token may merge and close it.
	CanDecide bool `bson:"can_decide,omitempty" json:"can_decide"`
	// Choice is the user's decision about SHA while its result is not known.
	Choice *MergeChoice `bson:"choice,omitempty" json:"-"`
	// Pipeline is the finished one of SHA, nil when there is none.
	Pipeline *MergePipeline `bson:"pipeline,omitempty" json:"pipeline,omitempty"`
	// MergeSHA is the commit whose pipeline is awaited after the merge, and
	// Reported the last result of it the agent was told.
	MergeSHA string `bson:"merge_sha,omitempty" json:"-"`
	Reported string `bson:"reported,omitempty" json:"-"`
}

// MergePipeline is the line of the card about the pipeline.
type MergePipeline struct {
	ID             int64      `bson:"id" json:"id"`
	URL            string     `bson:"url" json:"url"`
	Status         string     `bson:"status" json:"status"`
	Seconds        int        `bson:"seconds" json:"seconds"`
	FinishedAt     *time.Time `bson:"finished_at,omitempty" json:"finished_at,omitempty"`
	OptionalFailed int        `bson:"optional_failed,omitempty" json:"optional_failed,omitempty"`
}

func (m MergeRequest) ref() gitlab.MergeRequestRef {
	return gitlab.MergeRequestRef{Project: m.Project, IID: m.IID}
}

func (m MergeRequest) query() gitlab.MergeRequestQuery {
	return gitlab.MergeRequestQuery{MergeRequestRef: m.ref(), Branch: m.TargetBranch, MergeSHA: m.MergeSHA}
}

func (m MergeRequest) name() string {
	if m.Title == "" {
		return fmt.Sprintf("!%d in %s", m.IID, m.Project)
	}
	return fmt.Sprintf("!%d %s", m.IID, m.Title)
}

// mergeRequest returns a copy of the watched merge request, nil without one.
func (c Conversation) mergeRequest(number int64) *MergeRequest {
	for _, request := range c.MergeRequests {
		if request.Number == number {
			return &request
		}
	}
	return nil
}

// recordMergeRequest writes one phase to the feed, as an event of a question.
func (r *runner) recordMergeRequest(role Role, request MergeRequest, phase string, more map[string]any) {
	data := map[string]any{"question_id": request.Number, "phase": phase, "question": request.name(), "merge_url": request.URL}
	if phase == MergeOpen {
		data["done"], data["checked"], data["attention"] = request.Done, request.Checked, request.Attention
	}
	maps.Copy(data, more)
	r.record(EventUserQuestion, role, data)
	r.dirty = true
}

func (r *runner) replaceMergeRequest(request MergeRequest) {
	r.conv.MergeRequests = slices.Clone(r.conv.MergeRequests)
	index := slices.IndexFunc(r.conv.MergeRequests, func(other MergeRequest) bool { return other.Number == request.Number })
	r.conv.MergeRequests[index] = request
	r.dirty = true
}

func (r *runner) dropMergeRequest(number int64) {
	r.conv.MergeRequests = slices.DeleteFunc(slices.Clone(r.conv.MergeRequests), func(other MergeRequest) bool { return other.Number == number })
	delete(r.mergeReadsFailed, number)
	r.dirty = true
}

// closeRoomMergeRequests ends the watch with the conversation.
func (r *runner) closeRoomMergeRequests() {
	for _, request := range r.conv.MergeRequests {
		if request.Stage != MergeMerged {
			r.closeDecision(request, QuestionRoomClosed, "room_closed")
			r.recordMergeRequest(Primary, request, QuestionRoomClosed, nil)
		}
	}
	r.conv.MergeRequests = nil
}

// MergeRequestPipeline reads the jobs behind an open card's pipeline. They
// are not stored. more: the pipeline has jobs beyond these.
func (s *Service) MergeRequestPipeline(ctx context.Context, ownerID, conversationID string, number int64) (jobs []gitlab.PipelineJob, more bool, err error) {
	p, err := s.loadConversation(ctx, ownerID, conversationID, false, nil)
	if err != nil {
		return nil, false, err
	}
	request := p.mergeRequest(number)
	if s.mergeRequests == nil || request == nil || request.Pipeline == nil {
		return nil, false, ErrQuestionNotFound
	}
	return s.mergeRequests.ReadPipelineJobs(ctx, ownerID, request.Project, request.Pipeline.ID)
}
