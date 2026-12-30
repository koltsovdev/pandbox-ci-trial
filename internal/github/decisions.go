package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	mr "github.com/koltsovdev/pandbox/internal/mergerequest"
)

func pullEndpoint(ref mr.MergeRequestRef) string {
	return fmt.Sprintf("/repos/%s/pulls/%d", ref.Project, ref.IID)
}

type rateLimitError struct{ until time.Time }

func (*rateLimitError) Error() string                            { return ErrRateLimited.Error() }
func (*rateLimitError) Unwrap() error                            { return ErrRateLimited }
func (e *rateLimitError) RetryAfter(now time.Time) time.Duration { return max(0, e.until.Sub(now)) }

func (p *ratePause) limited() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return &rateLimitError{until: p.until}
}

func (c *Client) write(ctx context.Context, token, method, path string, body, result any) error {
	if c.writePause.active(c.now()) {
		return c.writePause.limited()
	}
	return mr.WriteOnce(ctx, func(ctx context.Context) error {
		header, err := c.call(ctx, token, method, path, nil, body, result)
		if errors.Is(err, ErrRateLimited) {
			c.writePause.set(c.now(), header)
			return c.writePause.limited()
		}
		return err
	})
}

func (c *Client) Close(ctx context.Context, ownerID string, ref mr.MergeRequestRef) error {
	if !validProject(ref.Project) || ref.IID <= 0 {
		return mr.ErrInvalidRequest
	}
	if c.writePause.active(c.now()) {
		return c.writePause.limited()
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return fmt.Errorf("%w: %w", mr.ErrNotSent, err)
	}
	return c.write(ctx, token, http.MethodPatch, pullEndpoint(ref), map[string]string{"state": "closed"}, nil)
}

// The immediate path has no preflight of its own.
func (c *Client) Merge(ctx context.Context, ownerID string, ref mr.MergeRequestRef, sha string, deleteBranch bool) error {
	if !validProject(ref.Project) || ref.IID <= 0 || strings.TrimSpace(sha) == "" {
		return mr.ErrInvalidRequest
	}
	if c.writePause.active(c.now()) {
		return c.writePause.limited()
	}
	answers, err := c.ReadMergeRequests(ctx, ownerID, []mr.MergeRequestQuery{{MergeRequestRef: ref}})
	if err != nil {
		return err
	}
	if answers[0].Err != nil {
		return answers[0].Err
	}
	seen := answers[0].MergeRequest
	if seen == nil {
		return mr.ErrResourceNotFound
	}
	if seen.SHA != sha {
		return mr.ErrChanged
	}
	return c.MergePrepared(ctx, ownerID, ref, seen, deleteBranch)
}

// MergePrepared goes straight to the guarded PUT after the durable fence.
func (c *Client) MergePrepared(ctx context.Context, ownerID string, ref mr.MergeRequestRef, seen *mr.MergeRequest, deleteBranch bool) error {
	sha, method := seen.SHA, seen.MergeMethod
	if !validProject(ref.Project) || ref.IID <= 0 || sha == "" || method == "" || seen.RepositoryID == "" {
		return mr.ErrInvalidRequest
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return fmt.Errorf("%w: %w", mr.ErrNotSent, err)
	}
	var result struct{ Merged bool }
	err = c.write(ctx, token, http.MethodPut, pullEndpoint(ref)+"/merge", map[string]string{"sha": sha, "merge_method": method}, &result)
	if err != nil {
		return err
	}
	if !result.Merged {
		return mr.ErrInvalidRequest
	}
	if deleteBranch && !seen.IsCrossRepository && seen.SourceBranch != "" {
		if err := c.deleteHead(ctx, token, seen.RepositoryID, seen.SourceBranch, sha); err != nil {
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
