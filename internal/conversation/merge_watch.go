package conversation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

const (
	// mergeWatchPeriod is how often V1 reads the watched merge requests.
	mergeWatchPeriod  = time.Minute
	mergeWatchTimeout = 45 * time.Second
	mergeReadGiveUp   = 30 * time.Minute
	// mergeReadLimit: a watch ends after so many failed reads in a row.
	// They are counted, not timed: the computer may have slept meanwhile.
	// A pause the host asks for ends on its own and is not counted.
	mergeReadLimit = int(mergeReadGiveUp / mergeWatchPeriod)
)

// Each host has its own deadline and wake-up so a slow read cannot delay
// the other host's next decision. The empty host includes pre-GitHub watches.
type mergeWatch struct {
	MergeRequests
	wake chan struct{}
}

func mergeWatches(gitLab, gitHub MergeRequests) map[string]*mergeWatch {
	watches := make(map[string]*mergeWatch)
	for host, api := range map[string]MergeRequests{"": gitLab, githubHost: gitHub} {
		if api != nil {
			watches[host] = &mergeWatch{MergeRequests: api, wake: make(chan struct{}, 1)}
		}
	}
	return watches
}

// SetMergeRequests enables request_merge and starts the watches before recovery.
func (s *Service) SetMergeRequests(gitLab, gitHub MergeRequests) {
	s.mergeWatches = mergeWatches(gitLab, gitHub)
	for host := range s.mergeWatches {
		s.wg.Go(func() { s.watchMergeRequests(host) })
	}
}

func (w *mergeWatch) wakeUp() {
	if w == nil {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default: // one is due already
	}
}

func (s *Service) watchMergeRequests(host string) {
	ticker := time.NewTicker(mergeWatchPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-s.mergeWatches[host].wake:
		}
		ctx, cancel := context.WithTimeout(s.ctx, mergeWatchTimeout)
		s.readMergeRequests(ctx, host)
		cancel()
	}
}

type watchedMerge struct {
	runner  *runner
	owner   string
	request MergeRequest
}

// readMergeRequests reads every watched merge request once, those of one
// owner together with that owner's token. An empty watch makes no requests.
func (s *Service) readMergeRequests(ctx context.Context, host string) {
	for owner, watched := range s.watchedByOwner(ctx, host) {
		s.readOwnerMergeRequests(ctx, s.mergeWatches[host], owner, watched)
	}
}

func (s *Service) watchedByOwner(ctx context.Context, host string) map[string][]watchedMerge {
	s.mu.Lock()
	runners := slices.Collect(maps.Values(s.runners))
	s.mu.Unlock()
	owners := map[string][]watchedMerge{}
	for _, r := range runners {
		found := make(chan []watchedMerge, 1)
		if !r.postWait(ctx, func() {
			var watched []watchedMerge
			for _, request := range r.conv.MergeRequests {
				if request.Host == host {
					watched = append(watched, watchedMerge{r, r.conv.OwnerID, request})
				}
			}
			found <- watched
		}) {
			continue
		}
		for _, watched := range <-found {
			owners[watched.owner] = append(owners[watched.owner], watched)
		}
	}
	return owners
}

func (s *Service) readOwnerMergeRequests(ctx context.Context, api MergeRequests, owner string, watched []watchedMerge) {
	started := s.now().UTC()
	queries := make([]mergerequest.MergeRequestQuery, 0, len(watched))
	unknown, preflight := false, false
	for _, one := range watched {
		queries = append(queries, one.request.query())
		unknown = unknown || one.request.Stage != MergeMerged && !one.request.CanDecide
		if a := one.request.Action; a != nil && a.State == AnswerPending && a.Decision != MergeReturn && !started.Before(a.Deadline) {
			preflight = true
		}
	}
	// Check the scope first for a change. Especially for Close, keep the
	// fresh head/target read as close as possible to the unguarded write.
	var permission *bool
	if preflight {
		permission = s.readMergePermission(ctx, api, owner)
		started = s.now().UTC()
	}
	answers, err := api.ReadMergeRequests(ctx, owner, queries)
	lost := errors.Is(err, credentials.ErrNotFound) || errors.Is(err, mergerequest.ErrAuthorizationRejected)
	if err != nil && !lost {
		s.missOwnerMergeRequests(watched, err, started)
		return
	}
	if !lost && unknown && !preflight {
		permission = s.readMergePermission(ctx, api, owner)
	}
	for index, one := range watched {
		var answer *mergerequest.MergeRequestAnswer
		if !lost {
			answer = &answers[index]
			if retryMergeRead(answer.Err) {
				s.missOwnerMergeRequests(watched[index:index+1], answer.Err, started)
				continue
			}
		}
		// The scope lookup may have used up the pass after the host answered.
		one.runner.postWait(s.ctx, func() { one.runner.observeMergeRequest(one.request, answer, permission, started) })
	}
}

// A refusal for one pull request is definitive only for that watch.
func retryMergeRead(err error) bool {
	return err != nil && !errors.Is(err, mergerequest.ErrAuthorizationRejected)
}

func (s *Service) readMergePermission(ctx context.Context, api MergeRequests, owner string) *bool {
	allowed, err := api.CanDecide(ctx, owner)
	if errors.Is(err, mergerequest.ErrAuthorizationRejected) {
		return new(false)
	}
	if err != nil {
		s.logger.Warn("Token scopes could not be read; keeping previous permissions", "error", err)
		return nil
	}
	return &allowed
}

func (s *Service) missOwnerMergeRequests(watched []watchedMerge, err error, started time.Time) {
	s.logger.Warn("merge requests could not be read; retrying", "count", len(watched), "error", err)
	limited := errors.Is(err, mergerequest.ErrRateLimited)
	for _, one := range watched {
		a := one.request.Action
		if a.Active() {
			// No write has started. A later watch must not silently apply a
			// destructive decision long after a failed preflight. A read-only
			// return can wait, and checking always needs a successful read.
			if a.State == AnswerPending && a.Decision != MergeReturn && !started.Before(a.Deadline) {
				reason := "gitlab_unavailable"
				if limited {
					reason = "gitlab_limited"
				}
				one.runner.postWait(s.ctx, func() {
					one.runner.settleMergeRequest(one.request, func(m MergeRequest) error {
						if m.Action == a {
							one.runner.rejectDecision(&m, reason)
						}
						return nil
					})
				})
			}
			continue
		}
		if !limited {
			one.runner.postWait(s.ctx, func() { one.runner.missMergeRequest(one.request) })
		}
	}
}

// missMergeRequest counts a read that failed, and gives the watch up when too
// many did: the agent must not wait for news that never come.
func (r *runner) missMergeRequest(asked MergeRequest) {
	r.settleMergeRequest(asked, func(request MergeRequest) error {
		if request.Action.Active() {
			return nil
		}
		if r.mergeReadsFailed == nil {
			r.mergeReadsFailed = map[int64]int{}
		}
		r.mergeReadsFailed[request.Number]++
		if r.mergeReadsFailed[request.Number] < mergeReadLimit {
			return nil
		}
		return r.endMergeRequest(request, mergeLost, fmt.Sprintf("Pandbox stopped watching it after %d failed attempts to read it in %s. Tell the user, or call %s again later.",
			mergeReadLimit, request.site(), requestMergeTool))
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
