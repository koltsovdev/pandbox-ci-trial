package gitlab

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/hostrequest"
	"github.com/koltsovdev/pandbox/internal/mergerequest"
)

var (
	ErrAuthorizationRejected = fmt.Errorf("GitLab %w", mergerequest.ErrAuthorizationRejected)
	ErrResourceNotFound      = fmt.Errorf("GitLab %w", mergerequest.ErrResourceNotFound)
	ErrProjectNotCloneable   = errors.New("GitLab project has no cloneable default branch")
	ErrInvalidRequest        = fmt.Errorf("GitLab %w", mergerequest.ErrInvalidRequest)
	// ErrChanged: the resource is not what the request expected.
	ErrChanged = fmt.Errorf("GitLab %w", mergerequest.ErrChanged)
)

const requestTimeout = hostrequest.Timeout

var repositoryRequestsInFlight atomic.Int64

type repositoryRequest struct {
	operation     string
	hasSearch     bool
	page, perPage int
}

// apiCall is one request to GitLab. path is escaped; body is sent as JSON.
type apiCall struct {
	method, path string
	readOnly     bool
	query        url.Values
	body         any
	// redirect takes the address GitLab sends to instead of an answer.
	// Without it a redirect is an error.
	redirect *string
}

type safeError struct {
	message string
	cause   error
}

func (err safeError) Error() string { return err.message }
func (err safeError) Unwrap() error { return err.cause }

type Project struct {
	ID                int64  `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	Name              string `json:"name"`
	DefaultBranch     string `json:"default_branch"`
	HTTPURLToRepo     string `json:"http_url_to_repo"`
	// LastActivityAt orders the merged V1 repository list.
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`
}

type TokenSource interface {
	GitLabToken(context.Context, string) (string, error)
}

type Client struct {
	baseURL  *url.URL
	http     *http.Client
	storage  *http.Client // follows a link of GitLab to another server
	tokens   TokenSource
	projects projectReads
	cooldown repositoryCooldown
}

// CredentialHost is the only host for which a sandbox may materialize this
// client's Git credential. Keeping it provider-scoped prevents a token from
// being offered to an unrelated HTTPS origin.
func (c *Client) CredentialHost() string { return c.baseURL.Hostname() }

// HTTPSAuthority is the configured GitLab HTTPS authority, port included. Git
// trust material for a private GitLab CA is scoped to it.
func (c *Client) HTTPSAuthority() string { return c.baseURL.Host }

func NewClient(rawURL string, tokens TokenSource) (*Client, error) {
	parsed, err := url.Parse(strings.TrimRight(strings.TrimSpace(rawURL), "/"))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, errors.New("GitLab URL must be an absolute HTTPS URL")
	}
	if tokens == nil {
		return nil, errors.New("GitLab token source is required")
	}
	// Never forward PRIVATE-TOKEN through redirects. GitLab base URL
	// changes must be configured explicitly by the owner.
	stay := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = apiconnections.DestinationPolicy{}.DialContext
	return &Client{baseURL: parsed, tokens: tokens,
		http:    &http.Client{Timeout: requestTimeout, CheckRedirect: stay},
		storage: &http.Client{Timeout: requestTimeout, CheckRedirect: stay, Transport: transport}}, nil
}

func (c *Client) ListProjects(ctx context.Context, ownerID string) ([]Project, error) {
	projects := make([]Project, 0)
	for page := 1; page <= 20; page++ {
		var batch []Project
		next, err := c.get(ctx, ownerID, "/api/v4/projects", url.Values{"membership": {"true"}, "simple": {"true"}, "order_by": {"last_activity_at"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}, &batch, repositoryRequest{operation: "list", page: page, perPage: 100})
		if err != nil {
			return nil, err
		}
		projects = append(projects, batch...)
		if next == "" {
			return projects, nil
		}
	}
	return nil, errors.New("GitLab project catalog exceeds pagination limit")
}

func (c *Client) SearchProjects(ctx context.Context, ownerID, search string, page, perPage int) ([]Project, *int, error) {
	if page < 1 || perPage < 1 || perPage > 100 {
		return nil, nil, ErrInvalidRequest
	}
	query := url.Values{"membership": {"true"}, "simple": {"true"}, "order_by": {"last_activity_at"}, "per_page": {strconv.Itoa(perPage)}, "page": {strconv.Itoa(page)}}
	if search = strings.TrimSpace(search); search != "" {
		query.Set("search", search)
		query.Set("search_namespaces", "true")
	}
	var projects []Project
	operation := "list"
	if search != "" {
		operation = "search"
	}
	next, err := c.get(ctx, ownerID, "/api/v4/projects", query, &projects, repositoryRequest{operation: operation, hasSearch: search != "", page: page, perPage: perPage})
	if err != nil {
		return nil, nil, err
	}
	cloneable := projects[:0]
	for _, project := range projects {
		if project.DefaultBranch != "" && project.HTTPURLToRepo != "" {
			cloneable = append(cloneable, project)
		}
	}
	projects = cloneable
	var nextPage *int
	if next != "" {
		value, parseErr := strconv.Atoi(next)
		if parseErr != nil || value <= page {
			return nil, nil, errors.New("GitLab returned invalid pagination metadata")
		}
		nextPage = &value
	}
	return projects, nextPage, nil
}

func (c *Client) Project(ctx context.Context, ownerID string, projectID int64) (Project, error) {
	return c.readProject(ctx, ownerID, projectID, false)
}

// ProjectMetadata may use recently authorized display data. Provisioning and
// access checks use Project to confirm access with the current credential.
func (c *Client) ProjectMetadata(ctx context.Context, ownerID string, projectID int64) (Project, error) {
	return c.readProject(ctx, ownerID, projectID, true)
}

func (c *Client) readProject(ctx context.Context, ownerID string, projectID int64, cached bool) (Project, error) {
	if projectID <= 0 {
		return Project{}, errors.New("project ID must be positive")
	}
	token, err := c.repositoryToken(ctx, ownerID, repositoryRequest{operation: "get"})
	if err != nil {
		return Project{}, err
	}
	return c.projects.read(ctx, projectKey(ownerID, token, projectID), cached, func(ctx context.Context) (Project, error) {
		return c.fetchProject(ctx, token, projectID)
	})
}

func (c *Client) fetchProject(ctx context.Context, token string, projectID int64) (Project, error) {
	var project Project
	_, err := c.getRepository(ctx, token, "/api/v4/projects/"+strconv.FormatInt(projectID, 10), nil, &project, repositoryRequest{operation: "get"})
	if err != nil {
		return Project{}, err
	}
	if project.DefaultBranch == "" || project.HTTPURLToRepo == "" {
		return Project{}, ErrProjectNotCloneable
	}
	if project.ID != projectID {
		return Project{}, errors.New("GitLab returned a different project")
	}
	return project, nil
}

type accessToken struct {
	Active  bool     `json:"active"`
	Revoked bool     `json:"revoked"`
	Scopes  []string `json:"scopes"`
}

func (c *Client) ValidateToken(ctx context.Context, token string) error {
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, "\r\n \t") {
		return errors.New("GitLab token is invalid")
	}
	var accessToken accessToken
	if _, err := c.getWithToken(ctx, token, "/api/v4/personal_access_tokens/self", nil, &accessToken); err != nil {
		return err
	}
	if !accessToken.Active || accessToken.Revoked {
		return errors.New("GitLab token is not active")
	}
	has := func(scope string) bool { return slices.Contains(accessToken.Scopes, scope) }
	if !has("api") && (!has("read_api") || !has("write_repository")) {
		return errors.New("GitLab token requires read_api and write_repository scopes")
	}
	return nil
}

func (c *Client) get(ctx context.Context, ownerID, path string, query url.Values, destination any, requestInfo repositoryRequest) (string, error) {
	token, err := c.repositoryToken(ctx, ownerID, requestInfo)
	if err != nil {
		return "", err
	}
	return c.getRepository(ctx, token, path, query, destination, requestInfo)
}

func (c *Client) repositoryToken(ctx context.Context, ownerID string, requestInfo repositoryRequest) (string, error) {
	observer := repositoryObserver(ctx)
	credentialStarted := time.Now()
	if observer != nil {
		observer(RepositoryRequestEvent{Stage: "credential_start", Operation: requestInfo.operation, HasSearch: requestInfo.hasSearch, Page: requestInfo.page, PerPage: requestInfo.perPage, InFlight: repositoryRequestsInFlight.Load()})
	}
	token, err := c.tokens.GitLabToken(ctx, ownerID)
	if err != nil {
		resultErr := safeError{message: "load GitLab authorization", cause: err}
		if observer != nil {
			observer(RepositoryRequestEvent{Stage: "credential_complete", Operation: requestInfo.operation, HasSearch: requestInfo.hasSearch, Page: requestInfo.page, PerPage: requestInfo.perPage, Duration: time.Since(credentialStarted), Outcome: repositoryOutcome(ctx, resultErr, 0), InFlight: repositoryRequestsInFlight.Load()})
		}
		return "", resultErr
	}
	if observer != nil {
		observer(RepositoryRequestEvent{Stage: "credential_complete", Operation: requestInfo.operation, HasSearch: requestInfo.hasSearch, Page: requestInfo.page, PerPage: requestInfo.perPage, Duration: time.Since(credentialStarted), Outcome: "success", InFlight: repositoryRequestsInFlight.Load()})
	}
	return token, nil
}

func (c *Client) getRepository(ctx context.Context, token, path string, query url.Values, destination any, requestInfo repositoryRequest) (string, error) {
	return c.callRepository(ctx, token, apiCall{method: http.MethodGet, path: path, query: query}, destination, requestInfo)
}

type repositoryAttempt struct {
	timing *traceTiming
	status int
	probe  bool
}

func (c *Client) callRepository(ctx context.Context, token string, call apiCall, destination any, requestInfo repositoryRequest) (next string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	probe, err := c.cooldown.admit(time.Now())
	if err != nil {
		return "", err
	}
	observer := repositoryObserver(ctx)
	last := &repositoryAttempt{timing: newTraceTiming(), probe: probe}
	started := last.timing.started
	active := repositoryRequestsInFlight.Add(1)
	if observer != nil {
		observer(RepositoryRequestEvent{Stage: "start", Operation: requestInfo.operation, HasSearch: requestInfo.hasSearch, Page: requestInfo.page, PerPage: requestInfo.perPage, InFlight: active})
	}
	defer func() {
		status := last.status
		c.cooldown.finish(probe, resultErr, status, time.Now())
		remaining := repositoryRequestsInFlight.Add(-1)
		phase, reused, dns, connect, tls, write, firstByte, readBody := last.timing.snapshot()
		event := RepositoryRequestEvent{Stage: "complete", Operation: requestInfo.operation, HasSearch: requestInfo.hasSearch, Page: requestInfo.page, PerPage: requestInfo.perPage, Duration: time.Since(started), Outcome: repositoryOutcome(ctx, resultErr, status), Status: status, InFlight: remaining, Reused: reused, DNS: dns, Connect: connect, TLS: tls, Write: write, FirstByte: firstByte, ReadBody: readBody}
		if event.Outcome == "deadline_transport_timeout" {
			event.TimeoutAt = phase
		}
		if observer != nil {
			observer(event)
		}
	}()
	return c.callObserved(ctx, token, call, destination, requestInfo.operation, last)
}

func (c *Client) getWithToken(ctx context.Context, token, path string, query url.Values, destination any) (string, error) {
	return c.callObserved(ctx, token, apiCall{method: http.MethodGet, path: path, query: query}, destination, "token", nil)
}

// callObserved runs one logical request. A nil destination ignores the answer.
func (c *Client) callObserved(ctx context.Context, token string, call apiCall, destination any, operation string, last *repositoryAttempt) (string, error) {
	path, err := url.Parse(call.path)
	if err != nil {
		return "", err
	}
	endpoint := c.baseURL.ResolveReference(path)
	if call.query != nil {
		endpoint.RawQuery = call.query.Encode()
	}
	var body io.Reader
	if call.body != nil {
		encoded, err := json.Marshal(call.body)
		if err != nil {
			return "", err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, call.method, endpoint.String(), body)
	if err != nil {
		return "", err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("PRIVATE-TOKEN", token)
	request.Header.Set("Accept", "application/json")
	var prepare hostrequest.Prepare
	if last != nil {
		prepare = func(ctx context.Context, retry bool) (context.Context, error) {
			if retry {
				if err := c.cooldown.checkRetry(last.probe); err != nil {
					return nil, err
				}
				last.timing = newTraceTiming()
			}
			return last.timing.observe(ctx), nil
		}
	}
	readOnly := call.method == http.MethodGet || (call.method == http.MethodPost && call.readOnly)
	return hostrequest.Do(c.http, request, "gitlab", operation, readOnly, prepare, func(response *http.Response, err error) (string, error) {
		var timing *traceTiming
		if last != nil {
			timing = last.timing
			last.status = 0
			if response != nil {
				last.status = response.StatusCode
			}
		}
		if err != nil {
			return "", safeTransportError(err)
		}
		return call.readResponse(response, destination, timing)
	})
}

// A retry belongs to the original admission, including a recovery probe.
func (g *repositoryCooldown) checkRetry(probe bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if now.Before(g.retryAt) {
		return &RateLimitError{RetryAt: g.retryAt}
	}
	if !probe && g.probing {
		return &RateLimitError{RetryAt: now.Add(time.Second)}
	}
	return nil
}

func (timing *traceTiming) observe(ctx context.Context) context.Context {
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			timing.mu.Lock()
			timing.dnsStart = time.Now()
			timing.phase = "dns"
			timing.mu.Unlock()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			timing.mu.Lock()
			if !timing.dnsStart.IsZero() {
				timing.dns = durationPtr(time.Since(timing.dnsStart))
			}
			timing.mu.Unlock()
		},
		ConnectStart: func(_, _ string) {
			timing.mu.Lock()
			timing.connectStart = time.Now()
			timing.phase = "connect"
			timing.mu.Unlock()
		},
		ConnectDone: func(_, _ string, _ error) {
			timing.mu.Lock()
			if !timing.connectStart.IsZero() {
				timing.connect = durationPtr(time.Since(timing.connectStart))
			}
			timing.mu.Unlock()
		},
		TLSHandshakeStart: func() { timing.mu.Lock(); timing.tlsStart = time.Now(); timing.phase = "tls"; timing.mu.Unlock() },
		TLSHandshakeDone: func(_ tls.ConnectionState, _ error) {
			timing.mu.Lock()
			if !timing.tlsStart.IsZero() {
				timing.tls = durationPtr(time.Since(timing.tlsStart))
			}
			timing.mu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			timing.mu.Lock()
			timing.reused = info.Reused
			timing.phase = "write_request"
			timing.mu.Unlock()
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			timing.mu.Lock()
			timing.wrote = time.Now()
			timing.write = durationPtr(time.Since(timing.started))
			timing.phase = "wait_headers"
			timing.mu.Unlock()
		},
		GotFirstResponseByte: func() {
			timing.mu.Lock()
			timing.firstByte = time.Now()
			if !timing.wrote.IsZero() {
				timing.waitFirstByte = durationPtr(timing.firstByte.Sub(timing.wrote))
			}
			timing.mu.Unlock()
		},
	}
	return httptrace.WithClientTrace(ctx, trace)
}

func (call apiCall) readResponse(response *http.Response, destination any, timing *traceTiming) (string, error) {
	if timing != nil {
		timing.startBody()
		defer func() {
			timing.mu.Lock()
			if !timing.bodyStarted.IsZero() {
				timing.readBody = durationPtr(time.Since(timing.bodyStarted))
			}
			timing.mu.Unlock()
		}()
	}
	if response.StatusCode == http.StatusTooManyRequests {
		return "", &RateLimitError{RetryAt: parseRetryAt(response.Header.Get("Retry-After"), time.Now())}
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		if location := response.Header.Get("Location"); call.redirect != nil && response.StatusCode/100 == 3 && location != "" {
			*call.redirect = location
			return "", nil
		}
		switch response.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "", fmt.Errorf("%w: status %d", ErrAuthorizationRejected, response.StatusCode)
		case http.StatusNotFound:
			return "", fmt.Errorf("%w: status %d", ErrResourceNotFound, response.StatusCode)
		case http.StatusConflict:
			return "", fmt.Errorf("%w: status %d", ErrChanged, response.StatusCode)
		case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
			return "", fmt.Errorf("%w: status %d", ErrInvalidRequest, response.StatusCode)
		default:
			return "", fmt.Errorf("GitLab returned status %d", response.StatusCode)
		}
	}
	answer := io.LimitReader(response.Body, 4<<20)
	if destination == nil {
		_, _ = io.Copy(io.Discard, answer)
	} else if err := json.NewDecoder(answer).Decode(destination); err != nil {
		return "", fmt.Errorf("decode GitLab response: %w", err)
	}
	if timing != nil {
		timing.markPhase("complete")
	}
	return response.Header.Get("X-Next-Page"), nil
}

func safeTransportError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return safeError{message: "call GitLab failed", cause: err}
}

func repositoryOutcome(ctx context.Context, err error, status int) string {
	if err == nil {
		return "success"
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "caller_canceled"
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "deadline_transport_timeout"
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "deadline_transport_timeout"
	}
	if errors.Is(err, ErrAuthorizationRejected) {
		return "authorization_rejected"
	}
	if errors.Is(err, ErrRateLimited) {
		return "rate_limited"
	}
	if strings.HasPrefix(err.Error(), "load GitLab authorization") {
		return "credential_load_error"
	}
	if strings.HasPrefix(err.Error(), "decode GitLab response") {
		return "invalid_response"
	}
	if status != 0 {
		return "upstream_http_error"
	}
	return "transport_error"
}
