package session_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/koltsovdev/pandbox/internal/session"
)

func sandboxEvent(t *testing.T, receiver *net.UDPConn) map[string]any {
	t.Helper()
	for range 20 {
		_ = receiver.SetReadDeadline(time.Now().Add(3 * time.Second))
		packet := make([]byte, 65536)
		n, _, err := receiver.ReadFromUDP(packet)
		if err != nil {
			t.Fatal(err)
		}
		raw := packet[:n]
		if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
			reader, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			raw, err = io.ReadAll(reader)
			reader.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if bytes.Contains(raw, []byte("PRIVATE_CANARY")) {
			t.Fatal("secret reached GELF")
		}
		var event map[string]any
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		if event["_event"] == "sandbox_operation" {
			return event
		}
	}
	t.Fatal("sandbox event missing")
	return nil
}

func TestSandboxOperationsRealDockerClientToProductionGELF(t *testing.T) {
	var mode, removes, execs atomic.Int32
	lifecycle := session.NewLifecycle("sandbox", time.Now())
	lifecycle.Provision.Step = session.StepComplete
	lifecycle.NextAttemptAt = nil
	record := session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, ContainerID: "container", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "incarnation", Lifecycle: lifecycle}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("API-Version", "1.55")
		switch {
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"ID":"test-engine","OSType":"linux","Architecture":"arm64"}`))
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			_, _ = w.Write([]byte("OK"))
		case r.Method == "DELETE":
			removes.Add(1)
			if mode.Load() == 5 {
				mode.Store(6)
				connection, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				connection.Close()
				return
			}
			if mode.Load() == 3 {
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"message":"PRIVATE_CANARY volume in use"}`))
				return
			}
			w.WriteHeader(204)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			execs.Add(1)
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"message":"PRIVATE_CANARY forbidden"}`))
		case strings.HasSuffix(r.URL.Path, "/json"):
			if mode.Load() == 6 {
				w.WriteHeader(404)
				w.Write([]byte(`{"message":"No such container"}`))
				return
			}
			if mode.Load() == 0 {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"message":"PRIVATE_CANARY Docker unavailable"}`))
				return
			}
			installation := "test-installation"
			if mode.Load() == 1 {
				installation = "PRIVATE_CANARY"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "container", "State": map[string]any{"Running": true}, "Config": map[string]any{"Labels": map[string]string{
				"io.pandbox.managed": "true", "io.pandbox.installation-id": installation, "io.pandbox.session-id": record.ID, "io.pandbox.role": "workspace",
				"io.pandbox.operation-id": lifecycle.Provision.OperationID, "io.pandbox.spec-fingerprint": lifecycle.Provision.Spec.Fingerprint,
				"io.pandbox.runtime.protocol": appRuntime.AgentProtocolV1, "io.pandbox.runtime.contract": appRuntime.CurrentContractDigest(),
			}}})
		default:
			t.Errorf("unexpected Docker request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.55")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager", DeploymentID: "sandbox-diagnostics"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	rt, err := dockerRuntime.Open("test-installation", logger)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	repo := &diagnosticRepo{record: record}
	service, err := session.NewServiceWithLogger(repo, rt, diagnosticProvisioner{}, diagnosticImages{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := session.NewController(context.Background(), 1, repo, rt, rt, diagnosticProvisioner{}, diagnosticImages{}, session.DefaultControllerConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	controller.SetFacade(service)
	ctx := diagnostics.WithRequestID(context.Background(), "close-request")
	for index, test := range []struct{ operation, reason string }{{"docker_container_inspect", "container_inspect_failed"}, {"container_installation_validation", "installation_mismatch"}, {"docker_exec_create", "exec_create_failed"}} {
		mode.Store(int32(index))
		for range 3 {
			repo.record.Lifecycle.NextAttemptAt = nil
			if _, err := controller.DriveAccepted(context.Background(), record.ID); err != nil {
				t.Fatal(err)
			}
		}
		background := sandboxEvent(t, receiver)
		if background["_stage"] != string(session.StepObserveReady) || background["_failure_operation"] != test.operation || background["_request_id"] != "" || background["_operation_id"] != lifecycle.Provision.OperationID || background["_manager_generation"] != float64(1) {
			t.Fatalf("background correlation lost: %+v", background)
		}
		if index > 0 && background["_suppressed_count"] != float64(2) {
			t.Fatalf("retry metadata defeated coalescing: %+v", background)
		}
		for range 3 {
			if _, err := service.CloseCheck(ctx, "owner", record.ID); err == nil {
				t.Fatal("unavailable inspection succeeded")
			}
		}
		event := sandboxEvent(t, receiver)
		if event["_failure_operation"] != test.operation || event["_failure_reason"] != test.reason || event["_sandbox_id"] != record.ID || event["_request_id"] != "close-request" || event["_error_type"] == nil || event["_duration_ms"] == nil {
			t.Fatalf("incomplete diagnostic: %+v", event)
		}
		if index > 0 && event["_suppressed_count"] != float64(2) {
			t.Fatalf("identical failure was not coalesced: %+v", event)
		}
		t.Logf("close-check cause: operation=%v reason=%v class=%v status=%v", event["_failure_operation"], event["_failure_reason"], event["_docker_error_class"], event["_docker_http_status"])
	}
	// Force requires no guest bridge. A real Docker refusal keeps the durable
	// obligation pending; its correlation is exposed in the public projection.
	mode.Store(3)
	execsBefore := execs.Load()
	if _, err := service.Delete(context.Background(), "owner", record.ID, true); !errors.Is(err, session.ErrOperationPending) {
		t.Fatalf("blocked removal must remain accepted and pending: %v", err)
	}
	event := sandboxEvent(t, receiver)
	if event["_failure_operation"] != "docker_container_remove" || event["_docker_http_status"] != float64(409) || event["_retry_scheduled"] != true {
		t.Fatalf("deletion cause lost: %+v", event)
	}
	pending, err := service.Get(context.Background(), "owner", record.ID)
	if err != nil || pending.Status != session.StateDeleting || pending.DeletionError != "container_remove_failed" || pending.OperationID != event["_operation_id"] {
		t.Fatalf("pending projection=%+v err=%v", pending, err)
	}
	mode.Store(2)
	repo.record.Lifecycle.NextAttemptAt = nil
	_, err = service.Delete(context.Background(), "owner", record.ID, true)
	completed := repo.record
	if err != nil || completed.Status != session.StateDeleted || removes.Load() != 2 || execs.Load() != execsBefore {
		t.Fatalf("force deletion required guest runtime: status=%s removes=%d execs=%d err=%v", completed.Status, removes.Load(), execs.Load(), err)
	}
	recovery := sandboxEvent(t, receiver)
	if recovery["_outcome"] != "recovered" || recovery["_operation_id"] != event["_operation_id"] {
		t.Fatalf("cleanup recovery lost: %+v", recovery)
	}
	// Lost acknowledgement: the real Docker HTTP client observes EOF after
	// the removal was applied. Only authoritative readback can complete deletion.
	repo.record = record
	repo.record.Lifecycle = session.NewLifecycle(record.ID, time.Now())
	repo.record.Lifecycle.Provision.Step = session.StepComplete
	repo.record.Lifecycle.NextAttemptAt = nil
	mode.Store(5)
	_, lostErr := service.Delete(context.Background(), "owner", record.ID, true)
	if !errors.Is(lostErr, session.ErrOperationPending) {
		t.Fatalf("lost ACK should retain delete intent: %v", lostErr)
	}
	lostEvent := sandboxEvent(t, receiver)
	if lostEvent["_failure_operation"] != "docker_container_remove" {
		t.Fatalf("lost ACK origin missing: %+v", lostEvent)
	}
	repo.record.Lifecycle.NextAttemptAt = nil
	if _, err := service.Delete(context.Background(), "owner", record.ID, true); err != nil {
		t.Fatal(err)
	}
	if repo.record.Status != session.StateDeleted || removes.Load() != 3 {
		t.Fatalf("lost ACK did not recover by readback: %+v removals=%d", repo.record, removes.Load())
	}
	recoveredAck := sandboxEvent(t, receiver)
	if recoveredAck["_outcome"] != "recovered" || recoveredAck["_operation_id"] != lostEvent["_operation_id"] {
		t.Fatalf("lost ACK recovery correlation missing: %+v", recoveredAck)
	}
	// A late workspace discovered by durable name may have foreign metadata.
	// This provider refusal has no transport error; it still needs a correlated
	// diagnostic, and must never remove or adopt the observed resource.
	mode.Store(4)
	repo.record = record
	repo.record.Status = session.StateProvisioning
	repo.record.ContainerID = ""
	repo.record.Lifecycle = session.NewLifecycle(record.ID, time.Now())
	repo.record.Lifecycle.Provision.Spec.Fingerprint = strings.Repeat("a", 64)
	if _, err := service.Delete(context.Background(), "owner", record.ID, true); !errors.Is(err, session.ErrOperationPending) {
		t.Fatalf("identity refusal lost pending obligation: %v", err)
	}
	refusal := sandboxEvent(t, receiver)
	blocked, err := service.Get(context.Background(), "owner", record.ID)
	if err != nil || blocked.Status != session.StateFailed || blocked.DeletionError == "" || blocked.OperationID != refusal["_operation_id"] || refusal["_failure_operation"] != "delete_workspace_identity" || refusal["_resource_outcome"] != "identity_conflict" || refusal["_spec_mismatch"] != true || removes.Load() != 3 || execs.Load() != execsBefore {
		t.Fatalf("uncorrelated or unsafe metadata refusal: %+v event=%+v removes=%d err=%v", blocked, refusal, removes.Load(), err)
	}
	if refusal["_retry_scheduled"] != true || refusal["_next_attempt_at"] == nil {
		t.Fatalf("refusal reconciliation schedule lost: %+v", refusal)
	}
	if strings.Contains(local.String(), "PRIVATE_CANARY") {
		t.Fatal("secret reached local production handler")
	}
	if strings.Contains(local.String(), `"event":"docker_operation_failed"`) {
		t.Fatal("observed sandbox failures also emitted unbounded transport-hook errors")
	}
}

// Only persistence is a fixture; the public service, lifecycle state machine,
// Docker SDK and production logging/exporter execute unchanged.
type diagnosticRepo struct {
	session.Repository
	session.LifecycleRepository
	record session.Record
	files  map[string]appRuntime.DeletedFiles
}

func (r *diagnosticRepo) SessionByID(context.Context, string) (session.Record, error) {
	v := r.record
	v.Lifecycle = v.Lifecycle.Clone()
	return v, nil
}
func (r *diagnosticRepo) RequestSessionDeletion(_ context.Context, id, operation string, opts session.DeleteOptions, now time.Time) (session.LifecycleWriteOutcome, error) {
	force := opts.Forced()
	if r.record.Lifecycle.Delete == nil {
		r.record.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: operation, Force: force}
	}
	r.record.Lifecycle.Revision++
	return session.LifecycleApplied, nil
}
func (*diagnosticRepo) RequestServiceRetry(context.Context, string, string, string, int64, time.Time) (session.Record, error) {
	return session.Record{}, session.ErrNotFound
}
func (r *diagnosticRepo) ClaimSessionLifecycle(_ context.Context, id string, revision, generation int64, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	if revision != r.record.Lifecycle.Revision {
		return r.record, session.LifecycleConflict, nil
	}
	r.record.Lifecycle.OwnerGeneration = generation
	r.record.Lifecycle.Revision++
	return r.record, session.LifecycleApplied, nil
}
func (r *diagnosticRepo) CommitSessionLifecycle(_ context.Context, id string, revision, generation int64, operation string, p session.LifecyclePatch, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	if revision != r.record.Lifecycle.Revision || generation != r.record.Lifecycle.OwnerGeneration {
		return r.record, session.LifecycleConflict, nil
	}
	r.record.Lifecycle = p.Lifecycle.Clone()
	r.record.Lifecycle.Revision = revision + 1
	r.record.UpdatedAt = now
	if p.Status != nil {
		r.record.Status = *p.Status
	}
	if p.CleanupPending != nil {
		r.record.CleanupPending = *p.CleanupPending
	}
	if p.Failure != nil {
		r.record.Failure = *p.Failure
	}
	if p.RuntimeReachable != nil {
		r.record.RuntimeReachable = *p.RuntimeReachable
	}
	return r.record, session.LifecycleApplied, nil
}

type diagnosticProvisioner struct{}

func (diagnosticProvisioner) Prepare(context.Context, session.Record) error { return nil }

type diagnosticImages struct{}

func (diagnosticImages) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "image", nil, nil
}

func (r *diagnosticRepo) RetainDeletedFiles(_ context.Context, record appRuntime.DeletedFiles) (appRuntime.DeletedFiles, error) {
	if r.files == nil {
		r.files = make(map[string]appRuntime.DeletedFiles)
	}
	if saved, ok := r.files[record.ID]; ok {
		return saved, nil
	}
	r.files[record.ID] = record
	return record, nil
}
func (r *diagnosticRepo) ListDeletedFiles(_ context.Context, installation string) ([]appRuntime.DeletedFiles, error) {
	var records []appRuntime.DeletedFiles
	for _, record := range r.files {
		if record.InstallationID == installation {
			records = append(records, record)
		}
	}
	return records, nil
}
func (r *diagnosticRepo) ForgetDeletedFiles(_ context.Context, id string) error {
	delete(r.files, id)
	return nil
}

func (r *diagnosticRepo) ConfirmDeletedFiles(_ context.Context, id string, now time.Time) (appRuntime.DeletedFiles, error) {
	record, ok := r.files[id]
	if !ok {
		return appRuntime.DeletedFiles{}, nil
	}
	if !record.DeletionConfirmed {
		record.DeletionConfirmed = true
		record.DeletedAt = now
		record.ExpiresAt = now.Add(24 * time.Hour)
		r.files[id] = record
	}
	return record, nil
}
