// Package github is the small github.com client V1 needs: token validation,
// the token's login, the owner's accessible repositories and pull requests.
// Only github.com is supported; the addresses are fixed, not configurable.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/hostrequest"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

const (
	// APIURL and Host are fixed: GitHub Enterprise and custom hosts are not supported.
	APIURL = "https://api.github.com"
	Host   = "github.com"
	// ListPageSize is the GitHub maximum for /user/repos.
	ListPageSize = 100
)

var (
	ErrAuthorizationRejected  = fmt.Errorf("GitHub %w", mergerequest.ErrAuthorizationRejected)
	ErrResourceNotFound       = fmt.Errorf("GitHub %w", mergerequest.ErrResourceNotFound)
	ErrRepositoryNotCloneable = errors.New("GitHub repository has no cloneable github.com default branch")
	ErrRateLimited            = fmt.Errorf("GitHub %w", mergerequest.ErrRateLimited)
	ErrTokenUnsupported       = errors.New("GitHub token is not a supported personal access token")
	ErrTokenScope             = errors.New("GitHub classic token requires the repo scope")
)

// TokenKind is the personal access token type accepted by ValidateToken.
type TokenKind string

const (
	TokenClassic     TokenKind = "classic"
	TokenFineGrained TokenKind = "fine_grained"
)

// Repository holds only the fields V1 reads. It is never sent to clients.
type Repository struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	FullName      string     `json:"full_name"`
	DefaultBranch string     `json:"default_branch"`
	CloneURL      string     `json:"clone_url"`
	PushedAt      *time.Time `json:"pushed_at"`
	Disabled      bool       `json:"disabled"`
}

// Cloneable reports whether V1 may plan a checkout: a default branch and an
// HTTPS clone URL on github.com without credentials.
func (r Repository) Cloneable() bool {
	if r.ID <= 0 || r.Disabled || r.DefaultBranch == "" {
		return false
	}
	parsed, err := url.Parse(r.CloneURL)
	return err == nil && parsed.Scheme == "https" && parsed.User == nil && parsed.Host == Host
}

type TokenSource interface {
	GitHubToken(context.Context, string) (string, error)
}

type Client struct {
	baseURL *url.URL
	http    *http.Client
	tokens  TokenSource
	now     func() time.Time

	graphPause ratePause
	writePause ratePause
}

func NewClient(tokens TokenSource) (*Client, error) {
	return newClient(APIURL, tokens, nil)
}

func newClient(rawURL string, tokens TokenSource, transport http.RoundTripper) (*Client, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errors.New("GitHub API URL must be an absolute HTTPS URL")
	}
	if tokens == nil {
		return nil, errors.New("GitHub token source is required")
	}
	return &Client{baseURL: parsed, tokens: tokens, now: time.Now, http: &http.Client{
		Timeout:   hostrequest.Timeout,
		Transport: transport,
		// Never forward the token through redirects.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// CredentialHost is the only host for which a sandbox may materialize the
// GitHub credential.
func (c *Client) CredentialHost() string { return Host }

// ValidateToken accepts a personal access token for github.com.
//
// GET /user must answer 200, but that alone does not make a token supported.
// The type comes from the documented token prefix, cross-checked with the
// X-OAuth-Scopes header: a classic token (ghp_, or an unprefixed legacy
// token) reports its scopes there and needs repo; a fine-grained token
// (github_pat_) reports none and is accepted, since its per-repository write
// permissions cannot be proven here. A missing header alone proves nothing,
// so an unprefixed token without the header and every other token type (OAuth
// app, GitHub App, refresh) are refused.
func (c *Client) ValidateToken(ctx context.Context, token string) (TokenKind, error) {
	token = strings.TrimSpace(token)
	if token == "" || len(token) > 1024 || strings.ContainsAny(token, "\r\n \t") {
		return "", errors.New("GitHub token is invalid")
	}
	_, header, err := c.user(ctx, token)
	if err != nil {
		return "", err
	}
	scopes, reported := header["X-Oauth-Scopes"]
	switch {
	case strings.HasPrefix(token, "github_pat_"):
		if reported {
			return "", ErrTokenUnsupported
		}
		return TokenFineGrained, nil
	case strings.HasPrefix(token, "ghp_") || !strings.Contains(token, "_"):
		if !reported {
			return "", ErrTokenUnsupported
		}
		for _, scope := range strings.Split(strings.Join(scopes, ","), ",") {
			if strings.TrimSpace(scope) == "repo" {
				return TokenClassic, nil
			}
		}
		return "", ErrTokenScope
	default:
		return "", ErrTokenUnsupported
	}
}

// ListRepositories reads one page of the repositories the token can access,
// most recently pushed first. hasNext reports whether GitHub has another page.
func (c *Client) ListRepositories(ctx context.Context, ownerID string, page int) ([]Repository, bool, error) {
	if page < 1 {
		return nil, false, errors.New("GitHub page must be positive")
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return nil, false, fmt.Errorf("load GitHub authorization: %w", err)
	}
	query := url.Values{"affiliation": {"owner,collaborator,organization_member"}, "sort": {"pushed"}, "direction": {"desc"}, "per_page": {strconv.Itoa(ListPageSize)}, "page": {strconv.Itoa(page)}}
	var repositories []Repository
	header, err := c.do(ctx, token, "/user/repos", query, &repositories)
	if err != nil {
		return nil, false, err
	}
	return repositories, hasNextLink(header.Get("Link")), nil
}

// TokenLogin is the account name of a token the caller already holds.
func (c *Client) TokenLogin(ctx context.Context, token string) (string, error) {
	login, _, err := c.user(ctx, token)
	return login, err
}

// user is GET /user for one token: the account login and the response
// headers, which carry the classic token's scopes.
func (c *Client) user(ctx context.Context, token string) (string, http.Header, error) {
	var user struct {
		Login string `json:"login"`
	}
	header, err := c.do(ctx, token, "/user", nil, &user)
	if err != nil {
		return "", nil, err
	}
	if user.Login == "" {
		return "", nil, errors.New("GitHub returned no user for the token")
	}
	return user.Login, header, nil
}

// Repository loads one repository by its immutable numeric ID, which survives
// renames and transfers.
func (c *Client) Repository(ctx context.Context, ownerID string, id int64) (Repository, error) {
	if id <= 0 {
		return Repository{}, errors.New("GitHub repository ID must be positive")
	}
	token, err := c.tokens.GitHubToken(ctx, ownerID)
	if err != nil {
		return Repository{}, fmt.Errorf("load GitHub authorization: %w", err)
	}
	var repository Repository
	if _, err := c.do(ctx, token, "/repositories/"+strconv.FormatInt(id, 10), nil, &repository); err != nil {
		return Repository{}, err
	}
	if repository.ID != id {
		return Repository{}, errors.New("GitHub returned a different repository")
	}
	if !repository.Cloneable() {
		return Repository{}, ErrRepositoryNotCloneable
	}
	return repository, nil
}

// GitHub has separate GraphQL and REST budgets. Only pull request
// operations observe these pauses. Check before loading credentials and
// again before sending, since another request can start a pause meanwhile.
type ratePause struct {
	mu    sync.Mutex
	until time.Time
}

func (p *ratePause) active(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return now.Before(p.until)
}

func (p *ratePause) set(now time.Time, header http.Header) {
	const maxPause = time.Hour
	delay := time.Minute
	if seconds, err := strconv.ParseUint(header.Get("Retry-After"), 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		delay = time.Duration(min(seconds, uint64(maxPause/time.Second))) * time.Second
	} else if header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil && reset > now.Unix() {
			delay = min(time.Unix(reset, 0).Sub(now), maxPause)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Another request already in flight may have reported a longer wait.
	if until := now.Add(delay); until.After(p.until) {
		p.until = until
	}
}

func rateLimitHeaders(h http.Header) bool {
	return h.Get("Retry-After") != "" || h.Get("X-RateLimit-Remaining") == "0"
}

func (c *Client) do(ctx context.Context, token, path string, query url.Values, destination any) (http.Header, error) {
	return c.call(ctx, token, http.MethodGet, path, query, nil, destination)
}

func (c *Client) call(ctx context.Context, token, method, path string, query url.Values, body, destination any) (http.Header, error) {
	var content io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		content = bytes.NewReader(raw)
	}
	endpoint := c.baseURL.ResolveReference(&url.URL{Path: path})
	if query != nil {
		endpoint.RawQuery = query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), content)
	if err != nil {
		return nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "pandbox")
	q, _ := body.(graphQuery)
	readOnly := method == http.MethodGet || (method == http.MethodPost && q.readOnly)
	var prepare hostrequest.Prepare
	if q.readOnly {
		prepare = func(ctx context.Context, retry bool) (context.Context, error) {
			if retry && c.graphPause.active(c.now()) {
				return nil, ErrRateLimited
			}
			return ctx, nil
		}
	}
	return hostrequest.Do(c.http, request, "github", operation(method, path, q), readOnly, prepare, func(response *http.Response, err error) (http.Header, error) {
		return readResponse(response, err, destination)
	})
}

func operation(method, path string, q graphQuery) string {
	switch method {
	case http.MethodGet:
		switch path {
		case "/user":
			return "user"
		case "/user/repos":
			return "list"
		}
		return "repository"
	case http.MethodPatch:
		return "close"
	case http.MethodPut:
		return "merge"
	default:
		if q.readOnly {
			return "graphql_read"
		}
		return "graphql_write"
	}
}

func readResponse(response *http.Response, err error, destination any) (http.Header, error) {
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("call GitHub failed: %w", err)
	}
	if response.StatusCode != http.StatusOK || destination == nil {
		// Drain small unused bodies so the connection can be reused.
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4<<10))
		if response.StatusCode != http.StatusOK {
			return response.Header, responseError(response, detail)
		}
		return response.Header, nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(destination); err != nil {
		return nil, fmt.Errorf("decode GitHub response: %w", err)
	}
	if graph, ok := destination.(*graphResponse); ok && graph.rateLimited(response.Header) {
		return response.Header, ErrRateLimited
	}
	return response.Header, nil
}

func responseError(response *http.Response, detail []byte) error {
	code := response.StatusCode
	switch code {
	case http.StatusTooManyRequests:
		return fmt.Errorf("%w: status %d", ErrRateLimited, code)
	case http.StatusForbidden:
		if rateLimitHeaders(response.Header) || strings.Contains(strings.ToLower(string(detail)), "rate limit") {
			return fmt.Errorf("%w: status %d", ErrRateLimited, code)
		}
		fallthrough
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: status %d", ErrAuthorizationRejected, code)
	case http.StatusConflict:
		return mergerequest.ErrChanged
	case http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
		return mergerequest.ErrInvalidRequest
	case http.StatusNotFound:
		return fmt.Errorf("%w: status %d", ErrResourceNotFound, code)
	default:
		return fmt.Errorf("GitHub returned status %d", code)
	}
}

func hasNextLink(header string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.Contains(part, `rel="next"`) {
			return true
		}
	}
	return false
}
