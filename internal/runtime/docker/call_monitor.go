package docker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/moby/moby/client"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/embedded"
	"go.opentelemetry.io/otel/trace/noop"
)

// slowDockerCall is the time to response headers after which a Docker API
// call is logged immediately. Non-streaming stats legitimately take about a
// second, so the threshold sits above normal engine latency.
const slowDockerCall = 5 * time.Second

// dockerCallMonitor measures every Docker HTTP round trip at the transport,
// from request start to response headers. The client's tracing hook marks the
// start and sees round trips that end without a response; the response hook
// marks the headers. Hijacked exec/attach connections bypass the HTTP client,
// and endpoints whose headers wait for stream data are excluded, so stream
// lifetimes never count as Docker latency.
type dockerCallMonitor struct {
	embedded.TracerProvider
	logger         *slog.Logger
	installationID string
	slow           time.Duration
}

type dockerCallKey struct{}
type dockerCall struct {
	started          time.Time
	method, endpoint string
	finished         atomic.Bool
	mu               sync.Mutex
	err              error
}

func newDockerCallMonitor(logger *slog.Logger, installationID string) *dockerCallMonitor {
	return &dockerCallMonitor{logger: logger, installationID: installationID, slow: slowDockerCall}
}

// options installs the monitor. The span name carries only the method and the
// safe endpoint category, never resource identities.
func (m *dockerCallMonitor) options() []client.Opt {
	return []client.Opt{client.WithTraceProvider(m), client.WithTraceOptions(otelhttp.WithSpanNameFormatter(func(_ string, request *http.Request) string {
		return request.Method + " " + safeDockerPath(request.URL.Path)
	}))}
}

func (m *dockerCallMonitor) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return dockerCallTracer{monitor: m}
}

type dockerCallTracer struct {
	embedded.Tracer
	monitor *dockerCallMonitor
}

func (t dockerCallTracer) Start(ctx context.Context, name string, _ ...trace.SpanStartOption) (context.Context, trace.Span) {
	method, endpoint, _ := strings.Cut(name, " ")
	if streamingDockerEndpoint(endpoint) {
		return ctx, noop.Span{}
	}
	call := &dockerCall{started: time.Now(), method: method, endpoint: endpoint}
	return context.WithValue(ctx, dockerCallKey{}, call), &dockerCallSpan{monitor: t.monitor, call: call, ctx: ctx}
}

// streamingDockerEndpoint names endpoints whose response headers can wait for
// container output or state changes; their latency is not engine latency.
func streamingDockerEndpoint(endpoint string) bool {
	switch endpoint {
	case "/containers/{identity}/wait", "/containers/{identity}/attach", "/containers/{identity}/logs", "/exec/{identity}/start", "/events":
		return true
	}
	return false
}

// responded is called from the client's response hook at response headers.
func (m *dockerCallMonitor) responded(response *http.Response) {
	if response.Request == nil {
		return
	}
	if call, ok := response.Request.Context().Value(dockerCallKey{}).(*dockerCall); ok {
		m.finish(response.Request.Context(), call, response.StatusCode, nil)
	}
}

func (m *dockerCallMonitor) finish(ctx context.Context, call *dockerCall, status int, err error) {
	if !call.finished.CompareAndSwap(false, true) {
		return
	}
	duration := time.Since(call.started)
	ms := duration.Milliseconds()
	slow := duration >= m.slow
	class := ""
	if status == 0 {
		class = dockerTransportClass(ctx, err)
	}
	// A caller that went away (a closed browser request) is not an engine
	// failure; it still counts as a call and is reported when slow.
	failed := (status == 0 && class != "caller_canceled") || status >= 500
	diagnostics.CountTraffic("runtime_bridge_stats", "docker_calls", 1)
	diagnostics.CountTraffic("runtime_bridge_stats", "docker_call_ms_total", ms)
	diagnostics.MaximumTraffic("runtime_bridge_stats", "docker_call_max_ms", ms)
	if failed {
		diagnostics.CountTraffic("runtime_bridge_stats", "docker_call_failures", 1)
	}
	if slow {
		diagnostics.CountTraffic("runtime_bridge_stats", "docker_calls_slow", 1)
	}
	// HTTP rejections, 5xx included, keep their existing immediate
	// docker_operation_failed record; this event adds slow calls and round
	// trips that ended without any response.
	if !slow && (status != 0 || !failed) {
		return
	}
	attrs := []slog.Attr{slog.String("event", "docker_api_call"), slog.String("installation_id", m.installationID), slog.String("method", call.method), slog.String("endpoint_category", call.endpoint), slog.Int64("duration_ms", ms), slog.Bool("slow", slow)}
	message, outcome := "Slow Docker API call", "slow"
	if status != 0 {
		attrs = append(attrs, slog.Int("http_status", status))
	} else {
		message, outcome = "Docker API call failed", "failed"
		attrs = append(attrs, slog.String("docker_error_class", class))
		if err != nil {
			attrs = append(attrs, slog.Any("error", err))
		}
	}
	m.logger.LogAttrs(context.Background(), slog.LevelWarn, message, append(attrs, slog.String("outcome", outcome))...)
}

// dockerTransportClass classifies a round trip that produced no response. The
// caller's context decides first: an expired caller budget is not an engine
// fault even though the engine may be the reason it expired.
func dockerTransportClass(ctx context.Context, err error) string {
	var network net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "caller_deadline"
	case errors.Is(ctx.Err(), context.Canceled):
		return "caller_canceled"
	case err == nil:
		return "transport_error"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.ENOENT):
		return "socket_missing"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "connection_closed"
	case errors.As(err, &network) && network.Timeout():
		return "transport_timeout"
	}
	return "transport_error"
}

// dockerCallSpan only observes the end of a round trip. On success the
// response hook has already finished the call and End (at body close) is a
// no-op; on a transport error End is the only completion signal.
type dockerCallSpan struct {
	noop.Span
	monitor *dockerCallMonitor
	call    *dockerCall
	ctx     context.Context
}

func (s *dockerCallSpan) RecordError(err error, _ ...trace.EventOption) {
	s.call.mu.Lock()
	s.call.err = err
	s.call.mu.Unlock()
}
func (s *dockerCallSpan) End(...trace.SpanEndOption) {
	s.call.mu.Lock()
	err := s.call.err
	s.call.mu.Unlock()
	s.monitor.finish(s.ctx, s.call, 0, err)
}
