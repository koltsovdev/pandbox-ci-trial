package observability

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/config"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	gelf "gopkg.in/Graylog2/go-gelf.v2/gelf"
)

func receiveGELF(t *testing.T, c *net.UDPConn) map[string]any {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	p := make([]byte, 65536)
	n, _, err := c.ReadFromUDP(p)
	if err != nil {
		t.Fatal(err)
	}
	p = p[:n]
	if len(p) > 2 && p[0] == 0x1f && p[1] == 0x8b {
		z, e := gzip.NewReader(bytes.NewReader(p))
		if e != nil {
			t.Fatal(e)
		}
		p, e = io.ReadAll(z)
		_ = z.Close()
		if e != nil {
			t.Fatal(e)
		}
	}
	var m map[string]any
	if err = json.Unmarshal(p, &m); err != nil {
		t.Fatalf("not GELF: %v", err)
	}
	return m
}

type logValue string

func (v logValue) LogValue() slog.Value { return slog.StringValue(string(v)) }
func TestLoggingActualGELFAndLocalFields(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, e, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Environment: "ci", Component: "manager", DeploymentID: "fixture"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	logger.Debug("Hidden catalog detail", "event", "catalog_read", "component_id", "python")
	at := time.Date(2026, 10, 6, 1, 2, 3, 123000000, time.UTC)
	r := slog.NewRecord(at, slog.LevelWarn, "Metadata diagnostic", 0)
	r.AddAttrs(slog.String("event", "fixture"), slog.String("outcome", "failed"), slog.String("error_code", "EACCES"), slog.Any("operation", logValue("mkdir")), slog.String("token", "TOKEN_SENTINEL"), slog.String("argv", "ARGV_SENTINEL"), slog.String("prompt", "PROMPT_SENTINEL"), slog.Any("error", errors.New("AUTH_SECRET")))
	handler := logger.With("sandbox_id", "sandbox-1").WithGroup("process").With("uid", 1000).Handler()
	if err = handler.Handle(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	m := receiveGELF(t, receiver)
	e.Close()
	if strings.Contains(local.String(), "Hidden catalog detail") {
		t.Fatal("default info level wrote a debug record to local JSON")
	}
	if m["_service"] != "pandbox-v1" || m["_component"] != "manager" || m["level"] != float64(4) || m["timestamp"] != float64(at.UnixNano())/1e9 {
		t.Fatalf("GELF fields: %#v", m)
	}
	wire, _ := json.Marshal(m)
	for _, secret := range []string{"TOKEN_SENTINEL", "ARGV_SENTINEL", "PROMPT_SENTINEL", "AUTH_SECRET"} {
		if strings.Contains(string(wire), secret) || strings.Contains(local.String(), secret) {
			t.Fatalf("secret escaped: %s", secret)
		}
	}
	var line map[string]any
	if err = json.Unmarshal(local.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line["process_error_code"] != "EACCES" || line["process_operation"] != "mkdir" || line["process_uid"] != float64(1000) {
		t.Fatal("local grouped diagnostics were lost")
	}
	for _, key := range []string{"_process_error_code", "_process_operation", "_process_uid"} {
		if _, ok := m[key]; ok {
			t.Fatalf("unregistered grouped fixture field %s reached GELF", key)
		}
	}
	_ = receiver.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, _, err := receiver.ReadFromUDP(make([]byte, 2048)); err == nil {
		t.Fatal("default info level exported an extra debug GELF record")
	}
}

func TestLoggingPacksCausesInGELFAndStdout(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	failure := &diagnostics.OperationError{
		Operation: "docker_exec_create", Reason: "exec_create_failed", Duration: 15 * time.Millisecond,
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
		Attrs: []slog.Attr{slog.Int("docker_http_status", 503),
			slog.Group("request", slog.String("api_token", "PRIVATE_CANARY"))},
	}
	logger.Warn("Docker bridge failed", "error", failure)
	wire := receiveGELF(t, receiver)
	packed, _ := wire["_cause_chain"].(string)
	var chain struct{ Causes []map[string]any }
	if err := json.Unmarshal([]byte(packed), &chain); err != nil {
		t.Fatalf("invalid GELF cause_chain: %v", err)
	}
	if len(chain.Causes) != 2 || chain.Causes[0]["docker_http_status"] != float64(503) ||
		chain.Causes[0]["syscall"] != "connect" || chain.Causes[1]["error_type"] != "syscall.Errno" ||
		wire["_failure_operation"] != "docker_exec_create" ||
		wire["_error_code"] != "ECONNREFUSED" {
		t.Fatalf("GELF cause metadata lost: %v", wire)
	}
	var stdout map[string]any
	if err := json.Unmarshal(local.Bytes(), &stdout); err != nil {
		t.Fatal(err)
	}
	if stdout["cause_chain"] != packed || strings.Contains(packed, "PRIVATE_CANARY") ||
		strings.Contains(local.String(), "PRIVATE_CANARY") {
		t.Fatalf("packed causes did not survive redaction: %v", wire)
	}
	for key := range wire {
		if strings.HasPrefix(key, "_cause_") && key != "_cause_code" && key != "_cause_chain" {
			t.Fatalf("unexpected GELF field %q", key)
		}
	}
	raw, _ := json.Marshal(wire)
	t.Logf("GELF %s", raw)
}

func TestGELFTransportDiagnosticsStampUDPAtWrite(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String()}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()

	logger.Info("Unmarked record", "top_cpu_count", 1)
	if event := receiveGELF(t, receiver); event["_exported_at"] != nil {
		t.Fatalf("unmarked UDP event was stamped: %v", event["_exported_at"])
	}

	start := time.Now()
	ctx := WithGELFTransportDiagnostics(t.Context())
	logger.InfoContext(ctx, "Marked record")
	event := receiveGELF(t, receiver)
	stamp, _ := event["_exported_at"].(string)
	exportedAt, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || exportedAt.Before(start) || exportedAt.After(time.Now()) {
		t.Fatalf("UDP export timestamp = %q, want time of write", stamp)
	}
}

func TestLoggingDebugCatalogEventReachesJSONAndGELF(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "tool_worker", Level: "debug"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	logger.Debug("Catalog lookup", "event", "catalog_read", "component_id", "python", "generation", 8)
	remote := receiveGELF(t, receiver)
	exporter.Close()
	if remote["_component"] != "tool_worker" || remote["_event"] != "catalog_read" || remote["_component_id"] != "python" || remote["_generation"] != float64(8) {
		t.Fatalf("debug fields missing from GELF: %#v", remote)
	}
	if !strings.Contains(local.String(), `"msg":"Catalog lookup"`) || !strings.Contains(local.String(), `"component_id":"python"`) {
		t.Fatalf("debug event missing from JSON output: %s", local.String())
	}
}

func TestPythonCatalogFailureReachesJSONAndGELF(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "tool_worker"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	logger.Warn("Component catalog attempt completed", "event", "catalog_attempt_result", "outcome", "failed", "provider", "mise-v1", "component_kind", "tools", "component_id", "python", "backend", "core:python", "platform", "linux/amd64", "native_platform", "linux/arm64", "generation", 8, "fence", 3, "attempt", 1, "snapshot_revision", 0, "stage", "versions", "error_code", "executor_dependency_missing", "dependency", "bash", "retryable", false, "duration_ms", 2400, "release_count", 0)
	remote := receiveGELF(t, receiver)
	exporter.Close()
	var line map[string]any
	if err := json.Unmarshal(local.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	for _, output := range []struct {
		fields map[string]any
		prefix string
	}{{line, ""}, {remote, "_"}} {
		for key, want := range map[string]any{"component": "tool_worker", "event": "catalog_attempt_result", "component_id": "python", "backend": "core:python", "generation": float64(8), "stage": "versions", "error_code": "executor_dependency_missing", "dependency": "bash", "retryable": false, "release_count": float64(0)} {
			if output.fields[output.prefix+key] != want {
				t.Fatalf("Python catalog field %s missing from JSON/GELF: %#v", key, output.fields)
			}
		}
	}
	wire, _ := json.Marshal(remote)
	if strings.Contains(local.String(), "RAW_PROVIDER_RESPONSE_SENTINEL") || bytes.Contains(wire, []byte("RAW_PROVIDER_RESPONSE_SENTINEL")) {
		t.Fatal("raw provider response escaped through catalog diagnostics")
	}
}

type stoppedWriter struct {
	closeOnce                 sync.Once
	started, closed, finished chan struct{}
	once                      sync.Once
	startOnce                 sync.Once
}

func (w *stoppedWriter) WriteMessage(*gelf.Message) error {
	w.startOnce.Do(func() { close(w.started) })
	<-w.closed
	w.once.Do(func() { close(w.finished) })
	return errors.New("closed")
}
func (w *stoppedWriter) Close() error { w.closeOnce.Do(func() { close(w.closed) }); return nil }

func TestLoggingBoundsAndStopsActualSender(t *testing.T) {
	synctest.Test(t, testLoggingBoundsAndStopsActualSender)
}

func testLoggingBoundsAndStopsActualSender(t *testing.T) {
	writer := &stoppedWriter{started: make(chan struct{}), closed: make(chan struct{}), finished: make(chan struct{})}
	var local bytes.Buffer
	logger, e, err := newLogging(LoggingConfig{Address: "127.0.0.1:12201", Component: "manager"}, &local, func(context.Context, string) (messageWriter, error) { return writer, nil })
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("first", "event", "fixture")
	<-writer.started
	start := time.Now()
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for range 256 {
				logger.Info("queued", "path", strings.Repeat("x", 512))
			}
		})
	}
	group.Wait()
	if time.Since(start) > time.Second {
		t.Fatal("business logging blocked on sender")
	}
	e.mu.Lock()
	items, queued := len(e.queue), e.queuedBytes
	e.mu.Unlock()
	if items > logQueueItems || queued > logQueueBytes || e.dropped.Load() == 0 {
		t.Fatal("unbounded or unobserved queue")
	}
	start = time.Now()
	e.Close()
	if elapsed := time.Since(start); elapsed > 750*time.Millisecond {
		t.Fatalf("Close waited %v for a blocked sender", elapsed)
	}
	select {
	case <-writer.finished:
	default:
		t.Fatal("actual sender owner not stopped")
	}
	if e.sendErrors.Load() == 0 || !strings.Contains(local.String(), "diagnostics_export_degraded") {
		t.Fatal("send/drop failures hidden")
	}
}
func TestLoggingDisabledAndValidation(t *testing.T) {
	var local bytes.Buffer
	called := false
	logger, e, err := newLogging(LoggingConfig{Component: "tool_worker"}, &local, func(context.Context, string) (messageWriter, error) { called = true; return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("offline")
	e.Close()
	if called || local.Len() == 0 {
		t.Fatal("disabled exporter uses network or drops local")
	}
	for _, addr := range []string{"http://host:123", "host", "host:0", "host:65536", "user@host:123", "host:abc"} {
		if err = (LoggingConfig{Address: addr}).Validate(); err == nil {
			t.Fatalf("invalid address accepted: %s", addr)
		}
	}
	for _, level := range []string{"trace", "DEBUG", "warning"} {
		if err = (LoggingConfig{Level: level}).Validate(); err == nil {
			t.Fatalf("invalid logging level accepted: %s", level)
		}
	}
}

func TestLoggingLevelDefaultsAndFiltersBothOutputs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		level    string
		wantInfo bool
	}{
		{name: "default info", wantInfo: true},
		{name: "info", level: "info", wantInfo: true},
		{name: "debug", level: "debug", wantInfo: true},
		{name: "warn", level: "warn"},
		{name: "error", level: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			config := LoggingConfig{Component: "tool_worker", Level: tc.level}
			logger, exporter, err := NewLogging(config, &output)
			if err != nil {
				t.Fatal(err)
			}
			logger.Debug("catalog read", "event", "catalog_read")
			logger.Info("catalog attempt", "event", "catalog_attempt_result")
			logger.Warn("catalog failed", "event", "catalog_failure_published")
			exporter.Close()
			if got := strings.Contains(output.String(), `"msg":"catalog attempt"`); got != tc.wantInfo {
				t.Fatalf("info visibility=%t, output=%s", got, output.String())
			}
			if strings.Contains(output.String(), `"msg":"catalog failed"`) != (tc.level != "error") {
				t.Fatalf("warning lifecycle event was filtered: %s", output.String())
			}
			if tc.level == "debug" && !strings.Contains(output.String(), `"msg":"catalog read"`) {
				t.Fatalf("debug catalog event was filtered: %s", output.String())
			}
		})
	}

	for _, value := range []string{"", "debug", " INFO ", "warn", "error"} {
		config := LoggingConfigFromEnv(func(name string) string {
			if name == "PANDBOX_LOG_LEVEL" {
				return value
			}
			return ""
		}, "manager")
		want := strings.ToLower(strings.TrimSpace(value))
		if want == "" {
			want = "info"
		}
		if config.Level != want {
			t.Fatalf("level from %q = %q, want %q", value, config.Level, want)
		}
	}
}
func TestLoggingDNSFailureDoesNotAffectApplication(t *testing.T) {
	var local bytes.Buffer
	logger, e, err := newLogging(LoggingConfig{Address: "fixture:12201"}, &local, func(ctx context.Context, _ string) (messageWriter, error) { <-ctx.Done(); return nil, ctx.Err() })
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	logger.Info("startup", "event", "diagnostics_ready")
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("startup waits for DNS")
	}
	e.Close()
	if e.sendErrors.Load() != 1 {
		t.Fatal("DNS error not counted")
	}
}

// A real blocked socket write must be interrupted on the owner connection;
// merely timing out a caller while its write goroutine survives is insufficient.
type networkBlockedWriter struct {
	net.Conn
	started, finished chan struct{}
	prepare           time.Duration
}

func (w *networkBlockedWriter) WriteMessage(*gelf.Message) error {
	close(w.started)
	defer close(w.finished)
	time.Sleep(w.prepare)
	_, err := w.Write([]byte("GELF fixture"))
	return err
}

func startPipeWrite(t *testing.T, prepare time.Duration) (*Exporter, *networkBlockedWriter, net.Conn) {
	t.Helper()
	conn, receiver := net.Pipe()
	t.Cleanup(func() { receiver.Close() })
	writer := &networkBlockedWriter{Conn: conn, started: make(chan struct{}), finished: make(chan struct{}), prepare: prepare}
	logger, e, err := newLogging(LoggingConfig{Address: "127.0.0.1:12201"}, io.Discard, func(context.Context, string) (messageWriter, error) { return writer, nil })
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("fixture")
	<-writer.started
	return e, writer, receiver
}

func TestLoggingSlowPreparationKeepsTheMessage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, _, receiver := startPipeWrite(t, 500*time.Millisecond)
		defer e.Close()
		got := make([]byte, len("GELF fixture"))
		if _, err := io.ReadFull(receiver, got); err != nil || string(got) != "GELF fixture" {
			t.Fatalf("after slow preparation: got %q, error %v", got, err)
		}
	})
}

func TestLoggingDeadlineInterruptsOwnedSocketWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, writer, _ := startPipeWrite(t, 0)
		start := time.Now()
		<-writer.finished
		e.Close()
		if elapsed := time.Since(start); elapsed != udpWriteBudget || e.sendErrors.Load() != 1 {
			t.Fatalf("blocked write took %v, send errors = %d", elapsed, e.sendErrors.Load())
		}
	})
}

// Exercise real validation errors, wrapping and both production outputs. Raw
// exception strings and parameter values must never be exported.
func TestLoggingConfigurationFailureReasons(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "PRIVATE_PATH_SENTINEL")
	if err := os.WriteFile(keyFile, []byte("KEY_VALUE_SENTINEL"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		env             map[string]string
		code, parameter string
	}{
		{"retired Mongo alias", map[string]string{"MONGO_URI": "MONGO_URI_SENTINEL"}, "mongo_uri_alias_removed", "PANDBOX_MONGO_URI"},
		{"missing key", nil, "missing_encryption_key", "PANDBOX_ENCRYPTION_KEY"},
		{"invalid key", map[string]string{"PANDBOX_ENCRYPTION_KEY": "KEY_VALUE_SENTINEL"}, "invalid_encryption_key", "PANDBOX_ENCRYPTION_KEY"},
		{"invalid key file", map[string]string{"PANDBOX_ENCRYPTION_KEY_FILE": keyFile}, "invalid_encryption_key", "PANDBOX_ENCRYPTION_KEY_FILE"},
		{"missing key file", map[string]string{"PANDBOX_ENCRYPTION_KEY_FILE": keyFile + "-missing"}, "ENOENT", "PANDBOX_ENCRYPTION_KEY_FILE"},
		{"unstructured private error", nil, "operation_failed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, original := config.Load(func(name string) string { return tc.env[name] })
			if tc.name == "unstructured private error" {
				original = errors.New("PASSWORD_VALUE_SENTINEL")
			}
			if original == nil {
				t.Fatal("fixture did not fail")
			}
			wrapped := errors.Join(errors.New("UNSAFE_WRAPPER_SENTINEL"), fmt.Errorf("PRIVATE_CONTEXT_SENTINEL: %w", original))
			receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer receiver.Close()
			var local bytes.Buffer
			logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
			if err != nil {
				t.Fatal(err)
			}
			defer exporter.Close()
			logger.Error("Manager stopped", "reason_code", "manager_run_failed", slog.Any("error", wrapped))
			remote := receiveGELF(t, receiver)
			var line map[string]any
			if err := json.Unmarshal(local.Bytes(), &line); err != nil {
				t.Fatal(err)
			}
			for key, want := range map[string]string{"error": tc.code, "error_code": tc.code, "reason_code": "manager_run_failed"} {
				if line[key] != want || remote["_"+key] != want {
					t.Fatalf("%s: local=%v remote=%v want=%s", key, line[key], remote["_"+key], want)
				}
			}
			if tc.parameter != "" && (line["error_parameter"] != tc.parameter || remote["_error_parameter"] != tc.parameter) {
				t.Fatal("parameter name lost")
			}
			if tc.parameter == "" && (line["error_parameter"] != nil || remote["_error_parameter"] != nil) {
				t.Fatal("invented parameter")
			}
			if tc.name == "missing key file" && (line["syscall"] != "open" || remote["_syscall"] != "open" || line["error_reason"] != "configuration_read_failed") {
				t.Fatal("original filesystem failure lost")
			}
			wire, _ := json.Marshal(remote)
			for _, secret := range []string{"MONGO_URI_SENTINEL", "KEY_VALUE_SENTINEL", "PRIVATE_PATH_SENTINEL", "PASSWORD_VALUE_SENTINEL", "UNSAFE_WRAPPER_SENTINEL", "PRIVATE_CONTEXT_SENTINEL"} {
				if strings.Contains(local.String(), secret) || bytes.Contains(wire, []byte(secret)) {
					t.Fatalf("private value escaped: %s", secret)
				}
			}
			t.Logf("PANDBOX_CONFIG_FAILURE_RECEIPT:%s", wire)
		})
	}
}

func TestOversizedUDPSnapshotKeepsProjectionAndAdvancesCursor(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	// A large diagnostic message makes this one exceed the usual periodic envelope.
	logger = logger.With("diagnostic_message", strings.Repeat("x", 1536), "container_log_tail", strings.Repeat("x", 1536))
	recorder := NewRecorder(logger, "installation")
	snapshot := maxPeriodicUDPSnapshot()
	if accepted, err := recorder.RecordAgentDurable(snapshot); err != nil || !accepted {
		t.Fatalf("snapshot blocked the cursor: accepted=%v err=%v", accepted, err)
	}
	if local.Len() <= logEventBytes || !strings.Contains(local.String(), `"snapshot_data"`) {
		t.Fatal("fixture must have a full attachment above the UDP limit")
	}
	wire := receiveGELF(t, receiver)
	if wire["_sandbox_pids_current"] != float64(1_000_000_000_000) || wire["_snapshot_id"] != snapshot.Liveness.SnapshotID {
		t.Fatalf("snapshot projection or correlation lost: %v", wire)
	}
	for _, key := range []string{"_snapshot_data", "_part_index", "_part_count", "_checksum"} {
		if _, ok := wire[key]; ok {
			t.Fatalf("oversized snapshot exported attachment field %s", key)
		}
	}
	incident := Event{Action: "execution_root_completed", RuntimeIncarnation: snapshot.RuntimeIncarnation, Sequence: 2}
	if accepted, err := recorder.RecordAgentDurable(incident); err != nil || !accepted {
		t.Fatalf("later incident was not accepted: accepted=%v err=%v", accepted, err)
	}
	if got := receiveGELF(t, receiver); got["_event"] != incident.Action || recorder.LastSequence(snapshot.RuntimeIncarnation) != 2 {
		t.Fatalf("later incident or cursor lost: %v", got)
	}
}

func maxPeriodicUDPSnapshot() Event {
	projection := make(map[string]json.RawMessage, len(projectionFields))
	for key, ratio := range projectionFields {
		projection[key] = json.RawMessage("1000000000000")
		if ratio {
			projection[key] = json.RawMessage("99.999")
		}
	}
	return Event{
		Action: "diagnostic_snapshot_part", Reason: "periodic", ResourceType: "runtime",
		SandboxID: strings.Repeat("a", 24), ResourceID: strings.Repeat("a", 24),
		RuntimeIncarnation: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", Sequence: 1,
		RuntimeContract: strings.Repeat("b", 64), ImageID: "sha256:" + strings.Repeat("c", 64),
		Liveness: &LivenessEvidence{
			SnapshotID: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", PartCount: 1, Checksum: strings.Repeat("0", 64),
			SnapshotData: strings.Repeat("A", snapshotBase64Bytes), Projection: projection,
		},
	}
}

func TestMaxPeriodicSnapshotFitsUDPGELF(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	snapshot := maxPeriodicUDPSnapshot()
	r := NewRecorder(logger, "installation")
	if accepted, err := r.RecordAgentDurable(snapshot); err != nil || !accepted {
		t.Fatalf("maximum periodic snapshot refused: accepted=%v err=%v", accepted, err)
	}
	wire := receiveGELF(t, receiver)
	if wire["_snapshot_data"] != snapshot.Liveness.SnapshotData || wire["_checksum"] != snapshot.Liveness.Checksum {
		t.Fatalf("maximum periodic snapshot lost its attachment (local JSON %d bytes)", local.Len())
	}
	encoded, err := json.Marshal(wire)
	if err != nil || len(encoded) >= logEventBytes {
		t.Fatalf("maximum periodic GELF record is %d bytes, budget %d: %v", len(encoded), logEventBytes, err)
	}
	t.Logf("maximum periodic GELF record: %d bytes", len(encoded))
}
