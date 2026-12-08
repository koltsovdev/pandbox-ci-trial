package observability

import (
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// runtimeEvent decodes a runtime audit event exactly as the collector does.
func runtimeEvent(t *testing.T, raw string) Event {
	t.Helper()
	var event Event
	if err := json.Unmarshal([]byte(raw), &event); err != nil {
		t.Fatal(err)
	}
	return event
}

func gelfRecorder(t *testing.T, collected time.Time) (*Recorder, func() map[string]any) {
	t.Helper()
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { receiver.Close() })
	logger, exporter, err := NewLogging(LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(exporter.Close)
	recorder := NewRecorder(logger, "installation-1")
	recorder.now = func() time.Time { return collected }
	return recorder, func() map[string]any { return receiveGELF(t, receiver) }
}

func TestSnapshotProjectionReachesGELFAsFlatValidatedFields(t *testing.T) {
	captured := time.Date(2026, 11, 5, 0, 32, 41, 500000000, time.UTC)
	collected := captured.Add(9 * time.Minute) // a journal replay after a Manager restart
	recorder, receive := gelfRecorder(t, collected)
	event := runtimeEvent(t, `{"action":"diagnostic_snapshot_part","runtime_incarnation":"runtime-1","resource_type":"runtime","resource_id":"runtime-1","sequence":9,"reason":"periodic","outcome":"succeeded","occurred_at":"2026-11-05T00:32:42.100Z",
		"liveness":{"authority":"trusted_runtime","snapshot_id":"snapshot-1","part_index":0,"part_count":2,"checksum":"abc","snapshot_data":"e30=","captured_at":"2026-11-05T00:32:41.500Z",
		"engine_scope":"engine_host","engine_host_boot_id":"0aba1d77-a4e1-48c6-bf3b-c6fccb68f239","runtime_state_volume_filesystem":"ext4",
		"projection":{"sandbox_cpu_pressure_some_avg10":54.25,"control_cpu_pressure_full_avg10":41,"sandbox_memory_current_bytes":3100000000,"workloads_cpu_throttled_usec":0,
			"engine_host_memory_available_bytes":1024000,"engine_host_load1":4.5,"tick_lag_ms":101000,"sample_complete":1,
			"control_pids_current":-1,"sandbox_pids_current":null,"workloads_pids_current":"7","arbitrary_secret_bytes":5,"engine_host_cpu_count":1e30},
		"projection_unavailable":["control_memory_current_bytes","not_a_field"]}}`)
	event.SandboxID = "sandbox-1"
	if accepted, err := recorder.RecordAgentDurable(event); err != nil || !accepted {
		t.Fatalf("accept: %t %v", accepted, err)
	}
	m := receive()
	for key, want := range map[string]any{
		"_sandbox_id": "sandbox-1", "_event": "diagnostic_snapshot_part", "_part_index": float64(0),
		"_sandbox_cpu_pressure_some_avg10": 54.25, "_control_cpu_pressure_full_avg10": float64(41), "_sandbox_memory_current_bytes": float64(3100000000),
		"_workloads_cpu_throttled_usec": float64(0), "_engine_host_memory_available_bytes": float64(1024000), "_engine_host_load1": 4.5,
		"_tick_lag_ms": float64(101000), "_sample_complete": float64(1), "_engine_host_cpu_count": float64(9223372036854775807),
		"_engine_scope": "engine_host", "_engine_host_boot_id": "0aba1d77-a4e1-48c6-bf3b-c6fccb68f239", "_runtime_state_volume_filesystem": "ext4",
		"_projection_unavailable": "control_memory_current_bytes,control_pids_current,sandbox_pids_current,workloads_pids_current",
		"_captured_at":            "2026-11-05T00:32:41.5Z", "_collected_at": "2026-11-05T00:41:41.5Z", "_occurred_at": "2026-11-05T00:32:42.1Z",
	} {
		if m[key] != want {
			t.Errorf("%s = %#v, want %#v", key, m[key], want)
		}
	}
	for _, absent := range []string{"_control_pids_current", "_sandbox_pids_current", "_workloads_pids_current", "_arbitrary_secret_bytes", "_not_a_field", "_projection"} {
		if _, ok := m[absent]; ok {
			t.Errorf("%s must be absent (unavailable is never 0), got %#v", absent, m[absent])
		}
	}
	for key, value := range m {
		if strings.HasPrefix(key, "_projection") && key != "_projection_unavailable" {
			t.Errorf("projection was not flattened: %s=%v", key, value)
		}
	}
}

func TestUncoveredIntervalsReachGELF(t *testing.T) {
	recorder, receive := gelfRecorder(t, time.Date(2026, 11, 5, 1, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		raw, from, until string
		uncovered        float64
		periodic         any
	}{
		{`{"action":"diagnostic_sampling_gap","runtime_incarnation":"runtime-1","sequence":1,"reason":"sampling_gap","outcome":"detected","occurred_at":"2026-11-05T00:32:41.600Z","liveness":{"authority":"trusted_runtime","phase":"resource_sampling","uncovered_interval":"bounded","uncovered_from":"2026-11-05T00:30:55.900Z","uncovered_until":"2026-11-05T00:32:41.500Z","captured_at":"2026-11-05T00:32:41.500Z","projection":{"sandbox_cpu_pressure_some_avg10":54,"tick_lag_ms":100600}}}`,
			"2026-11-05T00:30:55.9Z", "2026-11-05T00:32:41.5Z", 105600, nil},
		{`{"action":"diagnostic_delivery_gap","runtime_incarnation":"runtime-1","sequence":2,"reason":"local_capacity","outcome":"dropped","occurred_at":"2026-11-05T00:40:00Z","liveness":{"authority":"trusted_runtime","phase":"retention","dropped_count":3,"source_sequence":10,"source_offset":12,"uncovered_interval":"bounded","uncovered_from":"2026-11-04T12:00:00Z","uncovered_until":"2026-11-04T12:00:10Z","dropped_periodic_count":3}}`,
			"2026-11-04T12:00:00Z", "2026-11-04T12:00:10Z", 10000, float64(3)},
	} {
		event := runtimeEvent(t, tc.raw)
		if accepted, err := recorder.RecordAgentDurable(event); err != nil || !accepted {
			t.Fatalf("accept: %t %v", accepted, err)
		}
		m := receive()
		if m["_uncovered_interval"] != "bounded" || m["_uncovered_from"] != tc.from || m["_uncovered_until"] != tc.until || m["_uncovered_ms"] != tc.uncovered || m["_dropped_periodic_count"] != tc.periodic {
			t.Fatalf("%s uncovered interval: %#v", event.Action, m)
		}
		if event.Action == "diagnostic_sampling_gap" && (m["_event"] != "diagnostic_sampling_gap" || m["_sandbox_cpu_pressure_some_avg10"] != float64(54) || m["_captured_at"] != "2026-11-05T00:32:41.5Z") {
			t.Fatalf("sampling gap lost the pressure after it: %#v", m)
		}
	}
	event := runtimeEvent(t, `{"action":"diagnostic_delivery_gap","runtime_incarnation":"runtime-1","sequence":3,"reason":"local_capacity","outcome":"dropped","occurred_at":"2026-11-05T00:41:00Z","liveness":{"authority":"trusted_runtime","phase":"retention","dropped_count":1,"uncovered_interval":"unavailable"}}`)
	recorder.RecordAgentDurable(event)
	if m := receive(); m["_uncovered_interval"] != "unavailable" || m["_uncovered_from"] != nil || m["_captured_at"] != "2026-11-05T00:41:00Z" {
		t.Fatalf("unknown interval must be explicit, source time falls back to occurred_at: %#v", m)
	}
}
