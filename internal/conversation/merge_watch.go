package conversation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

const (
	// mergeWatchPeriod is how often V1 reads the watched merge requests.
	mergeWatchPeriod  = time.Minute
	mergeWatchTimeout = 45 * time.Second
	// mergeReadLimit: a watch ends after so many failed reads in a row.
	// They are counted, not timed: the computer may have slept meanwhile.
	// A pause GitLab asks for ends on its own and is not counted.
	mergeReadLimit = int(30 * time.Minute / mergeWatchPeriod)
	// pipelineWait: GitLab creates the pipeline of a commit a little after it.
	pipelineWait = 3 * time.Minute
	// mergeResultsKept: a failed pipeline after a merge can be retried, and
	// the agent hears each new result for this long.
	mergeResultsKept = 24 * time.Hour
)

// SetMergeRequests enables request_merge and starts the watch; it is called
// before recovery.
func (s *Service) SetMergeRequests(api MergeRequests) {
	s.mergeRequests = api
	s.wg.Add(1)
	go s.watchMergeRequests()
}

// wakeMergeWatch asks for a read before the next one is due.
func (s *Service) wakeMergeWatch() {
	select {
	case s.mergeWake <- struct{}{}:
	default: // one is due already
	}
}

func (s *Service) watchMergeRequests() {
	defer s.wg.Done()
	ticker := time.NewTicker(mergeWatchPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-s.mergeWake:
		}
		ctx, cancel := context.WithTimeout(s.ctx, mergeWatchTimeout)
		s.readMergeRequests(ctx)
		cancel()
	}
}

type watchedMerge struct {
	runner  *runner
	owner   string
	request MergeRequest
}

// readMergeRequests reads every watched merge request once, those of one
// owner together with that owner's token. It asks GitLab nothing while there
// are none.
func (s *Service) readMergeRequests(ctx context.Context) {
	s.mu.Lock()
	runners := slices.Collect(maps.Values(s.runners))
	s.mu.Unlock()
	owners := map[string][]watchedMerge{}
	for _, r := range runners {
		found := make(chan []watchedMerge, 1)
		if !r.postWait(ctx, func() {
			var watched []watchedMerge
			for _, request := range r.conv.MergeRequests {
				watched = append(watched, watchedMerge{r, r.conv.OwnerID, request})
			}
			found <- watched
		}) {
			continue
		}
		for _, watched := range <-found {
			owners[watched.owner] = append(owners[watched.owner], watched)
		}
	}
	for owner, watched := range owners {
		queries := make([]gitlab.MergeRequestQuery, 0, len(watched))
		allowed, unknown := true, false
		for _, one := range watched {
			queries = append(queries, one.request.query())
			unknown = unknown || one.request.Stage != MergeMerged && !one.request.CanDecide
		}
		answers, err := s.mergeRequests.ReadMergeRequests(ctx, owner, queries)
		unread := err != nil && !errors.Is(err, gitlab.ErrRateLimited)
		if err == nil && unknown {
			allowed, err = s.mergeRequests.CanDecide(ctx, owner)
			if errors.Is(err, gitlab.ErrAuthorizationRejected) {
				err = nil // it reads, and says no more about itself
			}
		}
		// Without access nothing about them can become known.
		lost := errors.Is(err, credentials.ErrNotFound) || errors.Is(err, gitlab.ErrAuthorizationRejected)
		if err != nil && !lost {
			s.logger.Warn("merge requests could not be read; retrying", "count", len(watched), "error", err)
			for _, one := range watched {
				if unread {
					// The time of this pass may be up: GitLab did not answer.
					one.runner.postWait(s.ctx, func() { one.runner.missMergeRequest(one.request) })
				}
			}
			continue
		}
		for index, one := range watched {
			var answer *gitlab.MergeRequestAnswer
			if !lost {
				answer = &answers[index]
			}
			one.runner.postWait(ctx, func() { one.runner.observeMergeRequest(one.request, answer, allowed) })
		}
	}
}

// observeMergeRequest applies what GitLab showed for the query of asked, nil
// when it gives V1 no access.
// allowed: the token may change merge requests.
func (r *runner) observeMergeRequest(asked MergeRequest, answer *gitlab.MergeRequestAnswer, allowed bool) {
	r.settleMergeRequest(asked, func(request MergeRequest) error {
		delete(r.mergeReadsFailed, request.Number)
		switch {
		case answer == nil:
			return r.endMergeRequest(request, mergeLost, "GitLab is not connected to Pandbox or rejects its token. Pandbox stopped watching it.")
		case request.Stage == MergeMerged:
			return r.observeMergedPipeline(request, answer.Pipeline)
		default:
			return r.observeWaiting(request, answer.MergeRequest, allowed)
		}
	})
}

// missMergeRequest counts a read that failed, and gives the watch up when too
// many did: the agent must not wait for news that never come.
func (r *runner) missMergeRequest(asked MergeRequest) {
	r.settleMergeRequest(asked, func(request MergeRequest) error {
		if r.mergeReadsFailed == nil {
			r.mergeReadsFailed = map[int64]int{}
		}
		r.mergeReadsFailed[request.Number]++
		if r.mergeReadsFailed[request.Number] < mergeReadLimit {
			return nil
		}
		return r.endMergeRequest(request, mergeLost, fmt.Sprintf("Pandbox could not read it in GitLab for %d minutes and stopped watching it. Tell the user, or call %s again later.",
			mergeReadLimit, requestMergeTool))
	})
}

// settleMergeRequest applies the result of a read of asked. A message that
// cannot be admitted now leaves everything as it was, and the next read
// repeats it.
func (r *runner) settleMergeRequest(asked MergeRequest, apply func(MergeRequest) error) {
	current := r.conv.mergeRequest(asked.Number)
	if current == nil || current.query() != asked.query() && current.Stage == MergeMerged || r.closing() || r.conv.Status != StatusActive || r.confirmMemory() != nil {
		return
	}
	if err := apply(*current); err != nil {
		r.service.logger.Warn("conversation could not take the outcome of a merge request; retrying", "conversation_id", r.conv.ID, "question", current.Number, "error", err)
	}
	if r.dirty {
		r.save()
	}
}

// endMergeRequest tells the agent why the watch ends without a decision. In
// the feed a merged one stays merged.
func (r *runner) endMergeRequest(request MergeRequest, phase, outcome string) error {
	return r.tellMergeRequest(request, phase, nil, outcome, func() {
		if request.Stage != MergeMerged {
			r.recordMergeRequest(Primary, request, phase, nil)
		}
		r.dropMergeRequest(request.Number)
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
	if request.SHA != previous.SHA {
		request.Choice = nil
	}
	switch seen.State {
	case gitlab.MergeRequestMerged:
		return r.settleMerged(request, seen)
	case gitlab.MergeRequestClosed:
		choice := request.Choice.of(MergeClose)
		return r.tellMergeRequest(request, mergeClosed, choice, "closed without merging"+choice.place()+choice.comment(), func() {
			r.recordMergeRequest(Primary, request, mergeClosed, choice.data())
			r.dropMergeRequest(request.Number)
		})
	case gitlab.MergeRequestOpened:
	default:
		return nil // GitLab is changing it: the next read knows
	}
	if seen.Draft {
		return r.endMergeRequest(request, mergeDraft, "it is a draft. Mark it as ready and call "+requestMergeTool+" again.")
	}
	pipeline := seen.Pipeline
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
	return r.tellMergeRequest(request, MergeMerged, choice, outcome, func() {
		r.recordMergeRequest(Primary, request, MergeMerged, choice.data())
		request.Stage, request.Since, request.Pipeline, request.Choice = MergeMerged, r.now(), nil, nil
		// A merge without a commit of its own leaves the head of the changes.
		request.MergeSHA = cmp.Or(seen.MergeSHA, seen.SHA)
		r.replaceMergeRequest(request)
	})
}

// observeMergedPipeline tells each result of the pipeline after the merge
// once. A failed one can be retried, so it is watched until it passes.
func (r *runner) observeMergedPipeline(request MergeRequest, pipeline *gitlab.Pipeline) error {
	age := r.now().Sub(request.Since)
	drop := func() { r.dropMergeRequest(request.Number) }
	switch {
	case pipeline == nil && request.Reported == "" && age >= pipelineWait:
		return r.tellMergeRequest(request, "no_pipeline", nil, fmt.Sprintf("no pipeline of %s appeared within %.0f minutes of the merge. Nothing more will be reported.",
			request.TargetBranch, pipelineWait.Minutes()), drop)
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
	return r.tellMergeRequest(request, "pipeline:"+result, nil, outcome, settle)
}
