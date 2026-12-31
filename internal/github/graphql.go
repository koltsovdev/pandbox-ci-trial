package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

type graphQuery struct {
	readOnly  bool
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables"`
}

type graphResponse struct {
	Data   map[string]json.RawMessage
	Errors []struct {
		Type string
		Path []any // GraphQL paths may include list indices.
	}
}

func (r *graphResponse) rateLimited(header http.Header) bool {
	for _, problem := range r.Errors {
		if problem.Type == "RATE_LIMITED" || rateLimitHeaders(header) {
			return true
		}
	}
	return false
}

func (c *Client) graphQL(ctx context.Context, token string, q graphQuery) (*graphResponse, error) {
	if c.graphPause.active(c.now()) {
		return nil, ErrRateLimited
	}
	var response graphResponse
	header, err := c.call(ctx, token, http.MethodPost, "/graphql", nil, q, &response)
	if err != nil {
		if header != nil && errors.Is(err, ErrRateLimited) {
			c.graphPause.set(c.now(), header)
		}
		return nil, err
	}
	for _, problem := range response.Errors {
		if problem.Type == "UNAUTHORIZED" {
			return nil, ErrAuthorizationRejected
		}
		if len(problem.Path) == 0 {
			return nil, errIncomplete
		}
		key, ok := problem.Path[0].(string)
		if !ok || key == "" {
			return nil, errIncomplete
		}
		if _, ok := q.Variables[key+"Number"]; !ok && key != "repository" && key != "updateRefs" {
			return nil, errIncomplete
		}
	}
	if len(response.Data) == 0 && len(response.Errors) == 0 {
		return nil, errIncomplete
	}
	return &response, nil
}

func (r *graphResponse) repository(key string) (*repository, error) {
	var failure error
	for _, problem := range r.Errors {
		if problem.Path[0] != key {
			continue
		}
		switch problem.Type {
		case "FORBIDDEN":
			return nil, ErrAuthorizationRejected
		case "NOT_FOUND":
			if failure == nil {
				failure = ErrResourceNotFound
			}
		default:
			failure = errIncomplete
		}
	}
	if failure != nil {
		return nil, failure
	}
	var repo *repository
	if err := json.Unmarshal(r.Data[key], &repo); err != nil || repo == nil {
		return nil, errIncomplete
	}
	return repo, nil
}

const mergeMethods = `mergeCommitAllowed squashMergeAllowed rebaseMergeAllowed`

const commitFields = `oid committedDate statusCheckRollup { state
 contexts(first:100) { totalCount pageInfo { hasNextPage } nodes {
  __typename
  ... on CheckRun {
   databaseId name url status conclusion startedAt completedAt isRequired(pullRequestNumber:%s)
   checkSuite { app { id name } workflowRun { event workflow { id name } } }
  }
  ... on StatusContext { context state targetUrl createdAt isRequired(pullRequestNumber:%s) }
 } }
}`

func alias(i int) string { return "q" + strconv.Itoa(i) }

// All user values are variables. Each alias can refer to a different repository.
func (c *Client) read(ctx context.Context, ownerID string, queries []mr.MergeRequestQuery) (*graphResponse, error) {
	if c.graphPause.active(c.now()) {
		return nil, ErrRateLimited
	}
	var params, parts []string
	vars := map[string]any{}
	variable := func(name, kind string, value any) string {
		params = append(params, "$"+name+": "+kind+"!")
		vars[name] = value
		return "$" + name
	}
	for i, q := range queries {
		if !validProject(q.Project) || q.IID <= 0 {
			return nil, mr.ErrInvalidRequest
		}
		key := alias(i)
		owner, name, _ := strings.Cut(q.Project, "/")
		repo := fmt.Sprintf("%s: repository(owner:%s, name:%s)", key, variable(key+"Owner", "String", owner), variable(key+"Name", "String", name))
		number := variable(key+"Number", "Int", q.IID)
		commit := fmt.Sprintf(commitFields, number, number)
		if q.MergeSHA != "" {
			oid := variable(key+"SHA", "GitObjectID", q.MergeSHA)
			parts = append(parts, repo+" { object(oid:"+oid+") { ... on Commit { "+commit+" } } }")
		} else {
			parts = append(parts, repo+" { id viewerPermission defaultBranchRef { name } "+mergeMethods+" pullRequest(number:"+number+`) {
    state title url isDraft mergeStateStatus isCrossRepository headRefOid headRefName baseRefName
    changedFiles additions deletions mergeCommit { oid }
    commits(last:1) { nodes { commit { `+commit+` } } }
   } }`)
		}
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	return c.graphQL(ctx, token, graphQuery{readOnly: true, Query: "query(" + strings.Join(params, ", ") + ") {\n" + strings.Join(parts, "\n") + "\n}", Variables: vars})
}
