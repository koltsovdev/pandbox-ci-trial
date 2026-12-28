package conversation

import (
	"cmp"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/gitlab"
)

const (
	// pipelineWait: GitLab creates the pipeline of a commit a little after it.
	pipelineWait = 3 * time.Minute
	// mergeResultsKept: a failed pipeline after a merge can be retried, and
	// the agent hears each new result for this long.
	mergeResultsKept = 24 * time.Hour
)

// observeMergeRequest applies what GitLab showed for the query of asked, nil
// when it gives V1 no access.
// A nil permission keeps this request's last answer, false before the first.
func (r *runner) observeMergeRequest(asked MergeRequest, answer *gitlab.MergeRequestAnswer, permission *bool, started time.Time) {
	r.settleMergeRequest(asked, func(request MergeRequest) error {
		if asked.Action != request.Action {
			return nil
		}
		delete(r.mergeReadsFailed, request.Number)
		if request.Action.Active() {
			var seen *gitlab.MergeRequest
			if answer != nil {
				seen = answer.MergeRequest
			}
			return r.observeDecision(request, seen, permission, started)
		}
		switch {
		case answer == nil:
			return r.endMergeRequest(request, mergeLost, "GitLab is not connected to Pandbox or rejects its token. Pandbox stopped watching it.")
		case request.Stage == MergeMerged:
			return r.observeMergedPipeline(request, answer.Pipeline)
		default:
			allowed := request.CanDecide
			if permission != nil {
				allowed = *permission
			}
			return r.observeWaiting(request, answer.MergeRequest, allowed)
		}
	})
}

// endMergeRequest tells the agent why the watch ends without a decision. In
// the feed a merged one stays merged.
func (r *runner) endMergeRequest(request MergeRequest, phase, outcome string) error {
	return r.tellMergeRequest(request, phase, mergeMessage{
		outcome: outcome,
		settle: func() {
			if request.Stage != MergeMerged {
				r.recordMergeRequest(Primary, request, phase, nil)
			}
			r.dropMergeRequest(request.Number)
		},
	})
}

func (r *runner) observeWaiting(request MergeRequest, seen *gitlab.MergeRequest, allowed bool) error {
	if seen == nil {
		return r.endMergeRequest(request, mergeLost, "Pandbox cannot read it in GitLab and stopped watching it. Check the link and what the connected token can see.")
	}
	now := r.now()
	previous := request
	request.Title, request.URL = bounded(strings.Join(strings.Fields(seen.Title), " "), questionLineLimit), seen.URL
	request.SourceBranch, request.TargetBranch, request.SHA = seen.SourceBranch, seen.TargetBranch, seen.SHA
	request.Files, request.Additions, request.Deletions = seen.Files, seen.Additions, seen.Deletions
	request.CanDecide = allowed && seen.CanMerge
	if request.SHA != previous.SHA || request.TargetBranch != previous.TargetBranch {
		request.Choice = nil
	}
	switch seen.State {
	case gitlab.MergeRequestMerged:
		return r.settleMerged(request, seen)
	case gitlab.MergeRequestClosed:
		choice := request.Choice.of(MergeClose)
		return r.tellMergeRequest(request, mergeClosed, mergeMessage{
			choice:  choice,
			outcome: "closed without merging" + choice.place() + choice.comment(),
			settle: func() {
				r.recordMergeRequest(Primary, request, mergeClosed, choice.data())
				r.dropMergeRequest(request.Number)
			},
		})
	case gitlab.MergeRequestOpened:
	default:
		return nil // GitLab is changing it: the next read knows
	}
	if seen.Draft {
		return r.endMergeRequest(request, mergeDraft, "it is a draft. Mark it as ready and call "+requestMergeTool+" again.")
	}
	return r.observeOpenPipeline(request, previous, seen.Pipeline, now)
}

func (r *runner) observeOpenPipeline(request, previous MergeRequest, pipeline *gitlab.Pipeline, now time.Time) error {
	if pipeline != nil && pipeline.Failed() {
		return r.endMergeRequest(request, mergeFailed, "its pipeline "+pipelineReport(*pipeline)+"\nIt does not wait for the user any more. Fix it, push and call "+requestMergeTool+" again.")
	}
	stage := MergeOpen
	switch {
	case request.SHA != previous.SHA && previous.SHA != "":
		// The card of another commit always leaves first, so a page that
		// shows it notices.
		stage, request.Since = MergeChecks, now
	case request.SHA == "" || pipeline != nil && !pipeline.Finished():
		stage = MergeChecks
	case pipeline == nil && previous.Stage != MergeOpen && now.Sub(request.Since) < pipelineWait:
		stage = MergeChecks // it may not exist yet
	}
	if stage == MergeOpen {
		// A successful observation now exposes last_action. A missed read,
		// transitional state or failed admission cannot establish that.
		request.UnseenFailure = false
	}
	request.Stage, request.Pipeline = stage, nil
	if stage == MergeOpen && pipeline != nil && pipeline.Status != gitlab.StatusSkipped {
		request.Pipeline = &MergePipeline{ID: pipeline.ID, URL: pipeline.URL, Status: pipeline.Status, Seconds: int(pipeline.Duration / time.Second),
			FinishedAt: pipeline.FinishedAt, OptionalFailed: len(pipeline.OptionalFailedJobs)}
	}
	if stage != previous.Stage {
		request.Since = now
		r.recordMergeRequest(Primary, request, stage, nil)
	}
	if !reflect.DeepEqual(request, previous) {
		r.replaceMergeRequest(request)
	}
	return nil
}

// settleMerged tells the agent of the merge and goes on to its pipeline.
func (r *runner) settleMerged(request MergeRequest, seen *gitlab.MergeRequest) error {
	choice := request.Choice.of(MergeKeepBranch, MergeDeleteBranch)
	outcome := "merged into " + request.TargetBranch + choice.place()
	if choice != nil {
		// GitLab deletes the branch on its own, and may refuse to.
		outcome += map[string]string{MergeKeepBranch: ", source branch kept", MergeDeleteBranch: ", source branch deletion requested"}[choice.Action]
	}
	outcome += choice.comment() + "\nThe result of the pipeline of " + request.TargetBranch + " arrives later. Do not poll."
	return r.tellMergeRequest(request, MergeMerged, mergeMessage{
		choice:  choice,
		outcome: outcome,
		settle: func() {
			r.recordMergeRequest(Primary, request, MergeMerged, choice.data())
			request.Action, request.UnseenFailure = nil, false
			request.Stage, request.Since, request.Pipeline, request.Choice = MergeMerged, r.now(), nil, nil
			// A merge without a commit of its own leaves the head of the changes.
			request.MergeSHA = cmp.Or(seen.MergeSHA, seen.SHA)
			r.replaceMergeRequest(request)
		},
	})
}

// observeMergedPipeline tells each result of the pipeline after the merge
// once. A failed one can be retried, so it is watched until it passes.
func (r *runner) observeMergedPipeline(request MergeRequest, pipeline *gitlab.Pipeline) error {
	age := r.now().Sub(request.Since)
	drop := func() { r.dropMergeRequest(request.Number) }
	switch {
	case pipeline == nil && request.Reported == "" && age >= pipelineWait:
		outcome := fmt.Sprintf("no pipeline of %s appeared within %.0f minutes of the merge. Nothing more will be reported.",
			request.TargetBranch, pipelineWait.Minutes())
		return r.tellMergeRequest(request, "no_pipeline", mergeMessage{outcome: outcome, settle: drop})
	case age >= mergeResultsKept:
		drop()
		return nil
	case pipeline == nil || !pipeline.Finished():
		return nil
	}
	result := pipeline.Status
	if pipeline.FinishedAt != nil {
		result = fmt.Sprintf("%s:%d", result, pipeline.FinishedAt.Unix())
	}
	if result == request.Reported {
		return nil
	}
	outcome, settle := fmt.Sprintf("after the merge, the pipeline of %s %s", request.TargetBranch, pipelineReport(*pipeline)), drop
	if pipeline.Failed() {
		outcome += "\nIf it is retried within a day, its new result arrives too. Do not poll."
		settle = func() {
			request.Reported = result
			r.replaceMergeRequest(request)
		}
	}
	return r.tellMergeRequest(request, "pipeline:"+result, mergeMessage{outcome: outcome, settle: settle})
}
