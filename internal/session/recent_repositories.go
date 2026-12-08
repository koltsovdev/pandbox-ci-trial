package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/repositories"
)

type RecentRepositoryCatalog interface {
	Get(context.Context, string, string) (repositories.Repository, error)
}

// AuthorizedRecentRepositories returns the owner's most recent accessible
// repositories in session history order. Each candidate is reauthorized by
// its own source. A partial provider failure stays visible to the caller.
func AuthorizedRecentRepositories(ctx context.Context, history RecentRepositoryStore, catalog RecentRepositoryCatalog, ownerID string, limit int) (repositories.Page, error) {
	if history == nil || limit < 1 || limit > 20 {
		return repositories.Page{}, ErrInvalidInput
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	page := repositories.Page{Repositories: make([]repositories.Repository, 0, limit), IncompleteSources: []string{}}
	answered, failed := map[string]bool{}, map[string]error{}
	var after *RecentRepository
	for len(page.Repositories) < limit {
		candidates, err := history.RecentRepositories(ctx, ownerID, after, 50)
		if err != nil {
			return page, err
		}
		if len(candidates) == 0 {
			break
		}
		for start := 0; start < len(candidates) && len(page.Repositories) < limit; {
			batchSize := min(3, limit-len(page.Repositories))
			end := min(start+batchSize, len(candidates))
			type result struct {
				source     string
				repository repositories.Repository
				err        error
				skipped    bool
			}
			results := make([]result, end-start)
			var wait sync.WaitGroup
			for i := start; i < end; i++ {
				source, err := repositories.SourceOf(candidates[i].RepositoryID)
				results[i-start].source = source
				if err != nil {
					results[i-start].err = ErrInvalidInput
					continue
				}
				// After one failure, a source is not asked again in this response.
				if failed[source] != nil {
					results[i-start].skipped = true
					continue
				}
				wait.Add(1)
				go func(index int) {
					defer wait.Done()
					results[index-start].repository, results[index-start].err = catalog.Get(ctx, ownerID, candidates[index].RepositoryID)
				}(i)
			}
			wait.Wait()
			for _, result := range results {
				switch {
				case result.skipped:
				case errors.Is(result.err, repositories.ErrNotConnected):
				case errors.Is(result.err, repositories.ErrNotFound):
					// A generic 403 is ErrRejected: an authorization failure,
					// not evidence that the repository can be silently removed.
					answered[result.source] = true
				case errors.Is(result.err, ErrInvalidInput):
					return page, result.err
				case result.err != nil:
					if ctx.Err() != nil {
						return page, ctx.Err()
					}
					if failed[result.source] == nil {
						failed[result.source] = result.err
						page.Outcomes = append(page.Outcomes, repositories.SourceOutcome{Source: result.source, Outcome: repositories.OutcomeFailed, Err: result.err})
					}
				default:
					answered[result.source] = true
					if len(page.Repositories) < limit {
						page.Repositories = append(page.Repositories, result.repository)
					}
				}
			}
			start = end
		}
		if len(candidates) < 50 {
			break
		}
		after = &candidates[len(candidates)-1]
	}
	if ctx.Err() != nil {
		return page, ctx.Err()
	}
	for _, source := range []string{repositories.SourceGitLab, repositories.SourceGitHub} {
		if failed[source] != nil {
			page.IncompleteSources = append(page.IncompleteSources, source)
		}
	}
	if len(failed) > 0 && len(answered) == 0 {
		return page, repositories.ErrUnavailable
	}
	return page, nil
}
