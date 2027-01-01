package gitlab

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type fixedToken string

func (token fixedToken) GitLabToken(context.Context, string) (string, error) {
	return string(token), nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

type contextBody struct{ ctx context.Context }

func (body contextBody) Read([]byte) (int, error) {
	<-body.ctx.Done()
	return 0, body.ctx.Err()
}

func (contextBody) Close() error { return nil }

type blockingToken struct {
	started chan struct{}
	release chan struct{}
}

type failingToken struct{}

func (failingToken) GitLabToken(context.Context, string) (string, error) {
	return "", errors.New("credential store unavailable")
}

func (token blockingToken) GitLabToken(ctx context.Context, _ string) (string, error) {
	close(token.started)
	select {
	case <-token.release:
		return "secret", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestSearchProjectsPreservesPaginationAndFiltersUncloneableProjects(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("membership") != "true" || query.Get("simple") != "true" || query.Get("order_by") != "last_activity_at" || query.Get("search") != "private name" || query.Get("search_namespaces") != "true" || query.Get("page") != "2" || query.Get("per_page") != "20" {
			t.Errorf("unexpected query parameters: %v", query)
		}
		w.Header().Set("X-Next-Page", "3")
		_, _ = w.Write([]byte(`[{"id":1,"default_branch":"","http_url_to_repo":"https://example/one.git"},{"id":2,"path_with_namespace":"group/two","default_branch":"main","http_url_to_repo":"https://example/two.git"}]`))
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, fixedToken("secret"))
	client.http = server.Client()
	projects, next, err := client.SearchProjects(context.Background(), "owner", " private name ", 2, 20)
	if err != nil || len(projects) != 1 || projects[0].ID != 2 || next == nil || *next != 3 {
		t.Fatalf("SearchProjects=%+v next=%v err=%v", projects, next, err)
	}
}

func TestRepositoryObserverClassifiesRequestsAndReturnsInFlightToZero(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("search") {
		case "headers-timeout":
			<-r.Context().Done()
		case "body-timeout":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "rate-limit":
			w.WriteHeader(http.StatusTooManyRequests)
		case "server-error":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "invalid-json":
			_, _ = w.Write([]byte(`{"broken"`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, fixedToken("secret"))
	serverClient := server.Client()
	baseTransport := serverClient.Transport
	serverClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		search := request.URL.Query().Get("search")
		if search != "headers-timeout" && search != "body-timeout" {
			return baseTransport.RoundTrip(request)
		}
		trace := httptrace.ContextClientTrace(request.Context())
		if trace != nil && trace.WroteRequest != nil {
			trace.WroteRequest(httptrace.WroteRequestInfo{})
		}
		if search == "headers-timeout" {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		if trace != nil && trace.GotFirstResponseByte != nil {
			trace.GotFirstResponseByte()
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       contextBody{ctx: request.Context()},
			Request:    request,
		}, nil
	})
	client.http = serverClient
	var mu sync.Mutex
	var events []RepositoryRequestEvent
	observe := func(event RepositoryRequestEvent) { mu.Lock(); events = append(events, event); mu.Unlock() }

	for _, testCase := range []struct {
		search, outcome, timeoutAt string
	}{
		{search: "ok", outcome: "success"},
		{search: "forbidden", outcome: "authorization_rejected"},
		{search: "server-error", outcome: "upstream_http_error"},
		{search: "invalid-json", outcome: "invalid_response"},
		{search: "headers-timeout", outcome: "deadline_transport_timeout", timeoutAt: "wait_headers"},
		{search: "body-timeout", outcome: "deadline_transport_timeout", timeoutAt: "read_body"},
		{search: "rate-limit", outcome: "rate_limited"},
	} {
		ctx := WithRepositoryRequestObserver(context.Background(), observe)
		var cancel context.CancelFunc
		if testCase.timeoutAt != "" {
			ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
		}
		_, _, _ = client.SearchProjects(ctx, "owner", testCase.search, 1, 20)
		mu.Lock()
		complete := events[len(events)-1]
		mu.Unlock()
		if complete.Stage != "complete" || complete.Operation != "search" || complete.Outcome != testCase.outcome || complete.InFlight != 0 {
			t.Fatalf("event for %q = %+v", testCase.search, complete)
		}
		if testCase.timeoutAt != "" && complete.TimeoutAt != testCase.timeoutAt {
			t.Fatalf("timeout phase=%q, want %q", complete.TimeoutAt, testCase.timeoutAt)
		}
	}
}

func TestRepositoryObserverKeepsPartialHeadersOutOfBodyPhase(t *testing.T) {
	client, _ := NewClient("https://gitlab.example", fixedToken("secret"))
	client.http.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		trace := httptrace.ContextClientTrace(request.Context())
		if trace != nil {
			if trace.WroteRequest != nil {
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			}
			if trace.GotFirstResponseByte != nil {
				trace.GotFirstResponseByte()
			}
		}
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	var complete RepositoryRequestEvent
	ctx := WithRepositoryRequestObserver(context.Background(), func(event RepositoryRequestEvent) {
		if event.Stage == "complete" {
			complete = event
		}
	})
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, _, _ = client.SearchProjects(ctx, "owner", "partial-headers", 1, 20)
	if complete.TimeoutAt != "wait_headers" || complete.ReadBody != nil {
		t.Fatalf("partial-header timeout event=%+v", complete)
	}
}

func TestRepositoryObserverSeparatesCredentialLoadFromUpstreamInFlight(t *testing.T) {
	token := blockingToken{started: make(chan struct{}), release: make(chan struct{})}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
	defer server.Close()
	client, _ := NewClient(server.URL, token)
	client.http = server.Client()
	var mu sync.Mutex
	var events []RepositoryRequestEvent
	ctx := WithRepositoryRequestObserver(context.Background(), func(event RepositoryRequestEvent) { mu.Lock(); events = append(events, event); mu.Unlock() })
	done := make(chan struct{})
	go func() { _, _, _ = client.SearchProjects(ctx, "owner", "", 1, 20); close(done) }()
	<-token.started
	mu.Lock()
	beforeRelease := append([]RepositoryRequestEvent(nil), events...)
	mu.Unlock()
	if len(beforeRelease) != 1 || beforeRelease[0].Stage != "credential_start" || beforeRelease[0].InFlight != 0 {
		t.Fatalf("events while credentials blocked=%+v", beforeRelease)
	}
	close(token.release)
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 4 || events[1].Stage != "credential_complete" || events[2].Stage != "start" || events[2].InFlight != 1 || events[3].Stage != "complete" || events[3].InFlight != 0 {
		t.Fatalf("credential/upstream events=%+v", events)
	}
}

func TestRepositoryObserverReportsCredentialFailureWithoutUpstreamStart(t *testing.T) {
	client, _ := NewClient("https://gitlab.example", failingToken{})
	var events []RepositoryRequestEvent
	ctx := WithRepositoryRequestObserver(context.Background(), func(event RepositoryRequestEvent) { events = append(events, event) })
	_, _, err := client.SearchProjects(ctx, "owner", "", 1, 20)
	if err == nil || len(events) != 2 || events[0].Stage != "credential_start" || events[1].Stage != "credential_complete" || events[1].Outcome != "credential_load_error" || events[1].InFlight != 0 {
		t.Fatalf("credential failure err=%v events=%+v", err, events)
	}
}

func TestRepositoryCancellationReachesUpstreamWithoutRetry(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	calls := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer server.Close()
	client, _ := NewClient(server.URL, fixedToken("secret"))
	client.http = server.Client()
	var complete RepositoryRequestEvent
	ctx, cancel := context.WithCancel(WithRepositoryRequestObserver(context.Background(), func(event RepositoryRequestEvent) {
		if event.Stage == "complete" {
			complete = event
		}
	}))
	done := make(chan struct{})
	go func() { _, _, _ = client.SearchProjects(ctx, "owner", "cancel-me", 1, 20); close(done) }()
	<-started
	cancel()
	<-done
	<-canceled
	if calls != 1 || complete.Outcome != "caller_canceled" || complete.InFlight != 0 {
		t.Fatalf("calls=%d event=%+v", calls, complete)
	}
}

func TestListProjectsUsesPrivateTokenAndPagination(t *testing.T) {
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("PRIVATE-TOKEN") != "secret" || r.URL.Query().Get("membership") != "true" {
			t.Errorf("request lacks authentication/catalog filters")
		}
		if requests == 1 {
			w.Header().Set("X-Next-Page", "2")
		}
		_, _ = w.Write([]byte(`[ {"id": 7, "path_with_namespace": "group/project", "default_branch": "main", "http_url_to_repo": "https://gitlab.example/group/project.git"} ]`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, fixedToken("secret"))
	if err != nil {
		t.Fatal(err)
	}
	client.http = server.Client()
	client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	projects, err := client.ListProjects(context.Background(), "owner")
	if err != nil || len(projects) != 2 || requests != 2 {
		t.Fatalf("ListProjects = %+v, %v requests=%d", projects, err, requests)
	}
}

func TestClientNeverForwardsPrivateTokenThroughRedirect(t *testing.T) {
	var receivedToken string
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedToken = r.Header.Get("PRIVATE-TOKEN")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer target.Close()
	source := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer source.Close()

	client, err := NewClient(source.URL, fixedToken("secret"))
	if err != nil {
		t.Fatal(err)
	}
	client.http.Transport = source.Client().Transport
	_, err = client.ListProjects(context.Background(), "owner")
	if err == nil || receivedToken != "" {
		t.Fatalf("ListProjects error=%v target token=%q", err, receivedToken)
	}
}

func TestValidateTokenRequiresRepositoryAndAPIScopes(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/personal_access_tokens/self" || r.Header.Get("PRIVATE-TOKEN") != "candidate" {
			t.Errorf("unexpected validation request %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"active":true,"revoked":false,"scopes":["read_api","write_repository"]}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, fixedToken("unused"))
	if err != nil {
		t.Fatal(err)
	}
	client.http = server.Client()
	client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if err := client.ValidateToken(context.Background(), "candidate"); err != nil {
		t.Fatal(err)
	}
	if err := client.ValidateToken(context.Background(), "bad token"); err == nil {
		t.Fatal("token containing whitespace was accepted")
	}
}

func TestValidateTokenRejectsInsufficientScopes(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"active":true,"revoked":false,"scopes":["read_user"]}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, fixedToken("unused"))
	if err != nil {
		t.Fatal(err)
	}
	client.http = server.Client()
	if err := client.ValidateToken(context.Background(), "candidate"); err == nil || !strings.Contains(err.Error(), "read_api") {
		t.Fatalf("insufficient token error = %v", err)
	}
}

func TestProjectClassifiesPermanentAndTransientProviderResponses(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		permanent error
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, permanent: ErrAuthorizationRejected},
		{name: "forbidden", status: http.StatusForbidden, permanent: ErrAuthorizationRejected},
		{name: "not found", status: http.StatusNotFound, permanent: ErrResourceNotFound},
		{name: "invalid request", status: http.StatusUnprocessableEntity, permanent: ErrInvalidRequest},
		{name: "not cloneable", status: http.StatusOK, body: `{"id":42}`, permanent: ErrProjectNotCloneable},
		{name: "server unavailable", status: http.StatusServiceUnavailable},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(testCase.status)
				_, _ = w.Write([]byte(testCase.body))
			}))
			defer server.Close()
			client, err := NewClient(server.URL, fixedToken("secret"))
			if err != nil {
				t.Fatal(err)
			}
			client.http = server.Client()
			_, err = client.Project(context.Background(), "owner", 42)
			if testCase.permanent != nil && !errors.Is(err, testCase.permanent) {
				t.Fatalf("Project error=%v, want %v", err, testCase.permanent)
			}
			if testCase.permanent == nil && (err == nil || errors.Is(err, ErrAuthorizationRejected) || errors.Is(err, ErrResourceNotFound) || errors.Is(err, ErrProjectNotCloneable) || errors.Is(err, ErrInvalidRequest)) {
				t.Fatalf("transient Project error=%v", err)
			}
		})
	}
}

func TestClientRejectsInsecureBaseURLAndRedactsToken(t *testing.T) {
	if _, err := NewClient("http://gitlab.example", fixedToken("secret")); err == nil {
		t.Fatal("HTTP GitLab URL accepted")
	}
	client, _ := NewClient("https://127.0.0.1:1", fixedToken("do-not-leak"))
	_, err := client.ListProjects(context.Background(), "owner")
	if err == nil || strings.Contains(err.Error(), "do-not-leak") {
		t.Fatalf("unsafe error: %v", err)
	}
}

func TestTransportErrorsRedactSearchAndURL(t *testing.T) {
	client, _ := NewClient("https://127.0.0.1:1", fixedToken("token-control-string"))
	_, _, err := client.SearchProjects(context.Background(), "owner", "private-query-control-string", 1, 20)
	if err == nil {
		t.Fatal("SearchProjects error = nil")
	}
	for _, secret := range []string{"token-control-string", "private-query-control-string", "127.0.0.1"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked %q: %v", secret, err)
		}
	}
}

func TestGraphQLRetriesShareRepositoryObservationAndCooldown(t *testing.T) {
	var calls atomic.Int32
	client := mergeRequestClient(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if !strings.Contains(body, "mergeRequest(") {
			t.Errorf("missing query: %s", body)
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	var starts, completions int
	ctx := WithRepositoryRequestObserver(t.Context(), func(event RepositoryRequestEvent) {
		switch event.Stage {
		case "start":
			starts++
		case "complete":
			completions++
			if event.Status != 429 || event.Outcome != "rate_limited" {
				t.Errorf("complete: %+v", event)
			}
		}
	})
	query := MergeRequestQuery{MergeRequestRef: MergeRequestRef{Project: "team/api", IID: 7}}
	for range 2 {
		if _, err := client.ReadMergeRequests(ctx, "owner", []MergeRequestQuery{query}); !errors.Is(err, ErrRateLimited) {
			t.Fatalf("err=%v", err)
		}
	}
	if calls.Load() != 2 || starts != 1 || completions != 1 {
		t.Fatalf("calls=%d starts=%d completions=%d", calls.Load(), starts, completions)
	}
}

func TestRecoveryProbeRetries500WithFreshTimings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := NewClient("https://gitlab.example", fixedToken("secret"))
		client.cooldown.retryAt = time.Now().Add(-time.Second)
		var first *httptrace.ClientTrace
		calls := 0
		client.http.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			trace := httptrace.ContextClientTrace(r.Context())
			if calls == 1 {
				first = trace
				first.DNSStart(httptrace.DNSStartInfo{})
				return &http.Response{StatusCode: 500, Body: http.NoBody}, nil
			}
			trace.GotConn(httptrace.GotConnInfo{Reused: true})
			trace.WroteRequest(httptrace.WroteRequestInfo{})
			first.DNSDone(httptrace.DNSDoneInfo{})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("[]"))}, nil
		})
		var complete RepositoryRequestEvent
		ctx := WithRepositoryRequestObserver(t.Context(), func(event RepositoryRequestEvent) {
			if event.Stage == "complete" {
				complete = event
			}
		})
		_, err := client.ListProjects(ctx, "owner")
		if err != nil || calls != 2 || complete.Status != 200 || !complete.Reused || complete.DNS != nil ||
			complete.Write == nil || *complete.Write != 0 || complete.Duration == 0 || client.cooldown.probing {
			t.Fatalf("calls=%d err=%v event=%+v", calls, err, complete)
		}
	})
}

func TestRetryDuringAnotherProbeReturnsRetryTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := repositoryCooldown{probing: true}
		var limited *RateLimitError
		if err := gate.checkRetry(false); !errors.As(err, &limited) || limited.RetryAfter(time.Now()) != time.Second {
			t.Fatalf("retry during probe: %v", err)
		}
	})
}

func TestRetryRespectsConcurrentCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := NewClient("https://gitlab.example", fixedToken("secret"))
		until := time.Now().Add(time.Minute)
		calls := 0
		client.http.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			time.AfterFunc(time.Millisecond, func() {
				client.cooldown.finish(false, &RateLimitError{RetryAt: until}, 429, time.Now())
			})
			return nil, io.ErrUnexpectedEOF
		})
		_, err := client.ListProjects(t.Context(), "owner")
		var limited *RateLimitError
		if !errors.As(err, &limited) || limited.RetryAt != until || calls != 1 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
	})
}
