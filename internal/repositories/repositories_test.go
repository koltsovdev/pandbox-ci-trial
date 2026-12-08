package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
)

var base = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

type fakeGitLab struct {
	projects     []gitlab.Project
	err          error
	notConnected bool
	calls        atomic.Int32
}

func (f *fakeGitLab) SearchProjects(_ context.Context, _ string, search string, page, perPage int) ([]gitlab.Project, *int, error) {
	f.calls.Add(1)
	if f.notConnected {
		return nil, nil, fmt.Errorf("load GitLab authorization: %w", credentials.ErrNotFound)
	}
	if f.err != nil {
		return nil, nil, f.err
	}
	matches := []gitlab.Project{}
	for _, project := range f.projects {
		if strings.Contains(project.PathWithNamespace, search) {
			matches = append(matches, project)
		}
	}
	start := (page - 1) * perPage
	if start >= len(matches) {
		return nil, nil, nil
	}
	end := min(start+perPage, len(matches))
	var next *int
	if end < len(matches) {
		value := page + 1
		next = &value
	}
	// The real client drops projects without a cloneable default branch.
	cloneable := []gitlab.Project{}
	for _, project := range matches[start:end] {
		if project.DefaultBranch != "" {
			cloneable = append(cloneable, project)
		}
	}
	return cloneable, next, nil
}

func (f *fakeGitLab) Project(_ context.Context, _ string, id int64) (gitlab.Project, error) {
	if f.notConnected {
		return gitlab.Project{}, fmt.Errorf("load GitLab authorization: %w", credentials.ErrNotFound)
	}
	for _, project := range f.projects {
		if project.ID == id {
			return project, nil
		}
	}
	return gitlab.Project{}, gitlab.ErrResourceNotFound
}

type fakeGitHub struct {
	repositories []github.Repository
	err          error
	notConnected bool
	calls        atomic.Int32
}

func (f *fakeGitHub) ListRepositories(_ context.Context, _ string, page int) ([]github.Repository, bool, error) {
	f.calls.Add(1)
	if f.notConnected {
		return nil, false, fmt.Errorf("load GitHub authorization: %w", credentials.ErrNotFound)
	}
	if f.err != nil {
		return nil, false, f.err
	}
	start := (page - 1) * github.ListPageSize
	if start >= len(f.repositories) {
		return nil, false, nil
	}
	end := min(start+github.ListPageSize, len(f.repositories))
	return f.repositories[start:end], end < len(f.repositories), nil
}

func (f *fakeGitHub) Repository(_ context.Context, _ string, id int64) (github.Repository, error) {
	if f.notConnected {
		return github.Repository{}, fmt.Errorf("load GitHub authorization: %w", credentials.ErrNotFound)
	}
	for _, repository := range f.repositories {
		if repository.ID == id {
			return repository, nil
		}
	}
	return github.Repository{}, github.ErrResourceNotFound
}

func at(minutes int) *time.Time {
	value := base.Add(time.Duration(minutes) * time.Minute)
	return &value
}

func gitLabProjects(count int, activity func(int) int) []gitlab.Project {
	projects := make([]gitlab.Project, 0, count)
	for i := 0; i < count; i++ {
		projects = append(projects, gitlab.Project{ID: int64(i + 1), Name: fmt.Sprintf("p%d", i+1), PathWithNamespace: fmt.Sprintf("group/p%d", i+1), DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/p.git", LastActivityAt: at(activity(i))})
	}
	return projects
}

func gitHubRepositories(count int, activity func(int) int) []github.Repository {
	repositories := make([]github.Repository, 0, count)
	for i := 0; i < count; i++ {
		repositories = append(repositories, github.Repository{ID: int64(i + 1), Name: fmt.Sprintf("r%d", i+1), FullName: fmt.Sprintf("octo/r%d", i+1), DefaultBranch: "main", CloneURL: "https://github.com/octo/r.git", PushedAt: at(activity(i))})
	}
	return repositories
}

func TestParseID(t *testing.T) {
	for id, want := range map[string]Ref{"123": {Source: SourceGitLab, Number: 123}, "github:456": {Source: SourceGitHub, Number: 456}} {
		got, err := ParseID(id)
		if err != nil || got != want || got.String() != id {
			t.Fatalf("ParseID(%q) = %+v, %v", id, got, err)
		}
	}
	for _, id := range []string{"", "0", "-1", "012", " 1", "1 ", "group/project", "github:", "github:0", "github:012", "github:12a", "gitlab:1", "GitHub:1", "github:github:1", "99999999999999999999"} {
		if _, err := ParseID(id); !errors.Is(err, ErrInvalidID) {
			t.Fatalf("ParseID(%q) err = %v", id, err)
		}
	}
	if source, err := SourceOf("github:9"); err != nil || source != SourceGitHub {
		t.Fatalf("SourceOf = %q, %v", source, err)
	}
}

func TestListPagesMergeTwoSourcesWithoutGapsOrRepeats(t *testing.T) {
	// Interleaved activity, plus equal times across and within sources.
	gl := &fakeGitLab{projects: gitLabProjects(23, func(i int) int { return 1000 - 2*i })}
	gh := &fakeGitHub{repositories: gitHubRepositories(17, func(i int) int { return 1000 - 3*(i/2)*2 })}
	service := NewService(gl, gh)
	seen := map[string]bool{}
	var order []Repository
	for page := 1; ; page++ {
		result, err := service.List(context.Background(), "owner", "", page, 7)
		if err != nil || len(result.IncompleteSources) != 0 {
			t.Fatalf("page %d: %+v %v", page, result, err)
		}
		for _, repository := range result.Repositories {
			if seen[repository.ID] {
				t.Fatalf("page %d repeats %s", page, repository.ID)
			}
			seen[repository.ID] = true
			order = append(order, repository)
		}
		if result.NextPage == nil {
			if len(result.Repositories) == 0 {
				t.Fatalf("page %d is empty but was offered", page)
			}
			break
		}
		if *result.NextPage != page+1 {
			t.Fatalf("next_page = %d", *result.NextPage)
		}
	}
	if len(order) != 40 {
		t.Fatalf("listed %d repositories, want 40", len(order))
	}
	for i := 1; i < len(order); i++ {
		previous, current := order[i-1], order[i]
		if current.LastActivity.After(previous.LastActivity) {
			t.Fatalf("not ordered by activity at %d: %+v then %+v", i, previous, current)
		}
		// On equal activity GitLab precedes GitHub.
		if current.LastActivity.Equal(previous.LastActivity) && previous.Source == SourceGitHub && current.Source == SourceGitLab {
			t.Fatalf("GitHub before GitLab on a tie at %d", i)
		}
	}
	// Equal numeric IDs in both sources are different repositories.
	if !seen["1"] || !seen["github:1"] {
		t.Fatal("same numeric ID in both sources collided")
	}
}

func TestListKeepsEachSourceOrderOnEqualActivity(t *testing.T) {
	// GitHub returns equal push times in its own order; the merge keeps it.
	gh := &fakeGitHub{repositories: gitHubRepositories(5, func(int) int { return 10 })}
	gh.repositories[0].FullName, gh.repositories[4].FullName = "octo/zzz", "octo/aaa"
	result, err := NewService(nil, gh).List(context.Background(), "owner", "", 1, 5)
	if err != nil || len(result.Repositories) != 5 || result.Repositories[0].PathWithNamespace != "octo/zzz" || result.Repositories[4].PathWithNamespace != "octo/aaa" {
		t.Fatalf("result = %+v %v", result, err)
	}
}

func TestNextPageNeedsARealNextItemAndStopsAtTheLimit(t *testing.T) {
	exact := NewService(&fakeGitLab{projects: gitLabProjects(20, func(i int) int { return -i })}, nil)
	result, err := exact.List(context.Background(), "owner", "", 2, 10)
	if err != nil || len(result.Repositories) != 10 || result.NextPage != nil {
		t.Fatalf("exactly full last page: %+v %v", result, err)
	}
	result, err = exact.List(context.Background(), "owner", "", 1, 10)
	if err != nil || result.NextPage == nil || *result.NextPage != 2 {
		t.Fatalf("first page: %+v %v", result, err)
	}
	many := NewService(&fakeGitLab{projects: gitLabProjects(1200, func(i int) int { return -i })}, nil)
	result, err = many.List(context.Background(), "owner", "", 50, 20)
	if err != nil || len(result.Repositories) != 20 || result.NextPage != nil || result.Repositories[19].ID != "1000" {
		t.Fatalf("page at the limit: next=%v len=%d err=%v", result.NextPage, len(result.Repositories), err)
	}
	result, err = many.List(context.Background(), "owner", "", 49, 20)
	if err != nil || result.NextPage == nil || *result.NextPage != 50 {
		t.Fatalf("page before the limit: %+v %v", result.NextPage, err)
	}
	for _, request := range [][2]int{{51, 20}, {0, 20}, {1, 0}, {1, 101}, {11, 100}} {
		if _, err := many.List(context.Background(), "owner", "", request[0], request[1]); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("page %v err = %v", request, err)
		}
	}
}

func TestListWithNoConnectedSourceIsEmpty(t *testing.T) {
	gl := &fakeGitLab{notConnected: true}
	gh := &fakeGitHub{notConnected: true}
	for _, service := range []*Service{NewService(gl, gh), NewService(nil, nil)} {
		result, err := service.List(context.Background(), "owner", "", 1, 20)
		if err != nil || result.Repositories == nil || len(result.Repositories) != 0 || result.NextPage != nil || result.IncompleteSources == nil || len(result.IncompleteSources) != 0 {
			t.Fatalf("result = %+v %v", result, err)
		}
	}
}

func TestListReportsAFailingSourceAndServesTheOther(t *testing.T) {
	gl := &fakeGitLab{projects: gitLabProjects(3, func(i int) int { return -i })}
	gh := &fakeGitHub{err: errors.New("GitHub returned status 502")}
	result, err := NewService(gl, gh).List(context.Background(), "owner", "", 1, 20)
	if err != nil || len(result.Repositories) != 3 || strings.Join(result.IncompleteSources, ",") != "github" {
		t.Fatalf("result = %+v %v", result, err)
	}
	if outcome := result.Outcomes[1]; outcome.Outcome != OutcomeFailed || outcome.Err == nil {
		t.Fatalf("outcome = %+v", outcome)
	}
	gl.err = errors.New("GitLab returned status 500")
	if _, err := NewService(gl, gh).List(context.Background(), "owner", "", 1, 20); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("all failed err = %v", err)
	}
	// A disconnected source is skipped silently; the other failing is all.
	if _, err := NewService(gl, &fakeGitHub{notConnected: true}).List(context.Background(), "owner", "", 1, 20); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("only connected failed err = %v", err)
	}
}

func TestSourceReturningBetweenPagesShiftsButDoesNotFail(t *testing.T) {
	gl := &fakeGitLab{projects: gitLabProjects(15, func(i int) int { return -2 * i })}
	gh := &fakeGitHub{repositories: gitHubRepositories(15, func(i int) int { return -2*i - 1 }), err: errors.New("unavailable")}
	service := NewService(gl, gh)
	first, err := service.List(context.Background(), "owner", "", 1, 10)
	if err != nil || len(first.Repositories) != 10 || first.IncompleteSources[0] != "github" {
		t.Fatalf("first = %+v %v", first, err)
	}
	gh.err = nil
	second, err := service.List(context.Background(), "owner", "", 2, 10)
	if err != nil || len(second.Repositories) != 10 || len(second.IncompleteSources) != 0 || second.NextPage == nil {
		t.Fatalf("second = %+v %v", second, err)
	}
}

func TestGitHubFilterIsACaseInsensitiveSubstringWithinTheLimit(t *testing.T) {
	repositories := gitHubRepositories(1500, func(i int) int { return -i })
	repositories[3].FullName = "Octo/Needle-App"
	repositories[1200].FullName = "octo/needle-beyond"
	repositories[5].FullName, repositories[5].DefaultBranch = "octo/needle-empty", ""
	gh := &fakeGitHub{repositories: repositories}
	result, err := NewService(nil, gh).List(context.Background(), "owner", "  NEEDLE ", 1, 20)
	if err != nil || len(result.Repositories) != 1 || result.Repositories[0].PathWithNamespace != "Octo/Needle-App" || result.Repositories[0].ID != "github:4" || result.Repositories[0].Source != SourceGitHub {
		t.Fatalf("result = %+v %v", result, err)
	}
	// The read stopped at the 1000 most recently pushed repositories.
	if calls := gh.calls.Load(); calls != 10 || strings.Join(result.IncompleteSources, ",") != "github" || result.Outcomes[0].Outcome != OutcomeLimited {
		t.Fatalf("calls=%d incomplete=%v outcomes=%+v", calls, result.IncompleteSources, result.Outcomes)
	}
	// Without search, a full first page needs one request and is complete.
	gh.calls.Store(0)
	result, err = NewService(nil, gh).List(context.Background(), "owner", "", 1, 20)
	if err != nil || len(result.Repositories) != 20 || gh.calls.Load() != 1 || len(result.IncompleteSources) != 0 {
		t.Fatalf("unfiltered = %d calls=%d %v %v", len(result.Repositories), gh.calls.Load(), result.IncompleteSources, err)
	}
}

func TestOneResponseSharesARequestBudgetAcrossSources(t *testing.T) {
	// Mostly uncloneable GitLab projects force many upstream pages.
	projects := gitLabProjects(5000, func(i int) int { return -i })
	for i := range projects {
		if i%500 != 0 {
			projects[i].DefaultBranch = ""
		}
	}
	gl := &fakeGitLab{projects: projects}
	gh := &fakeGitHub{repositories: gitHubRepositories(3, func(i int) int { return -i })}
	result, err := NewService(gl, gh).List(context.Background(), "owner", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if total := gl.calls.Load() + gh.calls.Load(); total > maxRequests {
		t.Fatalf("%d upstream requests exceed the shared budget %d", total, maxRequests)
	}
	if strings.Join(result.IncompleteSources, ",") != "gitlab" || result.Outcomes[0].Outcome != OutcomeLimited || len(result.Repositories) == 0 {
		t.Fatalf("result = %+v", result)
	}
}

func TestGetRoutesByIDToTheRepositorySource(t *testing.T) {
	gl := &fakeGitLab{projects: gitLabProjects(2, func(int) int { return 0 })}
	gh := &fakeGitHub{repositories: gitHubRepositories(2, func(int) int { return 0 })}
	service := NewService(gl, gh)
	if repository, err := service.Get(context.Background(), "owner", "2"); err != nil || repository.Source != SourceGitLab || repository.PathWithNamespace != "group/p2" || repository.CloneURL == "" {
		t.Fatalf("GitLab = %+v %v", repository, err)
	}
	if repository, err := service.Get(context.Background(), "owner", "github:2"); err != nil || repository.Source != SourceGitHub || repository.PathWithNamespace != "octo/r2" || repository.ID != "github:2" {
		t.Fatalf("GitHub = %+v %v", repository, err)
	}
	if _, err := service.Get(context.Background(), "owner", "github:9"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	if _, err := service.Get(context.Background(), "owner", "garbage"); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("garbage err = %v", err)
	}
	gh.notConnected = true
	if _, err := service.Get(context.Background(), "owner", "github:2"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("disconnected err = %v", err)
	}
	if _, err := NewService(gl, nil).Get(context.Background(), "owner", "github:2"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("unconfigured err = %v", err)
	}
}

func TestDTONeverCarriesTheCloneURL(t *testing.T) {
	gl := &fakeGitLab{projects: gitLabProjects(1, func(int) int { return 0 })}
	result, err := NewService(gl, nil).List(context.Background(), "owner", "", 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(mustJSON(t, result))
	if strings.Contains(encoded, "gitlab.example") || strings.Contains(encoded, "http_url_to_repo") || !strings.Contains(encoded, `"source":"gitlab"`) || !strings.Contains(encoded, `"id":"1"`) {
		t.Fatalf("encoded = %s", encoded)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
