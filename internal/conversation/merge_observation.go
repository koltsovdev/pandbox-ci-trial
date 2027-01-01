package conversation

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

const (
	// Checks can appear a little after the commit.
	pipelineWait = 3 * time.Minute
	// mergeResultsKept: a failed pipeline after a merge can be retried, and
	// the agent hears each new result for this long.
	mergeResultsKept = 24 * time.Hour
)

// observeMergeRequest applies what the host showed for the query of asked, nil
// when it gives V1 no access.
// A nil permission keeps this request's last answer, false before the first.
func (r *runner) observeMergeRequest(asked MergeRequest, answer *mergerequest.MergeRequestAnswer, permission *bool, started time.Time, preflight bool) {
	r.settleMergeRequest(asked, func(request MergeRequest) error {
		if asked.Action != request.Action {
			return nil
		}
		// An ordinary watch can straddle the Undo deadline. It cannot
		// dispatch a write or consume a preflight retry.
		a := request.Action
		if preflight {
			if !a.due(started) {
				return nil
			}
			if a.writeExpired(r.now()) {
				r.rejectDecision(&request, "decision_expired")
				return nil
			}
		} else if a.needsPreflight(r.now()) {
			return nil
		}
		delete(r.mergeReadsFailed, request.Number)
		if answer != nil && errors.Is(answer.Err, mergerequest.ErrAuthorizationRejected) {
			// A dispatched decision still needs its normal grace period.
			if a := request.Action; a.Active() {
				if a.State != AnswerPending {
					return r.observeDecision(request, nil, permission, started)
				}
				r.failDecision(&request, "gitlab_forbidden", mergeFailureReasons["gitlab_forbidden"])
				r.replaceMergeRequest(request)
			}
			return r.endMergeRequest(request, mergeLost, stoppedWatching(stoppedTokenCannotRead), "The connected GitHub token cannot read this pull request or its checks. Tell the user that a classic token with the repo scope can.")
		}
		if request.Action.Active() {
			var seen *mergerequest.MergeRequest
			if answer != nil {
				seen = answer.MergeRequest
			}
			return r.observeDecision(request, seen, permission, started)
		}
		switch {
		case answer == nil:
			return r.endMergeRequest(request, mergeLost, stoppedWatching(stoppedNotConnected), request.site()+" is not connected to Pandbox or rejects its token. Pandbox stopped watching it.")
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
func (r *runner) endMergeRequest(request MergeRequest, phase string, update *MessageUpdate, outcome string) error {
	if a := request.Action; phase == mergeLost && request.UnseenFailure && a != nil && a.ReasonCode == "outcome_unconfirmed" {
		// The chat did not take the message of a lost decision, and the next
		// read ends the watch for its own reason. The decision can still have
		// been carried out, and nobody was told.
		update = stoppedWatching(stoppedDecisionUnknown)
	}
	return r.tellMergeRequest(request, phase, mergeMessage{
		update:  update,
		outcome: outcome,
		settle: func() {
			if request.Stage != MergeMerged {
				r.recordMergeRequest(Primary, request, phase, nil)
			}
			r.dropMergeRequest(request.Number)
		},
	})
}

func (r *runner) observeWaiting(request MergeRequest, seen *mergerequest.MergeRequest, allowed bool) error {
	if seen == nil {
		return r.endMergeRequest(request, mergeLost, stoppedWatching(stoppedNotFound), "Pandbox cannot read it in "+request.site()+" and stopped watching it. Check the link and what the connected token can see.")
	}
	now := r.now()
	previous := request
	request.Title, request.URL = bounded(strings.Join(strings.Fields(seen.Title), " "), questionLineLimit), seen.URL
	request.SourceBranch, request.TargetBranch, request.SHA = seen.SourceBranch, seen.TargetBranch, seen.SHA
	request.Files, request.Additions, request.Deletions = seen.Files, seen.Additions, seen.Deletions
	request.CanDecide = allowed && seen.CanMerge
	if seen.State != mergerequest.MergeRequestMerged && seen.State != mergerequest.MergeRequestClosed {
		request.CanDeleteBranch = seen.CanDeleteBranch // the branch may be gone afterwards
	}
	request.MergeMethod = ""
	if seen.MergeMethod == "squash" || seen.MergeMethod == "rebase" {
		request.MergeMethod = seen.MergeMethod
	}
	if request.SHA != previous.SHA || request.TargetBranch != previous.TargetBranch {
		request.Choice = nil
	}
	switch seen.State {
	case mergerequest.MergeRequestMerged:
		return r.settleMerged(request, seen)
	case mergerequest.MergeRequestClosed:
		choice := request.Choice.of(MergeClose)
		return r.tellMergeRequest(request, mergeClosed, mergeMessage{
			choice:  choice,
			update:  &MessageUpdate{Type: updateClosed},
			outcome: "closed without merging" + choice.place(request.site()) + choice.comment(),
			settle: func() {
				r.recordMergeRequest(Primary, request, mergeClosed, choice.data())
				r.dropMergeRequest(request.Number)
			},
		})
	case mergerequest.MergeRequestOpened:
	default:
		return nil // The host is changing it. Read it again.
	}
	if seen.Draft {
		return r.endMergeRequest(request, mergeDraft, &MessageUpdate{Type: updateDraft}, "it is a draft. Mark it as ready and call "+requestMergeTool+" again.")
	}
	return r.observeOpenPipeline(request, previous, seen.Pipeline, now)
}

func (r *runner) observeOpenPipeline(request, previous MergeRequest, pipeline *mergerequest.Pipeline, now time.Time) error {
	if pipeline != nil && pipeline.Failed() {
		return r.endMergeRequest(request, mergeFailed, pipelineUpdate(updateFailed, *pipeline), "its "+request.pipelineReport(*pipeline)+"\nIt does not wait for the user any more. Fix it, push and call "+requestMergeTool+" again.")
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
	if stage == MergeOpen && pipeline != nil && pipeline.Status != mergerequest.StatusSkipped {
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
func (r *runner) settleMerged(request MergeRequest, seen *mergerequest.MergeRequest) error {
	choice := request.Choice.of(MergeKeepBranch, MergeDeleteBranch)
	outcome := "merged into " + request.TargetBranch + choice.place(request.site())
	if choice != nil {
		// Deletion is best effort and cannot change a successful merge.
		outcome += map[string]string{MergeKeepBranch: ", source branch kept", MergeDeleteBranch: ", source branch deletion requested"}[choice.Action]
	}
	outcome += choice.comment()
	if request.Host == githubHost {
		outcome += "\nResults of checks on the merged commit arrive later. Do not poll."
	} else {
		outcome += "\nThe result of the pipeline of " + request.TargetBranch + " arrives later. Do not poll."
	}
	return r.tellMergeRequest(request, MergeMerged, mergeMessage{
		choice:  choice,
		update:  &MessageUpdate{Type: updateMerged, TargetBranch: request.TargetBranch},
		outcome: outcome,
		settle: func() {
			r.recordMergeRequest(Primary, request, MergeMerged, choice.data())
			r.rememberBranchChoice(request, choice)
			request.Action, request.UnseenFailure = nil, false
			request.Stage, request.Since, request.Pipeline, request.Choice = MergeMerged, r.now(), nil, nil
			request.MergeSHA = seen.MergeSHA
			if request.Host == "" && request.MergeSHA == "" {
				// A GitLab fast-forward may leave no merge commit.
				request.MergeSHA = seen.SHA
			}
			r.replaceMergeRequest(request)
		},
	})
}

// observeMergedPipeline tells each result of the pipeline after the merge
// once. A failed one can be retried, so it is watched until it passes.
func (r *runner) observeMergedPipeline(request MergeRequest, pipeline *mergerequest.Pipeline) error {
	age := r.now().Sub(request.Since)
	drop := func() { r.dropMergeRequest(request.Number) }
	switch {
	case pipeline == nil && request.Reported == "" && age >= pipelineWait:
		outcome := fmt.Sprintf("no pipeline of %s appeared within %.0f minutes of the merge. Nothing more will be reported.",
			request.TargetBranch, pipelineWait.Minutes())
		if request.Host == githubHost {
			outcome = fmt.Sprintf("no checks appeared on the merged commit within %.0f minutes. Nothing more will be reported.", pipelineWait.Minutes())
		}
		return r.tellMergeRequest(request, "no_pipeline", mergeMessage{
			update: &MessageUpdate{Type: updateNoPipeline, TargetBranch: request.TargetBranch}, outcome: outcome, settle: drop})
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
	if request.Host == githubHost {
		// Reruns can have no finish time or finish in the same second.
		result = fmt.Sprintf("%s:%d", result, pipeline.ID)
	}
	if result == request.Reported {
		return nil
	}
	outcome, settle := "after the merge, "+request.pipelineReport(*pipeline), drop
	if pipeline.Failed() {
		outcome += "\nIf it is retried within a day, its new result arrives too. Do not poll."
		settle = func() {
			request.Reported = result
			r.replaceMergeRequest(request)
		}
	}
	update := pipelineUpdate(updatePipeline, *pipeline)
	update.TargetBranch = request.TargetBranch
	return r.tellMergeRequest(request, "pipeline:"+result, mergeMessage{update: update, outcome: outcome, settle: settle})
}
