package observability

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestServiceHealthTimeoutAuditCarriesTheBoundedDiagnosis(t *testing.T) {
	var output bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	readinessExit := 1
	service := &session.ServiceObservation{ID: "mongo", Image: "docker.io/library/mongo@sha256:abc", Version: "8.0.34", Mode: "replica_set", Diagnosis: appRuntime.ServiceDiagnosis{
		ContainerState: "running", RestartCount: 3, ReadinessExit: &readinessExit,
		ReadinessOutput: "MongoServerError: no replset config\nhas been received\x1b[0m",
		LogTail:         []string{"l1", "l2", "l3", "l4", "l5", "l6 " + strings.Repeat("x", 600)},
	}}
	NewRecorder(logger, "installation-1").ObserveLifecycle(session.LifecycleObservation{Action: "provisioning_failed", SessionID: "sandbox-1", OperationID: "provision-sandbox-1", Step: "observe_service", Reason: "service_health_timeout", Outcome: "failed", Service: service})
	var fields map[string]any
	if err := json.Unmarshal(output.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"reason_code": "service_health_timeout", "service_id": "mongo", "service_image": "docker.io/library/mongo@sha256:abc", "service_version": "8.0.34", "service_mode": "replica_set",
		"container_state": "running", "container_restart_count": float64(3), "readiness_exit_code": float64(1),
		"readiness_output":   "MongoServerError: no replset config has been received [0m",
		"container_log_tail": "l2\nl3\nl4\nl5\nl6 " + strings.Repeat("x", serviceTextLimit-len("l6 ")),
	} {
		if fields[key] != want {
			t.Errorf("%s = %#v, want %#v", key, fields[key], want)
		}
	}
	if _, ok := fields["container_exit_code"]; ok {
		t.Fatalf("a running container reported an exit code: %s", output.String())
	}
}

func TestLifecycleEventsWithoutAServiceCarryNoServiceFields(t *testing.T) {
	var output bytes.Buffer
	logger, exporter, err := NewLogging(LoggingConfig{}, &output)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	NewRecorder(logger, "installation-1").ObserveLifecycle(session.LifecycleObservation{Action: "provisioning_failed", SessionID: "sandbox-1", Reason: "provisioning_deadline_exceeded", Outcome: "failed"})
	if strings.Contains(output.String(), "service_id") || strings.Contains(output.String(), "readiness_output") {
		t.Fatalf("unrelated failure carries service fields: %s", output.String())
	}
}
