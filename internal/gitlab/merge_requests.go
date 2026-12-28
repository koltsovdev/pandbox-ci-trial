package gitlab

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrOtherGitLab: the link leads to another server than the connected one.
	ErrOtherGitLab = errors.New("the link leads to another GitLab")
	// ErrNotMergeRequest: the link does not name a merge request.
	ErrNotMergeRequest = errors.New("the link does not name a merge request")

	errQueryRefused = errors.New("GitLab answered the query with errors")
)

// GitLab limits the complexity of a query: six merge requests reach it.
const mergeRequestsPerQuery = 5

const (
	pipelineFields = `id path status duration finishedAt stages { nodes { name status } }
    jobs(statuses: [FAILED], retried: false, first: 10) { nodes { name allowFailure } }`
	mergeRequestFields = `state title webUrl draft detailedMergeStatus sourceBranch targetBranch diffHeadSha mergeCommitSha
    userPermissions { canMerge } diffStatsSummary { fileCount additions deletions } headPipeline { ` + pipelineFields + ` }`
)

// The states of a merge request. A locked one is being merged.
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

// MergeRequestRef names a merge request of the connected GitLab.
type MergeRequestRef struct {
	Project string // its full path
	IID     int
}

// MergeRequest is a merge request as GitLab shows it now.
type MergeRequest struct {
	Title, URL, SourceBranch, TargetBranch string
	State                                  string
	Draft                                  bool
	// MergeStatus is GitLab's reason why it can or cannot be merged now,
	// such as mergeable, conflict or not_approved.
	MergeStatus string
	// SHA is the head of its changes, MergeSHA the merge commit: empty
	// before the merge, and after one that made no commit.
	SHA, MergeSHA               string
	CanMerge                    bool // the project allows it to the token's user
	Files, Additions, Deletions int
	// Pipeline is that of SHA, nil when there is none.
	Pipeline *Pipeline
}

// Pipeline is a pipeline as GitLab shows it now.
type Pipeline struct {
	ID         int64
	URL        string
	Status     string // as in the REST API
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

// MergeRequestAnswer has what its query asked for, nil when GitLab has none
// or does not show it to the token's user.
type MergeRequestAnswer struct {
	MergeRequest *MergeRequest
	Pipeline     *Pipeline
}

var mergeRequestPath = regexp.MustCompile(`^/([^/-][^/]*(?:/[^/-][^/]*)+)(?:/-)?/merge_requests/([1-9][0-9]{0,8})(?:/.*)?$`)

// ParseMergeRequestURL reads the link of a merge request page.
func (c *Client) ParseMergeRequestURL(link string) (MergeRequestRef, error) {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return MergeRequestRef{}, ErrNotMergeRequest
	}
	if !strings.EqualFold(parsed.Host, c.baseURL.Host) {
		return MergeRequestRef{}, ErrOtherGitLab
	}
	match := mergeRequestPath.FindStringSubmatch(parsed.Path)
	if match == nil {
		return MergeRequestRef{}, ErrNotMergeRequest
	}
	iid, err := strconv.Atoi(match[2])
	return MergeRequestRef{Project: match[1], IID: iid}, err
}

// ReadMergeRequests answers the queries in their order. An error says nothing
// about any of them.
func (c *Client) ReadMergeRequests(ctx context.Context, ownerID string, queries []MergeRequestQuery) ([]MergeRequestAnswer, error) {
	answers := make([]MergeRequestAnswer, 0, len(queries))
	for batch := range slices.Chunk(queries, mergeRequestsPerQuery) {
		var projects map[string]*projectNode
		if err := c.graphQL(ctx, ownerID, "merge_requests", mergeRequestsQuery(batch), &projects); err != nil {
			return nil, err
		}
		if len(projects) != len(batch) {
			return nil, errQueryRefused
		}
		for index := range batch {
			answers = append(answers, c.answer(projects[alias(index)]))
		}
	}
	return answers, nil
}

type graphQuery struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

// graphQL fails on any error in the answer: GitLab puts errors beside partial
// data, where a missing part proves nothing.
func (c *Client) graphQL(ctx context.Context, ownerID, operation string, query graphQuery, data any) error {
	info := repositoryRequest{operation: operation}
	token, err := c.repositoryToken(ctx, ownerID, info)
	if err != nil {
		return err
	}
	response := struct {
		Data   any        `json:"data"`
		Errors []struct{} `json:"errors"`
	}{Data: data}
	if _, err := c.callRepository(ctx, token, apiCall{method: http.MethodPost, path: "/api/graphql", body: query}, &response, info); err != nil {
		return err
	}
	if len(response.Errors) != 0 {
		return errQueryRefused
	}
	return nil
}

func alias(index int) string { return "q" + strconv.Itoa(index) }

// mergeRequestsQuery asks for a batch at once. Values travel as variables,
// never inside the text.
func mergeRequestsQuery(batch []MergeRequestQuery) graphQuery {
	var parameters, parts []string
	variables := map[string]any{}
	variable := func(name, kind, value string) string {
		parameters = append(parameters, "$"+name+": "+kind)
		variables[name] = value
		return "$" + name
	}
	for index, query := range batch {
		name := alias(index)
		var fields string
		if query.MergeSHA == "" {
			fields = "mergeRequest(iid: " + variable(name+"iid", "String!", strconv.Itoa(query.IID)) + ") { " + mergeRequestFields + " }"
		} else {
			fields = fmt.Sprintf(`pipelines(sha: %s, ref: %s, source: "push", first: 1) { nodes { %s } }`,
				variable(name+"sha", "String!", query.MergeSHA), variable(name+"ref", "String!", query.Branch), pipelineFields)
		}
		parts = append(parts, name+": project(fullPath: "+variable(name+"path", "ID!", query.Project)+") { "+fields+" }")
	}
	return graphQuery{Query: "query(" + strings.Join(parameters, ", ") + ") {\n" + strings.Join(parts, "\n") + "\n}", Variables: variables}
}

// projectNode is one part of the answer, nil without the project or access.
type projectNode struct {
	MergeRequest *struct {
		State           string `json:"state"`
		Title           string `json:"title"`
		WebURL          string `json:"webUrl"`
		Draft           bool   `json:"draft"`
		MergeStatus     string `json:"detailedMergeStatus"`
		SourceBranch    string `json:"sourceBranch"`
		TargetBranch    string `json:"targetBranch"`
		DiffHeadSHA     string `json:"diffHeadSha"`
		MergeCommitSHA  string `json:"mergeCommitSha"`
		UserPermissions struct {
			CanMerge bool `json:"canMerge"`
		} `json:"userPermissions"`
		DiffStats struct {
			Files     int `json:"fileCount"`
			Additions int `json:"additions"`
			Deletions int `json:"deletions"`
		} `json:"diffStatsSummary"`
		HeadPipeline *pipelineNode `json:"headPipeline"`
	} `json:"mergeRequest"`
	Pipelines nodes[*pipelineNode] `json:"pipelines"`
}

type nodes[T any] struct {
	Nodes []T `json:"nodes"`
}

type pipelineNode struct {
	ID         string               `json:"id"`
	Path       string               `json:"path"`
	Status     string               `json:"status"`
	Duration   int                  `json:"duration"`
	FinishedAt *time.Time           `json:"finishedAt"`
	Stages     nodes[PipelineStage] `json:"stages"`
	Jobs       nodes[struct {
		Name         string `json:"name"`
		AllowFailure bool   `json:"allowFailure"`
	}] `json:"jobs"`
}

func (c *Client) answer(project *projectNode) MergeRequestAnswer {
	var answer MergeRequestAnswer
	if project == nil {
		return answer
	}
	if len(project.Pipelines.Nodes) != 0 {
		answer.Pipeline = c.pipeline(project.Pipelines.Nodes[0])
	}
	if node := project.MergeRequest; node != nil {
		answer.MergeRequest = &MergeRequest{
			Title: node.Title, URL: node.WebURL, SourceBranch: node.SourceBranch, TargetBranch: node.TargetBranch,
			State: node.State, Draft: node.Draft, MergeStatus: strings.ToLower(node.MergeStatus), SHA: node.DiffHeadSHA, MergeSHA: node.MergeCommitSHA,
			CanMerge: node.UserPermissions.CanMerge,
			Files:    node.DiffStats.Files, Additions: node.DiffStats.Additions, Deletions: node.DiffStats.Deletions,
			Pipeline: c.pipeline(node.HeadPipeline),
		}
	}
	return answer
}

func (c *Client) pipeline(node *pipelineNode) *Pipeline {
	if node == nil {
		return nil
	}
	// The ID is global, such as gid://gitlab/Ci::Pipeline/42.
	id, _ := strconv.ParseInt(path.Base(node.ID), 10, 64)
	pipeline := &Pipeline{ID: id, URL: c.page(node.Path), Status: strings.ToLower(node.Status),
		Duration: time.Duration(node.Duration) * time.Second, FinishedAt: node.FinishedAt, Stages: node.Stages.Nodes}
	for _, job := range node.Jobs.Nodes {
		if job.AllowFailure {
			pipeline.OptionalFailedJobs = append(pipeline.OptionalFailedJobs, job.Name)
		} else {
			pipeline.FailedJobs = append(pipeline.FailedJobs, job.Name)
		}
	}
	return pipeline
}

func (c *Client) page(path string) string {
	return c.baseURL.ResolveReference(&url.URL{Path: path}).String()
}

// PipelineJob is the last run of a job.
type PipelineJob struct {
	Name, Stage, Status, URL string
	Optional                 bool // its failure does not fail the pipeline
	Duration                 time.Duration
	Runs                     int
	CodeQuality              *CodeQuality // of a failed job, nil without a report
}

// pipelineJobLimit is the size of one page: a larger pipeline is cut.
const pipelineJobLimit = 100

const pipelineJobsQuery = `query($path: ID!, $id: CiPipelineID!, $first: Int!) {
  project(fullPath: $path) { pipeline(id: $id) {
    sha stages { nodes { name } }
    jobs(first: $first) { pageInfo { hasNextPage } nodes {
      id name status duration allowFailure retried webPath stage { name } artifacts { nodes { fileType } } } }
  } }
}`

// ReadPipelineJobs reads the jobs of a pipeline in the order of its stages,
// each stage by name, with the Code Quality reports of the failed ones.
// more: the pipeline has jobs beyond these.
func (c *Client) ReadPipelineJobs(ctx context.Context, ownerID, project string, id int64) (jobs []PipelineJob, more bool, err error) {
	var data struct {
		Project *struct {
			Pipeline *struct {
				SHA    string               `json:"sha"`
				Stages nodes[PipelineStage] `json:"stages"`
				Jobs   struct {
					PageInfo struct {
						HasNextPage bool `json:"hasNextPage"`
					} `json:"pageInfo"`
					nodes[struct {
						ID           string        `json:"id"`
						Name         string        `json:"name"`
						Status       string        `json:"status"`
						Duration     int           `json:"duration"`
						AllowFailure bool          `json:"allowFailure"`
						Retried      bool          `json:"retried"`
						WebPath      string        `json:"webPath"`
						Stage        PipelineStage `json:"stage"`
						Artifacts    nodes[struct {
							FileType string `json:"fileType"`
						}] `json:"artifacts"`
					}]
				} `json:"jobs"`
			} `json:"pipeline"`
		} `json:"project"`
	}
	err = c.graphQL(ctx, ownerID, "pipeline_jobs", graphQuery{Query: pipelineJobsQuery, Variables: map[string]any{
		"path": project, "id": fmt.Sprintf("gid://gitlab/Ci::Pipeline/%d", id), "first": pipelineJobLimit}}, &data)
	if err != nil {
		return nil, false, err
	}
	if data.Project == nil || data.Project.Pipeline == nil {
		return nil, false, ErrResourceNotFound
	}
	pipeline := data.Project.Pipeline
	runs, reports := map[string]int{}, map[string]*CodeQuality{}
	for _, node := range pipeline.Jobs.Nodes {
		runs[node.Name]++
		if !node.Retried {
			job := PipelineJob{Name: node.Name, Stage: node.Stage.Name, Status: strings.ToLower(node.Status), URL: c.page(node.WebPath),
				Optional: node.AllowFailure, Duration: time.Duration(node.Duration) * time.Second}
			for _, artifact := range node.Artifacts.Nodes {
				if job.Status == StatusFailed && artifact.FileType == codeQualityArtifact {
					job.CodeQuality = &CodeQuality{}
					reports[path.Base(node.ID)] = job.CodeQuality
				}
			}
			jobs = append(jobs, job)
		}
	}
	c.readCodeQuality(ctx, ownerID, project, pipeline.SHA, reports)
	stages := map[string]int{}
	for index, stage := range pipeline.Stages.Nodes {
		stages[stage.Name] = index
	}
	for index := range jobs {
		jobs[index].Runs = runs[jobs[index].Name]
	}
	slices.SortFunc(jobs, func(a, b PipelineJob) int {
		return cmp.Or(cmp.Compare(stages[a.Stage], stages[b.Stage]), cmp.Compare(a.Name, b.Name))
	})
	return jobs, pipeline.Jobs.PageInfo.HasNextPage, nil
}

// CanDecide reports whether the owner's token may merge and close. The scopes
// Pandbox asks for allow only to read merge requests.
func (c *Client) CanDecide(ctx context.Context, ownerID string) (bool, error) {
	var token accessToken
	_, err := c.get(ctx, ownerID, "/api/v4/personal_access_tokens/self", nil, &token, repositoryRequest{operation: "token"})
	return slices.Contains(token.Scopes, "api"), err
}

// Merge merges only the commit sha: ErrChanged when the changes have another
// head now. After an unknown outcome the merge request itself tells it.
func (c *Client) Merge(ctx context.Context, ownerID string, ref MergeRequestRef, sha string, deleteBranch bool) error {
	if sha == "" {
		return ErrInvalidRequest // GitLab would merge any commit
	}
	// Without the second field GitLab follows the setting of the merge request.
	return c.changeMergeRequest(ctx, ownerID, ref, "/merge", map[string]any{"sha": sha, "should_remove_source_branch": deleteBranch})
}

// Close closes the merge request without merging it.
func (c *Client) Close(ctx context.Context, ownerID string, ref MergeRequestRef) error {
	return c.changeMergeRequest(ctx, ownerID, ref, "", map[string]any{"state_event": "close"})
}

func (c *Client) changeMergeRequest(ctx context.Context, ownerID string, ref MergeRequestRef, action string, body map[string]any) error {
	info := repositoryRequest{operation: cmp.Or(strings.TrimPrefix(action, "/"), "close")}
	token, err := c.repositoryToken(ctx, ownerID, info)
	if err != nil {
		return err
	}
	_, err = c.callRepository(ctx, token, apiCall{method: http.MethodPut, body: body,
		path: fmt.Sprintf("/api/v4/projects/%s/merge_requests/%d%s", url.PathEscape(ref.Project), ref.IID, action)}, nil, info)
	return err
}
