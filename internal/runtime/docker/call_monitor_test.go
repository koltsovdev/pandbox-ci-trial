package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/moby/moby/client"
)

func TestDockerCallMonitorLogsSlowAndTransportFailuresAndExcludesStreams(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := safeDockerPath(r.URL.Path)
		switch {
		case path == "/containers/{identity}/start":
			// No response at all: only the transport sees this failure.
			connection, _, _ := w.(http.Hijacker).Hijack()
			_ = connection.Close()
			return
		case path == "/containers/{identity}/wait":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"StatusCode":0}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.48")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	var events bytes.Buffer
	monitor := newDockerCallMonitor(slog.New(slog.NewJSONHandler(&events, nil)), "test-installation")
	// Keep the threshold well beyond the request deadline and simulate slow
	// container responses by backdating their start before the response hook.
	monitor.slow = time.Hour
	responded := func(response *http.Response) {
		if call, ok := response.Request.Context().Value(dockerCallKey{}).(*dockerCall); ok && call.endpoint != "/_ping" {
			call.started = call.started.Add(-monitor.slow)
		}
		monitor.responded(response)
	}
	options := append([]client.Opt{client.WithHost("tcp://" + strings.TrimPrefix(server.URL, "http://")), client.WithResponseHook(responded)}, monitor.options()...)
	engine, err := client.New(options...)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	diagnostics.FlushTraffic(nil)
	var totals bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&totals, nil)))
	defer slog.SetDefault(old)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := engine.Ping(ctx, client.PingOptions{}); err != nil {
		t.Fatal(err)
	}
	_, _ = engine.ContainerInspect(ctx, "PRIVATE_CANARY_container", client.ContainerInspectOptions{})
	if _, err := engine.ContainerStart(ctx, "PRIVATE_CANARY_container", client.ContainerStartOptions{}); err == nil {
		t.Fatal("start without a response succeeded")
	}
	logs, err := engine.ContainerLogs(ctx, "PRIVATE_CANARY_container", client.ContainerLogsOptions{ShowStdout: true, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = logs.Close()
	wait := engine.ContainerWait(ctx, "PRIVATE_CANARY_container", client.ContainerWaitOptions{})
	select {
	case <-wait.Result:
	case err := <-wait.Error:
		t.Fatal(err)
	}
	diagnostics.FlushTraffic(nil)

	if strings.Contains(events.String(), "PRIVATE_CANARY") {
		t.Fatalf("resource identity reached the log: %s", events.String())
	}
	var slow, failed map[string]any
	records := jsonLines(t, events.Bytes())
	if len(records) != 2 {
		t.Fatalf("expected one slow call and one failure, got %v", records)
	}
	for _, record := range records {
		if record["event"] != "docker_api_call" {
			t.Fatalf("unexpected record %v", record)
		}
		switch record["endpoint_category"] {
		case "/containers/{identity}/json":
			slow = record
		case "/containers/{identity}/start":
			failed = record
		default:
			t.Fatalf("unexpected docker_api_call %v", record)
		}
	}
	slowMS := float64(monitor.slow.Milliseconds())
	if slow == nil || slow["outcome"] != "slow" || slow["method"] != "GET" || slow["http_status"] != float64(200) || slow["duration_ms"].(float64) < slowMS || slow["level"] != "WARN" {
		t.Fatalf("slow record = %v", slow)
	}
	if failed == nil || failed["outcome"] != "failed" || failed["method"] != "POST" || failed["http_status"] != nil || failed["docker_error_class"] != "connection_closed" {
		t.Fatalf("failed record = %v", failed)
	}
	var stats map[string]any
	for _, record := range jsonLines(t, totals.Bytes()) {
		if record["event"] == "runtime_bridge_stats" {
			stats = record
		}
	}
	// Version negotiation and Ping (two HEAD /_ping), inspect and start are
	// measured; the log and wait streams are not.
	if stats == nil || stats["docker_calls"] != float64(4) || stats["docker_call_failures"] != float64(1) || stats["docker_calls_slow"] != float64(1) || stats["docker_call_max_ms"].(float64) < slowMS || stats["docker_call_ms_total"].(float64) < slowMS {
		t.Fatalf("runtime_bridge_stats = %v", stats)
	}
}

func TestDockerTransportClassPrefersCallerContext(t *testing.T) {
	expired, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-expired.Done()
	if class := dockerTransportClass(expired, context.DeadlineExceeded); class != "caller_deadline" {
		t.Fatalf("class = %s", class)
	}
	if class := dockerTransportClass(context.Background(), nil); class != "transport_error" {
		t.Fatalf("class = %s", class)
	}
	var events bytes.Buffer
	monitor := newDockerCallMonitor(slog.New(slog.NewJSONHandler(&events, nil)), "test-installation")
	canceled, stop := context.WithCancel(context.Background())
	stop()
	monitor.finish(canceled, &dockerCall{started: time.Now(), method: "GET", endpoint: "/containers/json"}, 0, context.Canceled)
	if events.Len() != 0 {
		t.Fatalf("a fast caller cancellation was logged as a Docker failure: %s", events.String())
	}
}

func jsonLines(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}
