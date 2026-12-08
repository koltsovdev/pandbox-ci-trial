package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type streamExecutionRepo struct{ execution.Repository }

func (streamExecutionRepo) ExecutionByID(context.Context, string) (execution.Record, error) {
	return execution.Record{ID: "job", OwnerID: "owner", SessionID: "session", RuntimeIncarnation: "runtime", Status: execution.StateRunning}, nil
}

type streamSessionRepo struct{ session.Repository }

func (streamSessionRepo) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{ID: "session", OwnerID: "owner", RuntimeIncarnation: "runtime", Status: session.StateReady}, nil
}

type streamProvisioner struct{ session.Provisioner }
type streamImages struct{ session.ImageResolver }
type streamRuntime struct {
	appRuntime.SandboxRuntime
	closed    atomic.Int32
	quiet     bool
	permanent bool
	unknown   bool
}

func (r *streamRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &streamBridge{runtime: r}, nil
}

type streamBridge struct {
	appRuntime.AgentBridge
	runtime   *streamRuntime
	requestID string
	pending   bool
}

func (b *streamBridge) Close() error { b.runtime.closed.Add(1); return nil }
func (b *streamBridge) Send(_ context.Context, v any) error {
	raw, _ := json.Marshal(v)
	var req struct {
		RequestID string `json:"request_id"`
	}
	json.Unmarshal(raw, &req)
	b.requestID = req.RequestID
	b.pending = true
	return nil
}
func (b *streamBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Capabilities: appRuntime.CurrentCapabilities()}
}
func (b *streamBridge) Receive(ctx context.Context, v any) error {
	if b.runtime.unknown {
		return json.Unmarshal([]byte(`{"type":"error","request_id":"`+b.requestID+`","code":"execution_not_found","retryable":false}`), v)
	}
	if b.runtime.permanent {
		return json.Unmarshal([]byte(`{"type":"error","request_id":"`+b.requestID+`","code":"runtime_identity_changed","retryable":false}`), v)
	}
	if b.runtime.quiet {
		if b.pending {
			b.pending = false
			return json.Unmarshal([]byte(`{"type":"execution.subscribe.result","request_id":"`+b.requestID+`","execution":{"id":"job","runtime_incarnation":"runtime","status":"running"},"output":{"earliest_cursor":1,"latest_cursor":0,"chunks":[]}}`), v)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
			return json.Unmarshal([]byte(`{"type":"execution.keepalive","execution_id":"job","runtime_incarnation":"runtime"}`), v)
		}
	}
	return json.Unmarshal([]byte(`{"type":"execution.subscribe.result","request_id":"`+b.requestID+`","execution":{"id":"job","runtime_incarnation":"runtime","status":"succeeded","output_complete":true,"exit_code":0},"output":{"earliest_cursor":4,"latest_cursor":4,"truncated":true,"chunks":[{"cursor":4,"stream":"stdout","data":"eA=="}]}}`), v)
}
func streamAPI(t *testing.T) (executionAPI, *streamRuntime) {
	t.Helper()
	runtime := &streamRuntime{}
	sessions, err := session.NewService(streamSessionRepo{}, runtime, streamProvisioner{}, streamImages{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := execution.NewService(streamExecutionRepo{}, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return executionAPI{service: service}, runtime
}
func streamRequest(cursor string) *http.Request {
	r := httptest.NewRequest("GET", "/v1/executions/job/stream", nil)
	r.Header.Set("Authorization", "Bearer fixture")
	r.Header.Set("Last-Event-ID", cursor)
	r.SetPathValue("id", "job")
	return r
}
func TestExecutionStreamExplicitGapAndTerminal(t *testing.T) {
	api, runtime := streamAPI(t)
	w := httptest.NewRecorder()
	api.stream(w, streamRequest("0"), "owner")
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `"missing_from":1,"missing_through":3`) || strings.Count(body, "id: ") != 1 || !strings.Contains(body, "event: caught_up") || !strings.Contains(body, "event: terminal") || runtime.closed.Load() != 1 {
		t.Fatalf("status=%d body=%s closed=%d", w.Code, body, runtime.closed.Load())
	}
	if strings.Index(body, "event: gap") > strings.Index(body, "event: output") {
		t.Fatal("loss was reported after output")
	}
}
func TestExecutionStreamRejectsCursorAndOwner(t *testing.T) {
	for _, cursor := range []string{"-1", "garbage", "5"} {
		t.Run(cursor, func(t *testing.T) {
			api, _ := streamAPI(t)
			w := httptest.NewRecorder()
			api.stream(w, streamRequest(cursor), "owner")
			if w.Code != 400 {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
	api, _ := streamAPI(t)
	w := httptest.NewRecorder()
	api.stream(w, streamRequest("0"), "other")
	if w.Code != 404 {
		t.Fatalf("wrong owner status=%d", w.Code)
	}
}

type brokenStreamWriter struct {
	header   http.Header
	writes   int
	deadline time.Time
}

func (w *brokenStreamWriter) Header() http.Header       { return w.header }
func (w *brokenStreamWriter) WriteHeader(int)           {}
func (w *brokenStreamWriter) Write([]byte) (int, error) { w.writes++; return 0, io.ErrClosedPipe }
func (w *brokenStreamWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}
func TestExecutionStreamWriteFailureDetachesOnlyReader(t *testing.T) {
	api, runtime := streamAPI(t)
	broken := &brokenStreamWriter{header: make(http.Header)}
	api.stream(broken, streamRequest("0"), "owner")
	if broken.writes != 1 || runtime.closed.Load() != 1 || broken.deadline.IsZero() {
		t.Fatalf("writes=%d closed=%d deadline=%v", broken.writes, runtime.closed.Load(), broken.deadline)
	}
	healthy := httptest.NewRecorder()
	api.stream(healthy, streamRequest("3"), "owner")
	if healthy.Code != 200 || !strings.Contains(healthy.Body.String(), "event: terminal") {
		t.Fatalf("neighbor reader failed: %s", healthy.Body.String())
	}
}

type quietStreamTokenStore struct {
	archiveTokenStore
	revoked atomic.Bool
}

func (s *quietStreamTokenStore) ServiceTokenByHash(ctx context.Context, hash string) (auth.ServiceToken, error) {
	if s.revoked.Load() {
		return auth.ServiceToken{}, auth.ErrInvalidCredentials
	}
	return s.archiveTokenStore.ServiceTokenByHash(ctx, hash)
}
func TestQuietExecutionSSEStaysOpenAndRevocationInterruptsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, runtime := streamAPI(t)
		runtime.quiet = true
		tokens := &quietStreamTokenStore{archiveTokenStore: archiveTokenStore{scopes: []string{"executions:read"}}}
		service, err := auth.NewService(tokens)
		if err != nil {
			t.Fatal(err)
		}
		api.sessions.auth.service = service
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		request := streamRequest("0").WithContext(ctx)
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { defer close(done); api.stream(w, request, "owner") }()
		time.Sleep(35 * time.Second)
		synctest.Wait()

		select {
		case <-done:
			t.Fatal("quiet stream rotated")
		default:
		}
		tokens.revoked.Store(true)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("revoked bearer kept quiet stream alive")
		}
		if (strings.Count(w.Body.String(), "event: keepalive") < 3 || strings.Count(w.Body.String(), "event: keepalive") > 4) || strings.Contains(w.Body.String(), "id: ") || strings.Count(w.Body.String(), "event: state") != 1 {
			t.Fatal(w.Body.String())
		}
		if runtime.closed.Load() != 1 {
			t.Fatal("source reader was not drained", runtime.closed.Load())
		}
	})
}

func TestExecutionStreamPreservesPermanentErrorBeforeFirstState(t *testing.T) {
	api, runtime := streamAPI(t)
	runtime.permanent = true
	response := httptest.NewRecorder()
	api.stream(response, streamRequest("0"), "owner")
	body := response.Body.String()
	if response.Code != 200 || !strings.Contains(body, "event: error") || !strings.Contains(body, `"retryable":false`) || !strings.Contains(body, "runtime_identity_changed") || strings.Contains(body, "event: state") {
		t.Fatal("permanent failure was not delivered through stream contract", response.Code, body)
	}
}

func TestExecutionStreamLogsTheCauseOfAnUnavailableSource(t *testing.T) {
	api, runtime := streamAPI(t)
	runtime.unknown = true
	var log strings.Builder
	request := streamRequest("0")
	logger := slog.New(slog.NewTextHandler(&log, nil))
	request = request.WithContext(context.WithValue(request.Context(), loggerContextKey{}, logger))
	response := httptest.NewRecorder()
	api.stream(response, request, "owner")
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "source_unavailable") {
		t.Fatal("fixture did not produce an unavailable source", response.Code, response.Body.String())
	}
	for _, want := range []string{"event=api_operation_failed", "operation=execution_stream_source_unavailable", "reason_code=execution_not_found"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("stream cause was not logged: missing %q in %s", want, log.String())
		}
	}
}

type dispatchBetweenStreamReads struct {
	execution.Repository
	reads atomic.Int32
}

func (r *dispatchBetweenStreamReads) ExecutionByID(context.Context, string) (execution.Record, error) {
	record := execution.Record{ID: "job", OwnerID: "owner", SessionID: "session", Status: execution.StateQueued}
	if r.reads.Add(1) > 1 {
		record.Status = execution.StateRunning
		record.RuntimeIncarnation = "runtime"
	}
	return record, nil
}
func TestQueuedDispatchKeepaliveUsesValidatedStreamIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, runtime := streamAPI(t)
		runtime.quiet = true
		sessions, _ := session.NewService(streamSessionRepo{}, runtime, streamProvisioner{}, streamImages{})
		repo := &dispatchBetweenStreamReads{}
		service, err := execution.NewService(repo, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		api.service = service
		tokens, _ := auth.NewService(archiveTokenStore{scopes: []string{"executions:read"}})
		api.sessions.auth.service = tokens
		ctx, cancel := context.WithCancel(t.Context())
		request := streamRequest("0").WithContext(ctx)
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { defer close(done); api.stream(w, request, "owner") }()
		time.Sleep(11 * time.Second)
		cancel()
		<-done
		body := w.Body.String()
		if repo.reads.Load() < 2 || !strings.Contains(body, "event: keepalive") || strings.Contains(body, `"runtime_incarnation":""`) || strings.Contains(body, "id: ") {
			t.Fatal(body)
		}
		for _, frame := range strings.Split(body, "\n\n") {
			if strings.Contains(frame, "event: keepalive") && !strings.Contains(frame, `"runtime_incarnation":"runtime"`) {
				t.Fatal(frame)
			}
		}
	})
}
