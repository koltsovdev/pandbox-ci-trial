// Package mergerequest describes the review and checks shared by repository hosts.
package mergerequest

import (
	"errors"
	"slices"
	"time"
)

var (
	ErrNotMergeRequest       = errors.New("the link does not name a merge request")
	ErrAuthorizationRejected = errors.New("authorization was rejected")
	ErrResourceNotFound      = errors.New("resource was not found")
	ErrRateLimited           = errors.New("rate limit was reached")
	ErrInvalidRequest        = errors.New("request was rejected")
	ErrChanged               = errors.New("resource has changed")
)

// The states of a merge request.
const (
	MergeRequestOpened = "opened"
	MergeRequestMerged = "merged"
	MergeRequestClosed = "closed"
)

// The final states of a pipeline, a stage and a job.
const (
	StatusSuccess  = "success"
	StatusFailed   = "failed"
	StatusCanceled = "canceled"
	StatusSkipped  = "skipped"
	StatusManual   = "manual" // only manual jobs are left
)

// MergeRequestRef names a merge request on a connected host.
type MergeRequestRef struct {
	Project string // its full path
	IID     int
}

// MergeRequest is a merge request as its host shows it now.
type MergeRequest struct {
	Title, URL, SourceBranch, TargetBranch string
	State                                  string
	Draft                                  bool
	// MergeStatus is the host's reason why it can or cannot be merged now,
	// such as mergeable, conflict or not_approved.
	MergeStatus string
	MergeMethod string // the method the host will use, if known
	// SHA is the head of its changes, MergeSHA the merge commit: empty
	// before the merge, and after one that made no commit.
	SHA, MergeSHA               string
	CanMerge                    bool // the project allows it to the token's user
	Files, Additions, Deletions int
	// Pipeline is that of SHA, nil when there is none.
	Pipeline *Pipeline
}

// Pipeline is a pipeline as its host shows it now.
type Pipeline struct {
	ID         int64
	URL        string
	Status     string
	Duration   time.Duration
	FinishedAt *time.Time
	Stages     []PipelineStage
	// The first failed jobs. An optional one does not fail the pipeline.
	FailedJobs, OptionalFailedJobs []string
}

type PipelineStage struct{ Name, Status string }

// Finished: nothing runs or will run without a person.
func (p Pipeline) Finished() bool {
	return slices.Contains([]string{StatusSuccess, StatusFailed, StatusCanceled, StatusSkipped, StatusManual}, p.Status)
}

// Failed: the pipeline ended without passing.
func (p Pipeline) Failed() bool { return p.Status == StatusFailed || p.Status == StatusCanceled }

// MergeRequestQuery asks for a merge request, or with a MergeSHA for the
// pipeline of that commit in Branch.
type MergeRequestQuery struct {
	MergeRequestRef
	Branch, MergeSHA string
}

// MergeRequestAnswer has what its query asked for, nil when the host has none
// or does not show it to the token's user.
type MergeRequestAnswer struct {
	Err          error // this query alone could not be answered
	MergeRequest *MergeRequest
	Pipeline     *Pipeline
}

// PipelineJob is the last run of a job.
type PipelineJob struct {
	Name, Stage, Status, URL string
	Optional                 bool // its failure does not fail the pipeline
	Duration                 time.Duration
	Runs                     int
	CodeQuality              *CodeQuality // of a failed job, nil without a report
}
