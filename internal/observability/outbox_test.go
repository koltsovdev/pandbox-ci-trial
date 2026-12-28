package observability

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	gelf "gopkg.in/Graylog2/go-gelf.v2/gelf"
)

func TestGELFSchema(t *testing.T) {
	events := make(chan map[string]any, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event map[string]any
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		events <- event
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	dir := filepath.Join(t.TempDir(), "outbox")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	replay := `{"version":"1.1","host":"fixture","short_message":"replay","_event_id":"old","_event":"diagnostic_delivery_gap","_dropped_count":2,"_unregistered_fixture":"discard","_cause_1_code":"discard","_attempt":"wrong-json-type"}`
	if err := os.WriteFile(filepath.Join(dir, "manager-replay.gelf"), []byte(replay), 0600); err != nil {
		t.Fatal(err)
	}
	before := gelfFields.Dropped()
	logger, exporter, err := NewLogging(LoggingConfig{Transport: "http", Endpoint: receiver.URL, OutboxDir: dir, Component: "manager"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	old := readSchemaRecord(t, events)
	if old["_event_id"] != "old" || old["_exported_at"] == nil || old["_dropped_count"] != float64(2) ||
		old["_unregistered_fixture"] != nil || old["_cause_1_code"] != nil || old["_attempt"] != nil ||
		gelfFields.Dropped() != before+3 {
		t.Fatalf("unexpected replay field guard result: %v", old)
	}
	logger.Error("current", "event", "fixture", "attempt", 7,
		"error", diagnostics.At("inspect", "inspect_failed", time.Now(), io.EOF))
	current := readSchemaRecord(t, events)
	if current["_event"] != "fixture" || current["_attempt"] != float64(7) ||
		current["_cause_chain"] == nil || gelfFields.Dropped() != before+3 {
		t.Fatalf("current GELF did not match the registry: %v", current)
	}
	budget := &appRuntime.ResourcePoolBudget{Capacity: appRuntime.ResourceAmount{NanoCPUs: 10_000_000_000}, HostPhysicalCPUs: 8, CPUSet: "0-5", Budget: appRuntime.ResourceAmount{NanoCPUs: 6_000_000_000}}
	pool := appRuntime.ResourcePoolStatus{State: appRuntime.ResourcePoolBlocked, Budget: budget, Reason: "parent_unverified", Affected: []string{"room"}}
	logger.Info("waiting", pool.LogFields()...)
	waiting := readSchemaRecord(t, events)
	if waiting["_pool_requested_cpu_set"] != "0-5" || waiting["_pool_requested_nano_cpus"] != 6e9 || waiting["_host_physical_cpus"] != float64(8) || waiting["_affected"] != float64(1) || waiting["_pool_cpu_set"] != nil || waiting["_pool_nano_cpus"] != nil {
		t.Fatalf("unconfirmed CPU budget: %+v", waiting)
	}
	pool.State, pool.Applied, pool.Reason, pool.Affected = appRuntime.ResourcePoolActive, &budget.Budget, "", nil
	logger.Info("ready", pool.LogFields()...)
	ready := readSchemaRecord(t, events)
	if ready["_pool_cpu_set"] != "0-5" || ready["_pool_nano_cpus"] != 6e9 || gelfFields.Dropped() != before+3 {
		t.Fatalf("confirmed CPU budget: %+v", ready)
	}
}

func readSchemaRecord(t *testing.T, events <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case event := <-events:
		var registry map[string]string
		if err := json.Unmarshal(gelfRegistry, &registry); err != nil {
			t.Fatal(err)
		}
		// Raising this index field cap requires the owner's approval.
		if len(registry) > 900 {
			t.Fatalf("GELF registry has %d fields, cap is 900", len(registry))
		}
		for key, value := range event {
			if strings.HasPrefix(key, "_") && !GELFValueMatches(registry[key], value) {
				t.Errorf("unregistered GELF field or JSON type: %s (%T)", key, value)
			}
		}
		return event
	case <-time.After(3 * time.Second):
		t.Fatal("no GELF record received")
		return nil
	}
}

func TestGELFTransportDiagnosticsIncludeHTTPSyncCounters(t *testing.T) {
	events := make(chan map[string]any, 2)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event map[string]any
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		events <- event
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	logger, exporter, err := NewLogging(LoggingConfig{
		Transport: "http", Endpoint: receiver.URL, OutboxDir: filepath.Join(t.TempDir(), "outbox"),
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	receive := func() map[string]any {
		t.Helper()
		select {
		case event := <-events:
			return event
		case <-time.After(3 * time.Second):
			t.Fatal("HTTP receiver never saw event")
			return nil
		}
	}

	logger.Info("Unmarked record", "top_cpu_count", 1)
	unmarked := receive()
	ctx := WithGELFTransportDiagnostics(t.Context())
	logger.InfoContext(ctx, "Marked record")
	marked := receive()
	for _, field := range []string{"_gelf_http_sync_calls_total", "_gelf_http_sync_duration_ns_total", "_gelf_http_sync_max_ns"} {
		if _, ok := unmarked[field]; ok {
			t.Errorf("unmarked HTTP event contains %s", field)
		}
		if value, ok := marked[field].(float64); !ok || value <= 0 {
			t.Errorf("marked HTTP event %s = %v, want positive counter", field, marked[field])
		}
	}
}

func TestDiagnosticHTTPOutboxLostACKRestartAndDurableCursor(t *testing.T) {
	var unavailable atomic.Bool
	unavailable.Store(true)
	var mu sync.Mutex
	var events []map[string]any
	first := make(chan struct{}, 1)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var event map[string]any
		if json.Unmarshal(raw, &event) != nil {
			t.Error("invalid GELF")
		}
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
		select {
		case first <- struct{}{}:
		default:
		}
		if unavailable.Load() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	dir := filepath.Join(t.TempDir(), "outbox")
	cfg := LoggingConfig{Transport: "http", Endpoint: receiver.URL + "/gelf", OutboxDir: dir, Component: "manager"}
	logger, exporter, err := NewLogging(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	recorder := NewRecorder(logger, "fixture-installation")
	occurred := time.Now().UTC()
	event := Event{Action: "diagnostic_snapshot_part", ResourceType: "execution", ResourceID: "execution-fixture", RuntimeIncarnation: "incarnation-fixture", Sequence: 7, OccurredAt: occurred, Outcome: "observed", Liveness: &LivenessEvidence{Authority: "trusted_runtime", DiagnosticID: "incident-fixture", SnapshotID: "snapshot-fixture", PartIndex: 0, PartCount: 1, SnapshotData: base64.StdEncoding.EncodeToString([]byte(`{"groups":[{"group":"sandbox","fields":{"pids.max":"max"}},{"group":"workloads","fields":{"pids.max":128,"pids.current":0}},{"group":"control","fields":{"pids.max":{"unavailable":"ENOENT"}}}],"ancestor_visibility":"namespace_root_only","padding":"` + strings.Repeat("safe", 1600) + `"}`))}}
	if accepted, err := recorder.RecordAgentDurable(event); err != nil || !accepted {
		t.Fatalf("durable accept: %t %v", accepted, err)
	}
	if recorder.LastSequence("incarnation-fixture") != 7 {
		t.Fatal("durable cursor not advanced")
	}
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP receiver never saw event")
	}
	exporter.Close()
	entries, _ := filepath.Glob(filepath.Join(dir, "*.gelf"))
	if len(entries) != 1 {
		t.Fatal("lost ACK retired evidence", entries)
	}
	unavailable.Store(false)
	logger, restarted, err := NewLogging(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	// A manager restart can redeliver a runtime page; ID must survive replay.
	again := NewRecorder(logger, "fixture-installation")
	if _, err = again.RecordAgentDurable(event); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ = filepath.Glob(filepath.Join(dir, "*.gelf"))
		if len(entries) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(entries) != 0 {
		t.Fatal("acknowledged event not retired")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) < 2 {
		t.Fatal("lost ACK did not replay")
	}
	for _, received := range events {
		raw, err := base64.StdEncoding.DecodeString(received["_snapshot_data"].(string))
		var snapshot map[string]any
		if err != nil || json.Unmarshal(raw, &snapshot) != nil {
			t.Fatal("collector lost PID snapshot encoding", err)
		}
		groups := snapshot["groups"].([]any)
		fields := func(i int) map[string]any { return groups[i].(map[string]any)["fields"].(map[string]any) }
		if fields(0)["pids.max"] != "max" || fields(1)["pids.max"] != float64(128) || fields(1)["pids.current"] != float64(0) || fields(2)["pids.max"].(map[string]any)["unavailable"] != "ENOENT" || snapshot["ancestor_visibility"] != "namespace_root_only" {
			t.Fatal("collector confused limit states", snapshot)
		}
		if received["_event_id"] != events[0]["_event_id"] || received["_execution_id"] != "execution-fixture" || received["_diagnostic_id"] != "incident-fixture" || received["_event"] != "diagnostic_snapshot_part" || received["_snapshot_data"] != event.Liveness.SnapshotData {
			t.Fatalf("correlation/evidence changed: id=%v first=%v execution=%v incident=%v event=%v data_len=%d", received["_event_id"], events[0]["_event_id"], received["_execution_id"], received["_diagnostic_id"], received["_event"], len(fmt.Sprint(received["_snapshot_data"])))
		}
	}
	t.Logf("PANDBOX_GELF_HTTP_RECEIPT execution_id=execution-fixture diagnostic_id=incident-fixture event_id=%s attempts=%d bytes=%d", events[0]["_event_id"], len(events), len(event.Liveness.SnapshotData))
}

func TestDiagnosticDurableFailureDoesNotAdvanceRuntimeCursor(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer receiver.Close()
	logger, exporter, err := NewLogging(LoggingConfig{Transport: "http", Endpoint: receiver.URL, OutboxDir: filepath.Join(t.TempDir(), "outbox")}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	exporter.outbox.Close()
	exporter.outbox, err = newHTTPOutbox(filepath.Join(t.TempDir(), "bounded"), receiver.URL, 1, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	recorder := NewRecorder(logger, "installation")
	event := Event{Action: "execution_ended", ResourceID: "execution", RuntimeIncarnation: "incarnation", Sequence: 1}
	if accepted, err := recorder.RecordAgentDurable(event); err == nil || accepted {
		t.Fatal("full disk was acknowledged")
	}
	if recorder.LastSequence("incarnation") != 0 {
		t.Fatal("cursor crossed failed durable handoff")
	}
	exporter.outbox.Close()
	exporter.outbox, err = newHTTPOutbox(filepath.Join(t.TempDir(), "recovered"), receiver.URL, installationOutboxBytes, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, err := recorder.RecordAgentDurable(event); err != nil || !accepted {
		t.Fatal("retained event cannot recover", err)
	}
}

func TestDiagnosticHTTPPrivacyAndUnsafeOutbox(t *testing.T) {
	var local bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{}, &local)
	if err != nil {
		t.Fatal(err)
	}
	logger.Info("Safe lifecycle", "event", "execution_ended", "prompt", "PROMPT_CANARY", "argv", "ARGV_CANARY", "authorization", "AUTH_CANARY")
	exporter.Close()
	for _, canary := range []string{"PROMPT_CANARY", "ARGV_CANARY", "AUTH_CANARY"} {
		if strings.Contains(local.String(), canary) {
			t.Fatal("canary in serialized event")
		}
	}
	path := filepath.Join(t.TempDir(), "link")
	if err = os.Symlink(t.TempDir(), path); err != nil {
		t.Fatal(err)
	}
	if _, err = newHTTPOutbox(path, "http://127.0.0.1/gelf", 1024, func(string) {}); err == nil {
		t.Fatal("symlink outbox accepted")
	}
	for _, endpoint := range []string{"http://user:secret@host/gelf", "http://host/gelf?token=secret", "file:///tmp/gelf"} {
		if (LoggingConfig{Transport: "http", Endpoint: endpoint}).Validate() == nil {
			t.Fatal("unsafe receiver accepted")
		}
	}
	_ = context.Background()
}

func TestHTTPOutboxCapacityShedsPeriodicWithDurableGapBeforeCritical(t *testing.T) {
	var ack atomic.Bool
	var mu sync.Mutex
	seen := map[string]bool{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event map[string]any
		_ = json.NewDecoder(r.Body).Decode(&event)
		mu.Lock()
		name, _ := event["_event"].(string)
		seen[name] = true
		mu.Unlock()
		if !ack.Load() {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(202)
	}))
	defer receiver.Close()
	outbox, err := newHTTPOutbox(filepath.Join(t.TempDir(), "outbox"), receiver.URL, 8192, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer outbox.Close()
	for _, id := range []string{"periodic-1", "periodic-2"} {
		message := &gelf.Message{Version: "1.1", Host: "fixture", Short: "resource metadata", Extra: map[string]interface{}{"_event_id": id, "_event": "diagnostic_snapshot_part", "_reason": "periodic", "_snapshot_data": strings.Repeat("a", 6000), "_sequence": id}}
		if err = outbox.Accept(t.Context(), message); err != nil {
			t.Fatal(err)
		}
	}
	critical := &gelf.Message{Version: "1.1", Host: "fixture", Short: "root completed", Extra: map[string]interface{}{"_event_id": "critical-3", "_event": "execution_root_completed", "_reason": "deadline_exceeded"}}
	if err = outbox.Accept(t.Context(), critical); err != nil {
		t.Fatal("critical receipt starved behind periodic samples", err)
	}
	ack.Store(true)
	until := time.Now().Add(4 * time.Second)
	for time.Now().Before(until) {
		mu.Lock()
		complete := seen["diagnostic_delivery_gap"] && seen["execution_root_completed"]
		mu.Unlock()
		if complete {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("capacity loss was silent or critical evidence was lost")
}

func TestGELFValueMatchesOnlyTheRegisteredJSONType(t *testing.T) {
	registry, err := GELFFieldTypes()
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(`{"_event":"x","_elapsed_ms":1,"_accepted":true,"_volume_names":["a"],"_wrong_bool":true,"_wrong_array":["a"],"_unknown":"x","_null":null,"_object":{}}`), &record); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{"_event": true, "_elapsed_ms": true, "_accepted": true, "_volume_names": true} {
		if GELFValueMatches(registry[key], record[key]) != want {
			t.Errorf("%s: %T against %q", key, record[key], registry[key])
		}
	}
	// A bool or an array where a string is registered, an unregistered field,
	// null and an object are all rejected.
	for _, check := range []struct{ kind, key string }{{registry["_event"], "_wrong_bool"}, {registry["_event"], "_wrong_array"}, {registry["_unknown"], "_unknown"}, {"", "_null"}, {"", "_object"}, {"string", "_null"}, {"array", "_object"}} {
		if GELFValueMatches(check.kind, record[check.key]) {
			t.Errorf("%s (%T) matched %q", check.key, record[check.key], check.kind)
		}
	}
}

func TestGELFFieldTypesIsACopyOfTheCompiledRegistry(t *testing.T) {
	registry, err := GELFFieldTypes()
	if err != nil || len(registry) == 0 || registry["_event"] != "string" {
		t.Fatalf("registry: %d fields, err=%v", len(registry), err)
	}
	registry["_event"] = "number"
	if again, _ := GELFFieldTypes(); again["_event"] != "string" {
		t.Fatal("a caller changed the compiled registry")
	}
}
