package integrations

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

func diagnosticLogger(t *testing.T, deployment string) (*slog.Logger, *net.UDPConn) {
	t.Helper()
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { receiver.Close() })
	var local bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager", DeploymentID: deployment}, &local)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The sender can still log a write failure until Close returns.
		exporter.Close()
		logs := local.String()
		if strings.Contains(logs, "PRIVATE_CANARY") {
			t.Error("secret reached local logs")
		}
		if t.Failed() {
			// Report only fixed exporter signals. Never print the log itself.
			for _, reason := range []string{"queue_full", "connection_unavailable", "write_failed"} {
				t.Logf("local exporter %s=%t", reason, strings.Contains(logs, `"reason_code":"`+reason+`"`))
			}
		}
	})
	return logger, receiver
}

type expectedDiagnostic struct {
	event, stage, step string
}

func receiveDiagnosticEvent(t *testing.T, receiver *net.UDPConn, want expectedDiagnostic) map[string]any {
	t.Helper()
	if err := receiver.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	packet := make([]byte, 65536)
	for range 20 {
		n, _, err := receiver.ReadFromUDP(packet)
		if err != nil {
			t.Fatalf("waiting for %s stage=%q step=%s: %v", want.event, want.stage, want.step, err)
		}
		raw := packet[:n]
		if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
			reader, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			raw, err = io.ReadAll(reader)
			_ = reader.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(string(raw), "PRIVATE_CANARY") {
			t.Fatal("secret reached serialized GELF")
		}
		var event map[string]any
		if json.Unmarshal(raw, &event) != nil {
			t.Fatal("invalid GELF")
		}
		if event["_event"] == want.event && (want.stage == "" || event["_stage"] == want.stage) {
			return event
		}
	}
	t.Fatalf("missing %s stage=%q step=%s after 20 packets", want.event, want.stage, want.step)
	return nil
}

func TestOwnerReadRealDockerClientToProductionGELF(t *testing.T) {
	// Only the Docker API boundary is injected. The production Docker client,
	// Inspect/OpenAgent, owner read, sanitizer, queue and GELF writer all run.
	var mode atomic.Int32
	var restartOpens atomic.Int32
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	metadata.ContainerID = "owner-container"
	metadata.RuntimeIncarnation = "before-restart"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("API-Version", "1.55")
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			_, _ = w.Write([]byte("OK"))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/exec") {
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "bridge-exec"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/start") {
			connection, stream, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer connection.Close()
			if mode.Load() == 3 && restartOpens.Add(1) == 1 {
				var frame bytes.Buffer
				err := runtimewire.WriteFrame(&frame, map[string]string{
					"type": "agent_hello", "installation_id": "test-installation", "session_id": metadata.SessionID,
					"role": "login", "incarnation": "after-restart", "protocol": appRuntime.AgentProtocolV1,
					"contract": appRuntime.ContractDigestForRole(appRuntime.RoleLogin),
				})
				if err != nil {
					t.Error(err)
					return
				}
				var header [8]byte
				header[0] = 1 // Docker multiplexed stdout.
				binary.BigEndian.PutUint32(header[4:], uint32(frame.Len()))
				_, _ = stream.WriteString("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
				_, _ = stream.Write(header[:])
				_, _ = stream.Write(frame.Bytes())
				if err := stream.Flush(); err != nil {
					t.Error(err)
				}
			}
			// Without a response, the Docker client encounters a transport error.
			return
		}
		if strings.HasSuffix(r.URL.Path, "/exec/bridge-exec/json") {
			_, _ = w.Write([]byte(`{"Running":false}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/json") {
			if mode.Load() >= 2 {
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": metadata.ContainerID, "Image": metadata.Image, "State": map[string]any{"Running": true}, "Config": map[string]any{"Labels": map[string]string{
					"io.pandbox.managed": "true", "io.pandbox.installation-id": "test-installation", "io.pandbox.session-id": metadata.SessionID, "io.pandbox.role": "login", "io.pandbox.operation-id": metadata.OperationID, "io.pandbox.spec-fingerprint": metadata.SpecFingerprint,
					"io.pandbox.runtime.protocol": appRuntime.AgentProtocolV1, "io.pandbox.runtime.contract": appRuntime.ContractDigestForRole(appRuntime.RoleLogin),
				}}})
				return
			}
			if mode.Load() == 0 {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"message":"PRIVATE_CANARY https://user:PRIVATE_CANARY@host?token=PRIVATE_CANARY"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "owner-container", "Config": map[string]any{"Labels": map[string]string{"io.pandbox.managed": "true", "io.pandbox.installation-id": "PRIVATE_CANARY"}}})
			return
		}
		t.Errorf("unexpected Docker request %s", r.URL.Path)
		w.WriteHeader(500)
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.55")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	logger, receiver := diagnosticLogger(t, "diagnostic-fixture")
	realRuntime, err := dockerRuntime.Open("test-installation", logger)
	if err != nil {
		t.Fatal(err)
	}
	defer realRuntime.Close()
	// Other Docker callers retain their existing operational response logging.
	if _, err := realRuntime.Inspect(context.Background(), "owner-container"); err == nil {
		t.Fatal("expected inspection failure")
	}
	responseEvent := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "docker_operation_failed", step: "inspect"})
	if responseEvent["_http_status"] != float64(503) {
		t.Fatal("unrelated Docker logging changed")
	}

	service, _, _ := diagnosticService(t, realRuntime)
	service.logger = logger
	if err := service.SetManagerGeneration(17); err != nil {
		t.Fatal(err)
	}
	// A background read has no HTTP request ID; other correlation survives.
	status := service.requestCodexOwnerStatus(context.Background(), metadata, false)
	if status.State != "unavailable" {
		t.Fatal("authorization behavior changed")
	}
	first := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_read", stage: "complete", step: "first read"})
	for key, want := range map[string]any{"_failure_operation": "docker_container_inspect", "_failure_reason": "container_inspect_failed", "_docker_error_class": "unavailable", "_docker_http_status": float64(503), "_connection_generation": metadata.Generation, "_container_id": metadata.ContainerID, "_manager_generation": float64(17), "_operation_id": metadata.OperationID, "_http_request_id": "", "_suppressed_count": float64(0)} {
		if first[key] != want {
			t.Fatalf("%s=%v want=%v", key, first[key], want)
		}
	}
	causes := diagnosticCauses(t, first)
	if first["_build_commit"] == nil || len(causes) < 2 || causes[1]["error_type"] == nil {
		t.Fatal("build/cause metadata lost")
	}
	// Identical reads are coalesced, even with different elapsed durations.
	for range 3 {
		service.requestCodexOwnerStatus(context.Background(), metadata, false)
	}
	mode.Store(1)
	service.requestCodexOwnerStatus(context.Background(), metadata, false)
	changed := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_read", stage: "complete", step: "installation mismatch"})
	if changed["_failure_operation"] != "container_installation_validation" || changed["_failure_reason"] != "installation_mismatch" || changed["_suppressed_count"] != float64(3) {
		t.Fatalf("distinct failure was suppressed: %v", changed)
	}
	// A failed attachment must not inherit ExecCreate's successful HTTP 201.
	mode.Store(2)
	service.requestCodexOwnerStatus(context.Background(), metadata, false)
	attachment := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_read", stage: "complete", step: "attachment"})
	if attachment["_failure_operation"] != "docker_exec_attach" || attachment["_docker_http_status"] != nil {
		t.Fatalf("attachment transport failure inherited an unrelated HTTP response: %v", attachment)
	}
	// If the pinned hello mismatches and the retry without the pin fails at
	// another boundary, both pieces of evidence should reach the exporter.
	mode.Store(3)
	if status := service.requestCodexOwnerStatus(t.Context(), metadata, false); status.Reason != "owner_unavailable" {
		t.Fatalf("retry failure changed status: %+v", status)
	}
	pinned := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_read", stage: "bridge_open_pinned", step: "pinned hello"})
	if pinned["_failure_operation"] != "runtime_hello_identity" || pinned["_hello_incarnation_mismatch"] != true || pinned["_hello_session_mismatch"] != false || pinned["_failure_class"] != "owner_identity_mismatch" {
		t.Fatalf("pinned hello evidence missing: %v", pinned)
	}
	retry := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_read", stage: "complete", step: "retry"})
	if retry["_failure_operation"] != "docker_exec_attach" || retry["_failure_class"] != "runtime_transport_closed" {
		t.Fatalf("retry transport failure classification was lost: %v", retry)
	}
	// Use the existing successful auth-status fixture after the external fault.
	healthy := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire(metadata.Generation, time.Now().Add(time.Minute), time.Now().Add(time.Hour))}
	service.agentRuntime = healthy
	if got := service.requestCodexOwnerStatus(context.Background(), metadata, false); got.State != "connected" {
		t.Fatalf("recovery state=%s", got.State)
	}
	recovered := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_read", stage: "complete", step: "recovered"})
	if recovered["_state"] != "connected" || recovered["_failure_operation"] != nil || recovered["_previous_observation"] == "" {
		t.Fatalf("recovery not exported: %v", recovered)
	}
	t.Logf("actual Docker HTTP %v/%v -> %v/%v -> %v", first["_failure_operation"], first["_docker_http_status"], changed["_failure_operation"], changed["_failure_reason"], recovered["_state"])
}

func diagnosticCauses(t *testing.T, event map[string]any) []map[string]any {
	t.Helper()
	var chain struct{ Causes []map[string]any }
	packed, _ := event["_cause_chain"].(string)
	if err := json.Unmarshal([]byte(packed), &chain); err != nil {
		t.Fatalf("invalid GELF cause_chain: %v", err)
	}
	return chain.Causes
}

func TestOwnerFailureCoalescingIgnoresOnlyVolatileMetadata(t *testing.T) {
	root := io.EOF
	first := diagnostics.At("docker_exec_attach", "exec_attach_failed", time.Now(), root)
	second := diagnostics.At("docker_exec_create", "exec_create_failed", time.Now(), root)
	if connectionFailureSignature(first) == connectionFailureSignature(second) {
		t.Fatal("different operations coalesced")
	}
	changedReason := diagnostics.At("docker_exec_attach", "attach_other_reason", time.Now(), root)
	if connectionFailureSignature(first) == connectionFailureSignature(changedReason) {
		t.Fatal("different reasons coalesced")
	}
}

func TestRecoveryFailureAndCompletionSurviveProductionGELF(t *testing.T) {
	logger, receiver := diagnosticLogger(t, "recovery-fixture")
	s, _, _ := newRecoveryFixture(t, "")
	s.logger = logger
	if err := s.reconcileCodexConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored, _ := s.connections.load(t.Context(), "owner")
	for _, step := range []string{"home_inspect", "predecessor_stop"} {
		failure := diagnostics.At(step, "docker_transport_unavailable", time.Now(), errors.New("PRIVATE_CANARY credential value"), slog.Int("docker_http_status", 503))
		if err := s.recoveryFailure(t.Context(), "owner", stored, "predecessor_stop_unconfirmed", failure); err != nil {
			t.Fatal(err)
		}
		event := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_recovery", step: step})
		if event["_failure_operation"] != step || event["_failure_reason"] != "docker_transport_unavailable" || event["_docker_http_status"] != float64(503) || event["_connection_generation"] != stored.Metadata.Generation || event["_operation_id"] != stored.Metadata.OperationID || event["_predecessor_container_id"] != "old-owner" {
			t.Fatal("recovery evidence lost", event)
		}
		// Identical retries are coalesced; a different boundary is emitted above.
		if err := s.recoveryFailure(t.Context(), "owner", stored, "predecessor_stop_unconfirmed", failure); err != nil {
			t.Fatal(err)
		}
	}
	s.connectionObservation(t.Context(), "owner:recovery", "codex_owner_recovery", "activated", []slog.Attr{slog.String("outcome", "activated"), slog.String("connection_generation", stored.Metadata.Generation)}, nil)
	event := receiveDiagnosticEvent(t, receiver, expectedDiagnostic{event: "codex_owner_recovery", step: "activated"})
	if event["_outcome"] != "activated" || event["_suppressed_count"].(float64) < 1 {
		t.Fatal("recovery did not end suppression", event)
	}
}
