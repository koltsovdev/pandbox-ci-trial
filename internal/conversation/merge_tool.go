package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// mergeRequestRequest is the journal event of the request_merge tool.
const mergeRequestRequest = "user.merge.request"

// waitingMergeLimit bounds the merge requests of one agent that are not
// decided yet.
const waitingMergeLimit = 3

// mergeTools reports whether the next process of role gets request_merge. An
// older runtime refuses the whole list of tools for an unknown one, so only a
// definite answer offers it.
func (r *runner) mergeTools(role Role) bool {
	if r.service.mergeRequests == nil || !r.questionTools(role) {
		return false
	}
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	offered, err := r.service.executions.RuntimeHas(ctx, r.conv.OwnerID, r.conv.SessionID, appRuntime.CapabilityUserMergeRequestsV1)
	return err == nil && offered
}

// requestMerge starts the watch of a merge request. It asks GitLab nothing:
// the runner must not wait for it, and the first read of the watch tells the
// agent what is wrong.
func (r *runner) requestMerge(from Role, arguments json.RawMessage) execution.PeerDecision {
	if tools := r.conv.Participant(from).StartTools; r.service.mergeRequests == nil || !tools.Merges {
		return execution.PeerDecision{Code: "merge_requests_unavailable", Message: "This agent cannot ask the user to accept merge requests."}
	}
	refuse := func(code, reason string) execution.PeerDecision {
		return execution.PeerDecision{Code: code, Message: "The merge request is not watched. " + reason}
	}
	form, refusal := readMergeForm(arguments)
	if refusal != "" {
		return refuse("invalid_request", refusal)
	}
	ref, err := r.service.mergeRequests.ParseMergeRequestURL(form.URL)
	switch {
	case errors.Is(err, gitlab.ErrOtherGitLab):
		return refuse("other_gitlab", "The link leads to another GitLab than the one connected to Pandbox. Ask the user in the chat instead.")
	case err != nil:
		return refuse("invalid_request", "url must be the link of a merge request in GitLab, such as https://gitlab.com/team/project/-/merge_requests/NUMBER.")
	}
	waiting := 0
	for _, other := range r.conv.MergeRequests {
		if other.ref() == ref {
			return refuse("already_watched", fmt.Sprintf("It is already #%d: its messages arrive on their own.", other.Number))
		}
		if other.Stage != MergeMerged {
			waiting++
		}
	}
	if waiting >= waitingMergeLimit {
		return refuse("too_many_merge_requests", fmt.Sprintf("%d others are not decided yet, that is the limit. Wait for a decision, or call %s for one that is no longer needed.", waiting, closeQuestionTool))
	}
	number, err := r.nextQuestionNumber()
	if err != nil {
		return refuse("store_unavailable", "Pandbox could not number it. Try again later.")
	}
	request := MergeRequest{Number: number, Project: ref.Project, IID: ref.IID, MergeForm: form, Stage: MergeChecks, Since: r.now()}
	r.conv.MergeRequests = append(slices.Clone(r.conv.MergeRequests), request)
	r.recordMergeRequest(from, request, MergeChecks, nil)
	r.afterSave(r.service.wakeMergeWatch)
	return execution.PeerDecision{OK: true, Message: fmt.Sprintf(
		"Merge request !%d is #%d. Pandbox watches it and writes to you when its pipeline fails, when the user decides and when the pipeline after the merge ends. "+
			"Do not wait or poll GitLab: do other work or end your turn.", ref.IID, number)}
}
