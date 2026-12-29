package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

func pullEndpoint(ref mr.MergeRequestRef) string {
	return fmt.Sprintf("/repos/%s/pulls/%d", ref.Project, ref.IID)
}

func (c *Client) write(ctx context.Context, token, method, path string, body, result any) error {
	if c.writePause.active(c.now()) {
		return ErrRateLimited
	}
	header, err := c.call(ctx, token, method, path, nil, body, result)
	if errors.Is(err, ErrRateLimited) {
		c.writePause.set(c.now(), header)
	}
	return err
}

func (c *Client) Close(ctx context.Context, ownerID string, ref mr.MergeRequestRef) error {
	if !validProject(ref.Project) || ref.IID <= 0 {
		return mr.ErrInvalidRequest
	}
	if c.writePause.active(c.now()) {
		return ErrRateLimited
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return err
	}
	return c.write(ctx, token, http.MethodPatch, pullEndpoint(ref), map[string]string{"state": "closed"}, nil)
}

const mergeDetails = `query($owner:String!, $name:String!, $number:Int!) {
 repository(owner:$owner,name:$name) { id ` + mergeMethods + `
  pullRequest(number:$number) { headRefName headRefOid isCrossRepository }
 }
}`

// Merge pins both the merge and the optional cleanup to the reviewed SHA.
// Read the repository settings again because they can change after review.
func (c *Client) Merge(ctx context.Context, ownerID string, ref mr.MergeRequestRef, sha string, deleteBranch bool) error {
	if !validProject(ref.Project) || ref.IID <= 0 || strings.TrimSpace(sha) == "" {
		return mr.ErrInvalidRequest
	}
	// Do not spend a GraphQL request on a merge we cannot write.
	if c.writePause.active(c.now()) || c.graphPause.active(c.now()) {
		return ErrRateLimited
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return err
	}
	owner, name, _ := strings.Cut(ref.Project, "/")
	response, err := c.graphQL(ctx, token, graphQuery{Query: mergeDetails, Variables: map[string]any{"owner": owner, "name": name, "number": ref.IID}})
	if err != nil {
		return err
	}
	repo, err := response.repository("repository")
	if err != nil {
		return err
	}
	pr := repo.PullRequest
	if pr == nil || pr.HeadRefOID == "" || repo.ID == "" || pr.IsCrossRepository == nil {
		return errIncomplete
	}
	if pr.HeadRefOID != sha {
		return mr.ErrChanged
	}
	method := repo.method()
	if method == "" {
		return mr.ErrInvalidRequest
	}
	var result struct{ Merged bool }
	err = c.write(ctx, token, http.MethodPut, pullEndpoint(ref)+"/merge", map[string]string{"sha": sha, "merge_method": method}, &result)
	if err != nil {
		return err
	}
	if !result.Merged {
		return mr.ErrInvalidRequest
	}
	if deleteBranch && !*pr.IsCrossRepository && pr.HeadRefName != "" {
		if err := c.deleteHead(ctx, token, repo.ID, pr.HeadRefName, sha); err != nil {
			slog.Warn("GitHub pull request merged but branch deletion failed", "project", ref.Project, "number", ref.IID, "error", err)
		}
	}
	return nil
}

func (c *Client) deleteHead(ctx context.Context, token, id, branch, sha string) error {
	update := map[string]string{"name": "refs/heads/" + branch, "beforeOid": sha, "afterOid": strings.Repeat("0", 40)}
	result, err := c.graphQL(ctx, token, graphQuery{
		Query:     `mutation($input:UpdateRefsInput!) { updateRefs(input:$input) { clientMutationId } }`,
		Variables: map[string]any{"input": map[string]any{"repositoryId": id, "refUpdates": []any{update}}},
	})
	if err != nil {
		// Log only known causes. Transport and decoding errors can quote remote data.
		for _, cause := range []error{ErrRateLimited, ErrAuthorizationRejected, ErrResourceNotFound, errIncomplete, context.Canceled, context.DeadlineExceeded} {
			if errors.Is(err, cause) {
				return cause
			}
		}
		return errors.New("GitHub updateRefs request failed")
	}
	if len(result.Errors) > 0 || len(result.Data["updateRefs"]) == 0 || string(result.Data["updateRefs"]) == "null" {
		return errIncomplete
	}
	return nil
}
