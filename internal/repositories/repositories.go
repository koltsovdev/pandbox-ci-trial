// Package repositories is the one V1 view of the owner's repositories across
// connected sources (GitLab and github.com). Clients receive opaque string IDs
// and never parse them; this package is the only place that does.
package repositories

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

// Sources, in merge order: on equal activity GitLab comes before GitHub.
const (
	SourceGitLab = "gitlab"
	SourceGitHub = "github"
)

const (
	// MaxResults is the product limit of one listing: page×per_page never
	// exceeds it, and GitHub is read up to its 1000 most recently pushed
	// repositories. A repository beyond it is not found, even by exact name.
	MaxResults = 1000
	// maxRequests and listTimeout are shared by all sources of one response.
	maxRequests = 30
	listTimeout = 20 * time.Second
	// gitLabPageSize is the upstream page size used while collecting matches.
	gitLabPageSize = 100
	githubIDPrefix = SourceGitHub + ":"
)

var (
	ErrInvalidID      = errors.New("repository ID is invalid")
	ErrInvalidRequest = errors.New("repository listing request is invalid")
	ErrNotFound       = errors.New("repository was not found")
	// ErrNotConnected means the repository's source has no stored credential.
	ErrNotConnected = errors.New("repository source is not connected")
	// ErrRejected means the source refused the request permanently.
	ErrRejected = errors.New("repository source rejected the request")
	// ErrUnavailable means every connected source failed.
	ErrUnavailable = errors.New("repository sources are unavailable")
)

// Ref is a parsed repository ID.
type Ref struct {
	Source string
	Number int64
}

// ParseID parses an opaque repository ID. GitLab project IDs keep their
// historical decimal form ("123"), so stored history needs no migration;
// GitHub IDs are "github:<numeric repository ID>".
func ParseID(id string) (Ref, error) {
	source, digits := SourceGitLab, id
	if rest, ok := strings.CutPrefix(id, githubIDPrefix); ok {
		source, digits = SourceGitHub, rest
	}
	number, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || number <= 0 || strconv.FormatInt(number, 10) != digits {
		return Ref{}, ErrInvalidID
	}
	return Ref{Source: source, Number: number}, nil
}

func (r Ref) String() string {
	if r.Source == SourceGitHub {
		return githubIDPrefix + strconv.FormatInt(r.Number, 10)
	}
	return strconv.FormatInt(r.Number, 10)
}

// SourceOf returns the source of a repository ID; it is the sandbox capability
// the repository requires.
func SourceOf(id string) (string, error) {
	ref, err := ParseID(id)
	return ref.Source, err
}

// Repository is the V1 DTO. The clone URL and activity time stay server-side.
type Repository struct {
	ID                string    `json:"id"`
	Source            string    `json:"source"`
	Name              string    `json:"name"`
	PathWithNamespace string    `json:"path_with_namespace"`
	DefaultBranch     string    `json:"default_branch"`
	CloneURL          string    `json:"-"`
	LastActivity      time.Time `json:"-"`
}

// Page is one listing response.
type Page struct {
	Repositories      []Repository `json:"repositories"`
	NextPage          *int         `json:"next_page"`
	IncompleteSources []string     `json:"incomplete_sources"`
	// Outcomes are per-source results for logging only.
	Outcomes []SourceOutcome `json:"-"`
}

type Outcome string

const (
	OutcomeComplete     Outcome = "complete"
	OutcomeLimited      Outcome = "limited"
	OutcomeFailed       Outcome = "failed"
	OutcomeNotConnected Outcome = "not_connected"
)

type SourceOutcome struct {
	Source  string
	Outcome Outcome
	Err     error
}

// GitLabProjects and GitHubRepositories resolve one repository by ID; they are
// all that sandbox provisioning needs.
type GitLabProjects interface {
	Project(context.Context, string, int64) (gitlab.Project, error)
}

type GitHubRepositories interface {
	Repository(context.Context, string, int64) (github.Repository, error)
}

type GitLabAPI interface {
	GitLabProjects
	SearchProjects(context.Context, string, string, int, int) ([]gitlab.Project, *int, error)
}

type GitHubAPI interface {
	GitHubRepositories
	ListRepositories(context.Context, string, int) ([]github.Repository, bool, error)
}

// source is one listing adapter. collect returns the first `want` matches in
// the source's own order; done is false when it stopped at a limit first.
type source interface {
	name() string
	collect(ctx context.Context, ownerID, search string, want int, budget *requestBudget) (items []Repository, done bool, err error)
}

type Service struct {
	gitLab         GitLabProjects
	gitLabMetadata GitLabProjects
	gitHub         GitHubRepositories
	sources        []source
}

type gitLabProjectReader func(context.Context, string, int64) (gitlab.Project, error)

func (read gitLabProjectReader) Project(ctx context.Context, owner string, id int64) (gitlab.Project, error) {
	return read(ctx, owner, id)
}

// NewService accepts nil for a source that is not configured.
func NewService(gitLab GitLabAPI, gitHub GitHubAPI) *Service {
	service := &Service{}
	if gitLab != nil {
		service.gitLab = gitLab
		service.gitLabMetadata = gitLab
		if metadata, ok := gitLab.(interface {
			ProjectMetadata(context.Context, string, int64) (gitlab.Project, error)
		}); ok {
			service.gitLabMetadata = gitLabProjectReader(metadata.ProjectMetadata)
		}
		service.sources = append(service.sources, gitLabSource{api: gitLab})
	}
	if gitHub != nil {
		service.gitHub = gitHub
		service.sources = append(service.sources, gitHubSource{api: gitHub})
	}
	return service
}

type requestBudget struct{ remaining atomic.Int64 }

func newRequestBudget(limit int64) *requestBudget {
	budget := &requestBudget{}
	budget.remaining.Store(limit)
	return budget
}

func (b *requestBudget) take() bool { return b.remaining.Add(-1) >= 0 }

// List returns page `page` of the merged listing. Without a snapshot, each
// source supplies its first page×perPage+1 matches; they are merged stably by
// last activity (GitLab first on ties, each source keeping its own order) and
// the page is cut from the merge. The extra item proves next_page.
func (s *Service) List(ctx context.Context, ownerID, search string, page, perPage int) (Page, error) {
	if page < 1 || perPage < 1 || perPage > 100 || page > MaxResults/perPage || len(search) > 256 {
		return Page{}, ErrInvalidRequest
	}
	search = strings.TrimSpace(search)
	want := page*perPage + 1
	budgetCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	budget := newRequestBudget(maxRequests)
	type result struct {
		items []Repository
		done  bool
		err   error
	}
	results := make([]result, len(s.sources))
	var wait sync.WaitGroup
	for index, adapter := range s.sources {
		wait.Add(1)
		go func() {
			defer wait.Done()
			items, done, err := adapter.collect(budgetCtx, ownerID, search, want, budget)
			results[index] = result{items: items, done: done, err: err}
		}()
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	out := Page{Repositories: []Repository{}, IncompleteSources: []string{}}
	lists := make([][]Repository, 0, len(s.sources))
	connected, failed := 0, 0
	for index, adapter := range s.sources {
		outcome := SourceOutcome{Source: adapter.name(), Outcome: OutcomeComplete}
		result := results[index]
		switch {
		case errors.Is(result.err, credentials.ErrNotFound):
			outcome.Outcome = OutcomeNotConnected
		case result.err != nil && errors.Is(budgetCtx.Err(), context.DeadlineExceeded):
			// The shared time budget ended the read: a limit, not a failure.
			connected++
			outcome.Outcome = OutcomeLimited
			lists = append(lists, result.items)
		case result.err != nil:
			connected++
			failed++
			outcome.Outcome, outcome.Err = OutcomeFailed, result.err
		default:
			connected++
			if !result.done {
				outcome.Outcome = OutcomeLimited
			}
			lists = append(lists, result.items)
		}
		if outcome.Outcome == OutcomeLimited || outcome.Outcome == OutcomeFailed {
			out.IncompleteSources = append(out.IncompleteSources, outcome.Source)
		}
		out.Outcomes = append(out.Outcomes, outcome)
	}
	if connected > 0 && failed == connected {
		return out, ErrUnavailable
	}
	merged := merge(lists, want)
	start, end := (page-1)*perPage, page*perPage
	if start < len(merged) {
		out.Repositories = append(out.Repositories, merged[start:min(end, len(merged))]...)
	}
	if len(merged) > end && end+perPage <= MaxResults {
		next := page + 1
		out.NextPage = &next
	}
	return out, nil
}

// merge is a stable k-way merge of lists already in their sources' order:
// later activity first, the earlier list first on equal activity.
func merge(lists [][]Repository, limit int) []Repository {
	heads := make([]int, len(lists))
	merged := make([]Repository, 0, limit)
	for len(merged) < limit {
		best := -1
		for index, list := range lists {
			if heads[index] >= len(list) {
				continue
			}
			if best < 0 || list[heads[index]].LastActivity.After(lists[best][heads[best]].LastActivity) {
				best = index
			}
		}
		if best < 0 {
			break
		}
		merged = append(merged, lists[best][heads[best]])
		heads[best]++
	}
	return merged
}

// Get finds one repository through its source's adapter.
func (s *Service) Get(ctx context.Context, ownerID, id string) (Repository, error) {
	return Resolve(ctx, s.gitLab, s.gitHub, ownerID, id)
}

// GetMetadata is for display. Get reauthorizes access for selections and
// history even when recent display metadata is available.
func (s *Service) GetMetadata(ctx context.Context, ownerID, id string) (Repository, error) {
	return Resolve(ctx, s.gitLabMetadata, s.gitHub, ownerID, id)
}

// Resolve finds one repository by its opaque ID through the adapter of its
// source; a nil adapter is a source that is not configured. Errors are
// ErrInvalidID, ErrNotConnected, ErrNotFound (deleted, inaccessible or not
// cloneable), ErrRejected, or a transient source error.
func Resolve(ctx context.Context, gitLab GitLabProjects, gitHub GitHubRepositories, ownerID, id string) (Repository, error) {
	ref, err := ParseID(id)
	if err != nil {
		return Repository{}, err
	}
	var repository Repository
	switch {
	case ref.Source == SourceGitLab && gitLab != nil:
		repository, err = getGitLab(ctx, gitLab, ownerID, ref.Number)
	case ref.Source == SourceGitHub && gitHub != nil:
		repository, err = getGitHub(ctx, gitHub, ownerID, ref.Number)
	default:
		err = credentials.ErrNotFound
	}
	if errors.Is(err, credentials.ErrNotFound) {
		return Repository{}, fmt.Errorf("%w: %s", ErrNotConnected, ref.Source)
	}
	return repository, err
}

// SourceName is the user-facing name of a source.
func SourceName(source string) string {
	switch source {
	case SourceGitHub:
		return "GitHub"
	case SourceGitLab:
		return "GitLab"
	}
	return source
}

type gitLabSource struct{ api GitLabAPI }

func (gitLabSource) name() string { return SourceGitLab }

func (s gitLabSource) collect(ctx context.Context, ownerID, search string, want int, budget *requestBudget) ([]Repository, bool, error) {
	items := make([]Repository, 0, want)
	for page := 1; ; {
		if !budget.take() {
			return items, false, nil
		}
		projects, next, err := s.api.SearchProjects(ctx, ownerID, search, page, gitLabPageSize)
		if err != nil {
			return items, false, err
		}
		for _, project := range projects {
			items = append(items, fromGitLab(project))
			if len(items) >= want {
				return items, true, nil
			}
		}
		if next == nil {
			return items, true, nil
		}
		page = *next
	}
}

func getGitLab(ctx context.Context, api GitLabProjects, ownerID string, number int64) (Repository, error) {
	project, err := api.Project(ctx, ownerID, number)
	switch {
	case errors.Is(err, gitlab.ErrResourceNotFound) || errors.Is(err, gitlab.ErrProjectNotCloneable):
		return Repository{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	case errors.Is(err, gitlab.ErrAuthorizationRejected) || errors.Is(err, gitlab.ErrInvalidRequest):
		return Repository{}, fmt.Errorf("%w: %w", ErrRejected, err)
	case err != nil:
		return Repository{}, err
	}
	if project.ID != number {
		return Repository{}, errors.New("GitLab returned a different project")
	}
	return fromGitLab(project), nil
}

func fromGitLab(project gitlab.Project) Repository {
	repository := Repository{ID: strconv.FormatInt(project.ID, 10), Source: SourceGitLab, Name: project.Name, PathWithNamespace: project.PathWithNamespace, DefaultBranch: project.DefaultBranch, CloneURL: project.HTTPURLToRepo}
	if project.LastActivityAt != nil {
		repository.LastActivity = project.LastActivityAt.UTC()
	}
	return repository
}

type gitHubSource struct{ api GitHubAPI }

func (gitHubSource) name() string { return SourceGitHub }

// collect reads at most the MaxResults most recently pushed repositories and
// filters them itself: GitHub cannot search inside the accessible set, and
// /search/repositories covers a different set. The filter is a
// case-insensitive substring of owner/name.
func (s gitHubSource) collect(ctx context.Context, ownerID, search string, want int, budget *requestBudget) ([]Repository, bool, error) {
	needle := strings.ToLower(search)
	items := make([]Repository, 0, min(want, 128))
	for page := 1; page <= MaxResults/github.ListPageSize; page++ {
		if !budget.take() {
			return items, false, nil
		}
		batch, hasNext, err := s.api.ListRepositories(ctx, ownerID, page)
		if err != nil {
			return items, false, err
		}
		for _, repository := range batch {
			if !repository.Cloneable() || !strings.Contains(strings.ToLower(repository.FullName), needle) {
				continue
			}
			items = append(items, fromGitHub(repository))
			if len(items) >= want {
				return items, true, nil
			}
		}
		if !hasNext || len(batch) == 0 {
			return items, true, nil
		}
	}
	// More repositories exist beyond the product limit.
	return items, false, nil
}

func getGitHub(ctx context.Context, api GitHubRepositories, ownerID string, number int64) (Repository, error) {
	repository, err := api.Repository(ctx, ownerID, number)
	switch {
	case errors.Is(err, github.ErrResourceNotFound) || errors.Is(err, github.ErrRepositoryNotCloneable):
		return Repository{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	case errors.Is(err, github.ErrAuthorizationRejected):
		return Repository{}, fmt.Errorf("%w: %w", ErrRejected, err)
	case err != nil:
		return Repository{}, err
	}
	if repository.ID != number || !repository.Cloneable() {
		return Repository{}, ErrNotFound
	}
	return fromGitHub(repository), nil
}

func fromGitHub(repository github.Repository) Repository {
	result := Repository{ID: Ref{Source: SourceGitHub, Number: repository.ID}.String(), Source: SourceGitHub, Name: repository.Name, PathWithNamespace: repository.FullName, DefaultBranch: repository.DefaultBranch, CloneURL: repository.CloneURL}
	if repository.PushedAt != nil {
		result.LastActivity = repository.PushedAt.UTC()
	}
	return result
}
