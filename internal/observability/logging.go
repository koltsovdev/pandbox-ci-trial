package observability

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/buildinfo"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	gelf "gopkg.in/Graylog2/go-gelf.v2/gelf"
)

const logQueueItems = 128
const logQueueBytes = 512 << 10
const logEventBytes = 16 << 10
const logWriteBudget = 250 * time.Millisecond
const udpDrainBudget = 750 * time.Millisecond

// The background UDP writer also serializes and compresses the message
// within this deadline. Close waits only for udpDrainBudget before interrupting the writer.
const udpWriteBudget = 2 * time.Second

type LoggingConfig struct {
	Address, Environment, Component, DeploymentID, Level string
	Transport, Endpoint, OutboxDir                       string
}

func LoggingConfigFromEnv(getenv func(string) string, component string) LoggingConfig {
	level := strings.ToLower(strings.TrimSpace(getenv("PANDBOX_LOG_LEVEL")))
	if level == "" {
		level = "info"
	}
	return LoggingConfig{Level: level, Address: getenv("GRAYLOG_ADDR"), Environment: getenv("GRAYLOG_ENV"), Component: component, DeploymentID: getenv("PANDBOX_DEPLOYMENT_OWNER"), Transport: getenv("GRAYLOG_TRANSPORT"), Endpoint: getenv("GRAYLOG_ENDPOINT"), OutboxDir: getenv("GRAYLOG_OUTBOX_DIR")}
}
func (c LoggingConfig) Validate() error {
	if c.Level != "" && c.Level != "debug" && c.Level != "info" && c.Level != "warn" && c.Level != "error" {
		return errors.New("logging level must be debug, info, warn, or error")
	}
	if len(c.Environment) > 64 || strings.ContainsAny(c.Environment, "\r\n\x00") {
		return errors.New("invalid graylog environment")
	}
	if c.Transport != "" && c.Transport != "udp" && c.Transport != "http" {
		return errors.New("graylog transport must be udp or http")
	}
	if c.Transport == "http" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("graylog HTTP endpoint must be an absolute HTTP(S) URL without credentials or query")
		}
		if c.OutboxDir != "" && !filepath.IsAbs(c.OutboxDir) {
			return errors.New("graylog outbox requires an absolute path")
		}
		return nil
	}
	if c.Endpoint != "" || c.OutboxDir != "" {
		return errors.New("HTTP logging settings require http transport")
	}
	if c.Address == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(c.Address)
	n, e := strconv.Atoi(port)
	if err != nil || host == "" || strings.ContainsAny(host, " /@\r\n\x00") || e != nil || n < 1 || n > 65535 {
		return errors.New("graylog address must be host:port")
	}
	return nil
}

type messageWriter interface {
	WriteMessage(*gelf.Message) error
	Close() error
}
type gelfTransportDiagnosticsKey struct{}

// WithGELFTransportDiagnostics requests transport measurements for a log record.
func WithGELFTransportDiagnostics(ctx context.Context) context.Context {
	return context.WithValue(ctx, gelfTransportDiagnosticsKey{}, true)
}

type pendingLog struct {
	message              *gelf.Message
	bytes                int
	transportDiagnostics bool
}

// Exporter owns the one sender, bounded queue and its connection. Closing the
// go-gelf connection interrupts a blocked Write; no per-event goroutine escapes.
type Exporter struct {
	outbox      *httpOutbox
	mu          sync.Mutex
	queue       chan pendingLog
	queuedBytes int
	closed      bool
	done        chan struct{}
	cancel      context.CancelFunc
	writer      messageWriter
	local       *slog.Logger
	dropped     atomic.Uint64
	sendErrors  atomic.Uint64
	lastNotice  time.Time
	dial        func(context.Context, string) (messageWriter, error)
	address     string
}

func NewLogging(c LoggingConfig, output io.Writer) (*slog.Logger, *Exporter, error) {
	return newLogging(c, output, dialGELF)
}
func newLogging(c LoggingConfig, output io.Writer, dial func(context.Context, string) (messageWriter, error)) (*slog.Logger, *Exporter, error) {
	if err := c.Validate(); err != nil {
		return nil, nil, err
	}
	e := &Exporter{queue: make(chan pendingLog, logQueueItems), done: make(chan struct{}), address: c.Address, dial: dial}
	level := slog.LevelInfo
	switch c.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	local := slog.NewJSONHandler(output, &slog.HandlerOptions{Level: level})
	e.local = slog.New(local).With("service", "pandbox-v1", "component", c.Component, "environment", c.Environment, "build_commit", buildinfo.Revision, "deployment_id", c.DeploymentID)
	handler := &diagnosticHandler{local: local, exporter: e, fields: map[string]any{"service": "pandbox-v1", "component": c.Component, "environment": c.Environment, "build_commit": buildinfo.Revision, "deployment_id": c.DeploymentID}}
	if c.Transport == "http" {
		dir := c.OutboxDir
		if dir == "" {
			dir = "/var/lib/pandbox/diagnostics"
		}
		outbox, err := gelfFields.NewHTTPOutbox(dir, c.Endpoint, installationOutboxBytes, e.notice, c.Component)
		if err != nil {
			return nil, nil, err
		}
		e.outbox = outbox
		close(e.done)
	} else if c.Address != "" {
		ctx, cancel := context.WithCancel(context.Background())
		e.cancel = cancel
		go e.run(ctx)
	} else {
		close(e.done)
	}
	return slog.New(handler), e, nil
}
func dialGELF(ctx context.Context, address string) (messageWriter, error) {
	host, port, _ := net.SplitHostPort(address)
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errors.New("graylog DNS returned no addresses")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	// Numeric UDP destination avoids the library's unbounded DNS resolution.
	return gelf.NewUDPWriter(net.JoinHostPort(ips[0].String(), port))
}
func (e *Exporter) notice(reason string) {
	e.mu.Lock()
	emit := time.Since(e.lastNotice) >= time.Second
	if emit {
		e.lastNotice = time.Now()
	}
	e.mu.Unlock()
	if emit {
		e.local.Warn("Graylog export degraded", "event", "diagnostics_export_degraded", "outcome", "degraded", "reason_code", reason, "dropped", e.dropped.Load(), "send_errors", e.sendErrors.Load())
	}
}
func (e *Exporter) enqueue(m *gelf.Message, transportDiagnostics bool) error {
	if e.outbox != nil {
		ctx, cancel := context.WithTimeout(context.Background(), logWriteBudget)
		defer cancel()
		if err := e.outbox.Accept(ctx, m); err != nil {
			e.dropped.Add(1)
			e.notice("durable_append_unconfirmed")
			return err
		}
		return nil
	}
	if e.address == "" {
		return nil
	}
	if transportDiagnostics {
		// Reserve room for the send timestamp, which the writer sets later.
		m.Extra["_exported_at"] = time.RFC3339Nano
	}
	var raw bytes.Buffer
	if err := m.MarshalJSONBuf(&raw); err != nil {
		return err
	}
	if _, attached := m.Extra["_snapshot_data"]; raw.Len() > logEventBytes && attached {
		// Keep the projection and correlation fields so an oversized sample
		// cannot stall delivery of later runtime events.
		for _, key := range []string{"_snapshot_data", "_part_index", "_part_count", "_checksum"} {
			delete(m.Extra, key)
		}
		raw.Reset()
		if err := m.MarshalJSONBuf(&raw); err != nil {
			return err
		}
	}
	size := raw.Len()
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return errors.New("diagnostic exporter closed")
	}
	if size > logEventBytes || e.queuedBytes+size > logQueueBytes {
		e.dropped.Add(1)
		e.mu.Unlock()
		e.notice("queue_full")
		return ErrDiagnosticCapacity
	}
	select {
	case e.queue <- pendingLog{message: m, bytes: size, transportDiagnostics: transportDiagnostics}:
		e.queuedBytes += size
		e.mu.Unlock()
	default:
		e.dropped.Add(1)
		e.mu.Unlock()
		e.notice("queue_full")
		return ErrDiagnosticCapacity
	}
	return nil
}
func (e *Exporter) run(ctx context.Context) {
	defer close(e.done)
	defer func() {
		e.mu.Lock()
		writer := e.writer
		e.writer = nil
		e.mu.Unlock()
		if writer != nil {
			_ = writer.Close()
		}
	}()
	for p := range e.queue {
		e.mu.Lock()
		e.queuedBytes -= p.bytes
		writer := e.writer
		e.mu.Unlock()
		if ctx.Err() != nil {
			e.dropped.Add(1)
			continue
		}
		if writer == nil {
			dialCtx, cancel := context.WithTimeout(ctx, logWriteBudget)
			var err error
			writer, err = e.dial(dialCtx, e.address)
			cancel()
			if err != nil {
				e.sendErrors.Add(1)
				e.notice("connection_unavailable")
				continue
			}
			e.mu.Lock()
			if ctx.Err() != nil {
				_ = writer.Close()
				e.mu.Unlock()
				continue
			}
			e.writer = writer
			e.mu.Unlock()
		}
		// go-gelf has no deadline setter. The timer closes this exact connection;
		// Close interrupts its real owner, and run stays the sole writer.
		if p.transportDiagnostics {
			p.message.Extra["_exported_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		}
		gelfFields.FilterMessage(p.message)
		timer := time.AfterFunc(udpWriteBudget, func() { _ = writer.Close() })
		err := writer.WriteMessage(p.message)
		stopped := timer.Stop()
		if err != nil || !stopped {
			e.sendErrors.Add(1)
			_ = writer.Close()
			e.mu.Lock()
			e.writer = nil
			e.mu.Unlock()
			e.notice("write_failed")
		}
	}
}
func (e *Exporter) Close() {
	if e == nil {
		return
	}
	if e.outbox != nil {
		e.outbox.Close()
		return
	}
	if e.cancel != nil {
		defer e.cancel()
	}
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.queue)
	}
	e.mu.Unlock()
	timer := time.NewTimer(udpDrainBudget)
	defer timer.Stop()
	select {
	case <-e.done:
		return
	case <-timer.C:
	}
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Lock()
	writer := e.writer
	e.mu.Unlock()
	if writer != nil {
		_ = writer.Close()
	}
	<-e.done // owner has stopped, not an abandoned background write
}
func DiagnosticsReady(logger *slog.Logger, c LoggingConfig, identity ...any) {
	attrs := []any{"event", "diagnostics_ready", "outcome", "ready", "diagnostic_id", fmt.Sprintf("%d", time.Now().UnixNano()), "exporter_enabled", c.Address != "" || c.Transport == "http", "exporter_configured", c.Address != "" || c.Transport == "http", "delivery_contract", map[bool]string{true: "acknowledged_http", false: "unacknowledged"}[c.Transport == "http"]}
	attrs = append(attrs, identity...)
	logger.Info("Diagnostic producer ready", attrs...)
}

type diagnosticHandler struct {
	local    slog.Handler
	exporter *Exporter
	fields   map[string]any
	groups   []string
}

func (h *diagnosticHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.local.Enabled(ctx, l)
}
func (h *diagnosticHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	n := *h
	n.fields = cloneFields(h.fields)
	for _, a := range attrs {
		addLogAttr(n.fields, n.groups, a)
	}
	return &n
}
func (h *diagnosticHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	n := *h
	n.groups = append(append([]string{}, h.groups...), name)
	return &n
}
func cloneFields(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
func addLogAttr(fields map[string]any, groups []string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	key := strings.Join(append(append([]string{}, groups...), a.Key), "_")
	if diagnostics.SensitiveLogKey(key) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		for _, child := range a.Value.Group() {
			addLogAttr(fields, append(append([]string{}, groups...), a.Key), child)
		}
		return
	}
	switch a.Value.Kind() {
	case slog.KindString:
		v := a.Value.String()
		limit := 512
		if key == "diagnostic_message" || key == "container_log_tail" {
			limit = 1536
		}
		if key == "snapshot_data" {
			limit = snapshotBase64Bytes
		}
		if key == "projection_unavailable" {
			limit = 4 << 10 // bounded by the projection allowlist
		}
		if len(v) > limit {
			v = strings.ToValidUTF8(v[:limit], "")
		}
		fields[key] = v
	case slog.KindBool:
		fields[key] = a.Value.Bool()
	case slog.KindInt64:
		fields[key] = a.Value.Int64()
	case slog.KindUint64:
		fields[key] = a.Value.Uint64()
	case slog.KindFloat64:
		fields[key] = a.Value.Float64()
	case slog.KindDuration:
		fields[key] = a.Value.Duration().Milliseconds()
	case slog.KindTime:
		fields[key] = a.Value.Time().UTC().Format(time.RFC3339Nano)
	case slog.KindAny:
		switch value := a.Value.Any().(type) {
		case diagnostics.PackedLogJSON:
			fields[key] = string(value)
		case error:
			fields[key] = "operation_failed"
			fields[key+"_type"] = fmt.Sprintf("%T", value)
			for _, attr := range diagnostics.ErrorAttrs(value) {
				addLogAttr(fields, nil, attr)
				if attr.Key == "error_code" {
					fields[key] = attr.Value.String()
				}
			}
		}
	}
}
func (h *diagnosticHandler) Handle(ctx context.Context, r slog.Record) error {
	fields := cloneFields(h.fields)
	r.Attrs(func(a slog.Attr) bool { addLogAttr(fields, h.groups, a); return true })
	transportDiagnostics, _ := ctx.Value(gelfTransportDiagnosticsKey{}).(bool)
	if transportDiagnostics && h.exporter.outbox != nil {
		syncs := h.exporter.outbox.SyncStats()
		fields["gelf_http_sync_calls_total"] = syncs.Calls
		fields["gelf_http_sync_duration_ns_total"] = syncs.Total.Nanoseconds()
		fields["gelf_http_sync_max_ns"] = syncs.Max.Nanoseconds()
	}
	safe := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if _, ok := fields["event_id"]; !ok {
		var id [16]byte
		_, _ = rand.Read(id[:])
		fields["event_id"] = hex.EncodeToString(id[:])
	}
	extra := make(map[string]interface{}, len(fields))
	for k, v := range fields {
		safe.AddAttrs(slog.Any(k, v))
		extra["_"+k] = v
	}
	err := h.local.Handle(ctx, safe)
	level := int32(6)
	if r.Level >= slog.LevelError {
		level = 3
	} else if r.Level >= slog.LevelWarn {
		level = 4
	} else if r.Level < slog.LevelInfo {
		level = 7
	}
	exportErr := h.exporter.enqueue(&gelf.Message{Version: "1.1", Host: "pandbox-v1", Short: r.Message, TimeUnix: float64(r.Time.UnixNano()) / 1e9, Level: level, Extra: extra}, transportDiagnostics)
	return errors.Join(err, exportErr)
}
