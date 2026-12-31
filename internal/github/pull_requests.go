package github

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

var (
	projectName   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9_.-]+$`)
	pullPath      = regexp.MustCompile(`^/([^/]+/[^/]+)/pull/([1-9][0-9]*)(?:/.*)?$`)
	errIncomplete = errors.New("incomplete GitHub pull request data")
)

func validProject(project string) bool {
	return projectName.MatchString(project) && !strings.HasSuffix(project, "/.") && !strings.HasSuffix(project, "/..")
}

func (c *Client) ParseMergeRequestURL(link string) (mr.MergeRequestRef, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, Host) || u.User != nil {
		return mr.MergeRequestRef{}, mr.ErrNotMergeRequest
	}
	m := pullPath.FindStringSubmatch(u.EscapedPath())
	if m == nil || !validProject(m[1]) {
		return mr.MergeRequestRef{}, mr.ErrNotMergeRequest
	}
	n, err := strconv.ParseInt(m[2], 10, 32)
	if err != nil {
		return mr.MergeRequestRef{}, mr.ErrNotMergeRequest
	}
	return mr.MergeRequestRef{Project: strings.ToLower(m[1]), IID: int(n)}, nil
}

// GitHub exposes the viewer's permission on each repository in the same
// query as the pull request. A token-wide scope check cannot establish it.
func (c *Client) CanDecide(context.Context, string) (bool, error) { return true, nil }

type repository struct {
	ID, ViewerPermission                                       string
	MergeCommitAllowed, SquashMergeAllowed, RebaseMergeAllowed bool
	DefaultBranchRef                                           *struct{ Name string }
	PullRequest                                                *pullRequest
	Object                                                     *commit
}

func (r repository) method() string {
	switch {
	case r.MergeCommitAllowed:
		return "merge"
	case r.SquashMergeAllowed:
		return "squash"
	case r.RebaseMergeAllowed:
		return "rebase"
	}
	return ""
}

// canDeleteBranch: GitHub has no permission to ask for. The branch of a fork
// and the default branch stay, also while the default branch is unknown.
func (r repository) canDeleteBranch() bool {
	p, base := r.PullRequest, r.DefaultBranchRef
	return !*p.IsCrossRepository && p.HeadRefName != "" && base != nil && base.Name != "" && p.HeadRefName != base.Name
}

type pullRequest struct {
	State, Title, URL, MergeStateStatus  string
	HeadRefOID, HeadRefName, BaseRefName string
	IsDraft                              bool
	IsCrossRepository                    *bool
	ChangedFiles, Additions, Deletions   int
	MergeCommit                          struct{ OID string }
	Commits                              struct{ Nodes []struct{ Commit commit } }
}

func (r repository) request() (*mr.MergeRequest, error) {
	p := r.PullRequest
	if p == nil || r.ID == "" || p.IsCrossRepository == nil || len(p.Commits.Nodes) != 1 || p.HeadRefOID == "" || p.Commits.Nodes[0].Commit.OID != p.HeadRefOID {
		return nil, errIncomplete
	}
	result := &mr.MergeRequest{
		RepositoryID: r.ID, IsCrossRepository: *p.IsCrossRepository, CanDeleteBranch: r.canDeleteBranch(),
		Title: p.Title, URL: p.URL, Draft: p.IsDraft, SourceBranch: p.HeadRefName, TargetBranch: p.BaseRefName,
		SHA: p.HeadRefOID, MergeSHA: p.MergeCommit.OID, Files: p.ChangedFiles, Additions: p.Additions, Deletions: p.Deletions,
		MergeMethod: r.method(), MergeStatus: strings.ToLower(p.MergeStateStatus),
		CanMerge: r.ViewerPermission == "WRITE" || r.ViewerPermission == "MAINTAIN" || r.ViewerPermission == "ADMIN",
	}
	if result.MergeStatus == "unknown" {
		result.MergeStatus = "checking"
	}
	switch p.State {
	case "OPEN":
		result.State = mr.MergeRequestOpened
	case "CLOSED":
		result.State = mr.MergeRequestClosed
	case "MERGED":
		if result.MergeSHA == "" {
			return nil, errIncomplete
		}
		result.State = mr.MergeRequestMerged
	default:
		return nil, errIncomplete
	}
	pipeline, _, _, err := p.Commits.Nodes[0].Commit.checks(p.URL + "/checks")
	if err != nil {
		return nil, err
	}
	result.Pipeline = pipeline
	return result, nil
}

func (r repository) commitChecks(q mr.MergeRequestQuery) (*mr.Pipeline, []mr.PipelineJob, bool, error) {
	if r.Object == nil || r.Object.OID != q.MergeSHA {
		return nil, nil, false, errIncomplete
	}
	link := fmt.Sprintf("https://github.com/%s/commit/%s/checks", q.Project, q.MergeSHA)
	return r.Object.checks(link)
}

// ReadMergeRequests preserves request order, including inaccessible PRs.
// An incomplete alias cannot invalidate a complete observation of a sibling.
func (c *Client) ReadMergeRequests(ctx context.Context, ownerID string, queries []mr.MergeRequestQuery) ([]mr.MergeRequestAnswer, error) {
	answers := make([]mr.MergeRequestAnswer, len(queries))
	if len(queries) == 0 {
		return answers, nil
	}
	response, err := c.read(ctx, ownerID, queries)
	if errors.Is(err, ErrRateLimited) {
		return nil, c.graphPause.limited()
	}
	if err != nil {
		return nil, err
	}
	for i, q := range queries {
		repo, err := response.repository(alias(i))
		switch {
		case errors.Is(err, ErrResourceNotFound):
			continue
		case err != nil:
			answers[i].Err = err
		case q.MergeSHA != "":
			answers[i].Pipeline, _, _, answers[i].Err = repo.commitChecks(q)
		default:
			answers[i].MergeRequest, answers[i].Err = repo.request()
		}
	}
	return answers, nil
}

// The card's ID changes on reruns. Read the current checks of its commit.
func (c *Client) ReadPipelineJobs(ctx context.Context, ownerID string, ref mr.MergeRequestRef, sha string, _ int64) ([]mr.PipelineJob, bool, error) {
	if sha == "" {
		return nil, false, mr.ErrInvalidRequest
	}
	q := mr.MergeRequestQuery{MergeRequestRef: ref, MergeSHA: sha}
	response, err := c.read(ctx, ownerID, []mr.MergeRequestQuery{q})
	if err != nil {
		return nil, false, err
	}
	repo, err := response.repository(alias(0))
	if err != nil {
		return nil, false, err
	}
	_, jobs, more, err := repo.commitChecks(q)
	return jobs, more, err
}
