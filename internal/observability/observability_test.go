package observability

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestManagerRejectionEvidenceSurvivesRuntimeDecodeAndLogging(t *testing.T) {
	var event Event
	err := json.Unmarshal([]byte(`{"action":"manager_rejected","runtime_incarnation":"runtime-1","resource_type":"manager","resource_id":"2","sequence":7,"reason":"lease_expired","outcome":"rejected","liveness":{"authority":"trusted_runtime","manager_generation":2,"manager_revision":4,"requested_generation":2,"requested_revision":3,"remaining_ms":-25}}`), &event)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	NewRecorder(logger, "installation-1").RecordAgent(event)
	var fields map[string]any
	if err := json.Unmarshal(output.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"reason_code": "lease_expired", "manager_generation": float64(2), "manager_revision": float64(4), "requested_generation": float64(2), "requested_revision": float64(3), "remaining_ms": float64(-25)} {
		if fields[key] != want {
			t.Errorf("%s = %v, want %v", key, fields[key], want)
		}
	}
}

func TestRecorderDeduplicatesAgentEventsAndAggregatesBoundedMetrics(t *testing.T) {
	var output bytes.Buffer
	recorder := NewRecorder(slog.New(slog.NewJSONHandler(&output, nil)), "installation-1")
	recorder.now = func() time.Time { return time.Unix(123, 0) }
	event := Event{Action: "terminal_attached", RuntimeIncarnation: "runtime-1", ResourceType: "terminal", ResourceID: "terminal-1", Sequence: 7, Outcome: "ready"}
	if !recorder.RecordAgent(event) || recorder.RecordAgent(event) {
		t.Fatal("durable event was not accepted exactly once")
	}
	recorder.ReplaceRuntime("runtime-1", RuntimeMetrics{ActiveJobs: 2, QueueBytes: -1, ReplayBytes: 40})
	recorder.ReplaceRuntime("runtime-2", RuntimeMetrics{ActiveJobs: 1, QueueBytes: 9, ReplayBytes: 2})
	recorder.RetainRuntimes(map[string]struct{}{"runtime-1": {}, "runtime-2": {}})

	snapshot := recorder.Snapshot()
	if snapshot.AuditEventsTotal != 1 || snapshot.DuplicateAuditEventsTotal != 1 {
		t.Fatalf("unexpected audit counters: %+v", snapshot)
	}
	if snapshot.Runtime.ActiveJobs != 3 || snapshot.Runtime.QueueBytes != 9 || snapshot.Runtime.ReplayBytes != 42 {
		t.Fatalf("unexpected aggregate metrics: %+v", snapshot.Runtime)
	}
	if strings.Contains(output.String(), "argv") || strings.Contains(output.String(), "credential") || strings.Contains(output.String(), "output_data") {
		t.Fatalf("audit log contains a forbidden payload field: %s", output.String())
	}
}

func TestRecorderPreservesManagerAuditAtWarnLevel(t *testing.T) {
	var output bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{Level: "warn"}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	logger.Info("ordinary info event")
	recorder := NewRecorder(logger, "installation")
	recorder.Record(Event{Action: "login", ResourceType: "authentication", ResourceID: "owner", Outcome: "completed"})
	recorder.Record(Event{Action: "execution_stop_requested", ResourceType: "execution", ResourceID: "execution", Outcome: "requested"})
	logs := output.String()
	if recorder.Snapshot().AuditEventsTotal != 2 || strings.Contains(logs, "ordinary info event") ||
		!strings.Contains(logs, `"action":"login"`) || !strings.Contains(logs, `"action":"execution_stop_requested"`) {
		t.Fatalf("warn-level logging lost audit records or emitted ordinary info: %s", logs)
	}
}

func TestPIDMetricsRemainUnknownForLegacyRuntimeAndAggregateAvailableSources(t *testing.T) {
	recorder := NewRecorder(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), "installation-1")
	recorder.ReplaceRuntime("legacy", RuntimeMetrics{ActiveJobs: 1})
	current, maximum, events := int64(7), int64(512), int64(0)
	recorder.ReplaceRuntime("current", RuntimeMetrics{ActiveJobs: 2, PIDsCurrent: &current, PIDsMax: &maximum, PIDsEventsMax: &events})
	snapshot := recorder.Snapshot().Runtime
	if snapshot.PIDsCurrent == nil || *snapshot.PIDsCurrent != 7 || snapshot.PIDsMax == nil || *snapshot.PIDsMax != 512 || snapshot.PIDsEventsMax == nil || *snapshot.PIDsEventsMax != 0 {
		t.Fatalf("available PID metrics were not aggregated: %+v", snapshot)
	}
	recorder.RetainRuntimes(map[string]struct{}{"legacy": {}})
	legacy := recorder.Snapshot().Runtime
	if legacy.PIDsCurrent != nil || legacy.PIDsMax != nil || legacy.PIDsEventsMax != nil {
		t.Fatalf("legacy runtime reported fabricated PID metrics: %+v", legacy)
	}
}

func TestManagementAndWorkloadPIDMetricsSurvivePublicSnapshot(t *testing.T) {
	recorder := NewRecorder(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), "installation-1")
	metrics := func(current, peak, workload, maximum, events int64) RuntimeMetrics {
		return RuntimeMetrics{ControlPIDsCurrent: &current, ControlPIDsPeak: &peak,
			WorkloadPIDsCurrent: &workload, WorkloadPIDsMax: &maximum, WorkloadPIDsEvents: &events}
	}
	recorder.ReplaceRuntime("legacy", RuntimeMetrics{})
	recorder.ReplaceRuntime("first", metrics(10, 12, 20, 128, 3))
	recorder.ReplaceRuntime("second", metrics(5, 8, 7, 128, 0))
	recorder.ReplaceRuntime("invalid", metrics(-1, -1, -1, -1, -1))
	want := map[string]int64{"control_pids_current": 15, "control_pids_peak": 20,
		"workloads_pids_current": 27, "workloads_pids_max": 256, "workloads_pids_events": 3}
	read := func() map[string]json.RawMessage {
		t.Helper()
		data, err := json.Marshal(recorder.Snapshot().Runtime)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(data, &wire); err != nil {
			t.Fatal(err)
		}
		return wire
	}
	wire := read()
	for key, expected := range want {
		var actual int64
		if err := json.Unmarshal(wire[key], &actual); err != nil || actual != expected {
			t.Errorf("%s = %s, want %d (decode: %v)", key, wire[key], expected, err)
		}
	}
	recorder.RetainRuntimes(map[string]struct{}{"legacy": {}})
	wire = read()
	for key := range want {
		if _, present := wire[key]; present {
			t.Errorf("unavailable measurement %s was fabricated", key)
		}
	}
}

func TestRecorderExposesBoundedLifecycleMetricsWithoutPayloadData(t *testing.T) {
	var output bytes.Buffer
	recorder := NewRecorder(slog.New(slog.NewJSONHandler(&output, nil)), "installation-1")
	recorder.ObserveLifecycle(session.LifecycleObservation{Action: "lifecycle_retry_scheduled", SessionID: "session-1", OperationID: "provision-session-1", Step: "ensure_workspace", Reason: "dependency_unavailable", Outcome: "retry", Queued: 4, Processing: 2, NotificationsDropped: 3})
	recorder.ObserveLifecycle(session.LifecycleObservation{Action: "lifecycle_cas_conflict", SessionID: "session-1", Outcome: "conflict", Queued: 1, Processing: 1, NotificationsDropped: 3})
	recorder.ObserveLifecycle(session.LifecycleObservation{Action: "lifecycle_no_dispatch_proven", SessionID: "session-1", OperationID: "provision-session-1", Step: "ensure_service_network", Outcome: "confirmed", Attempt: 2, Queued: 1, Processing: 1, NotificationsDropped: 3})
	snapshot := recorder.Snapshot()
	if snapshot.Lifecycle.Queued != 1 || snapshot.Lifecycle.Processing != 1 || snapshot.Lifecycle.NotificationsDropped != 3 || snapshot.Lifecycle.Retries != 1 || snapshot.Lifecycle.CASConflicts != 1 || snapshot.AuditEventsTotal != 3 {
		t.Fatalf("lifecycle metrics = %+v", snapshot.Lifecycle)
	}
	for _, safeField := range []string{"lifecycle_no_dispatch_proven", "provision-session-1", "ensure_service_network", "confirmed", `"attempt":2`} {
		if !strings.Contains(output.String(), safeField) {
			t.Fatalf("lifecycle evidence omitted %q: %s", safeField, output.String())
		}
	}
	for _, forbidden := range []string{"credential", "argv", "output_data"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("lifecycle audit exposed %s: %s", forbidden, output.String())
		}
	}
}

func TestRecorderRejectsUnsafeMetadata(t *testing.T) {
	var output bytes.Buffer
	recorder := NewRecorder(slog.New(slog.NewJSONHandler(&output, nil)), "installation-1")
	recorder.Record(Event{Action: "execution_started\nsecret=value", ResourceID: "id with spaces", Outcome: "accepted"})
	if output.Len() != 0 {
		t.Fatalf("unsafe event was logged: %s", output.String())
	}
}

func TestRecorderRejectsMalformedAgentIdentity(t *testing.T) {
	recorder := NewRecorder(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), "installation-1")
	if recorder.RecordAgent(Event{Action: "event", RuntimeIncarnation: "bad incarnation", Sequence: 1}) {
		t.Fatal("malformed runtime incarnation was accepted")
	}
}
