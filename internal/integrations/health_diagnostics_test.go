package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type healthLogEntry struct {
	Event          string    `json:"event"`
	Level          string    `json:"level"`
	State          string    `json:"state"`
	Reason         string    `json:"reason_code"`
	PreviousState  string    `json:"previous_state"`
	PreviousReason string    `json:"previous_reason_code"`
	Class          string    `json:"failure_class"`
	RuntimeCode    string    `json:"runtime_error_code"`
	Retryable      bool      `json:"retryable"`
	Confirmed      time.Time `json:"confirmed_at"`
	Generation     string    `json:"connection_generation"`
	Revision       int64     `json:"persisted_connection_revision"`
}

func healthLogEntries(t *testing.T, logs *bytes.Buffer) []healthLogEntry {
	t.Helper()
	var events []healthLogEntry
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	for decoder.More() {
		var event healthLogEntry
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "codex_connection_health_transition" {
			events = append(events, event)
		}
	}
	return events
}

type timedOutHealthRuntime struct {
	*agentStatusRuntime
	boundary string
	hang     atomic.Bool
}

func (r *timedOutHealthRuntime) Inspect(ctx context.Context, id string) (appRuntime.Sandbox, error) {
	if r.boundary == "inspect" && r.hang.Load() {
		<-ctx.Done()
		return appRuntime.Sandbox{}, ctx.Err()
	}
	return r.agentStatusRuntime.Inspect(ctx, id)
}

func (r *timedOutHealthRuntime) OpenAgent(ctx context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.boundary == "open" && r.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.agentStatusRuntime.OpenAgent(ctx, expected)
}

func TestBackgroundCodexProbeTimeoutLeavesTimeToConfirmOutage(t *testing.T) {
	for _, boundary := range []string{"inspect", "open"} {
		t.Run(boundary, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				metadata, runtime := healthyCodexHealthFixture()
				rt := &timedOutHealthRuntime{agentStatusRuntime: runtime, boundary: boundary}
				service, _, logs := diagnosticService(t, rt)
				reserveLifecycleRegression(t, service, metadata)
				service.StartCoordinator()
				defer stopHealthCoordinator(t, service)
				healthy := readCodexHealth(t, service, "connected", "")

				rt.hang.Store(true)
				time.Sleep(12 * time.Second)
				failed := readCodexHealth(t, service, "unavailable", "owner_unavailable")
				time.Sleep(10 * time.Second)
				repeated := readCodexHealth(t, service, "unavailable", "owner_unavailable")
				if failed.Revision <= healthy.Revision || repeated.Revision <= failed.Revision {
					t.Fatalf("expected both timed-out probes to commit, revisions %d -> %d -> %d", healthy.Revision, failed.Revision, repeated.Revision)
				}
				rt.hang.Store(false)
				time.Sleep(12 * time.Second)
				recovered := readCodexHealth(t, service, "connected", "")
				entries := healthLogEntries(t, logs)
				if len(entries) != 2 || entries[0].Level != "WARN" || entries[0].Class != "deadline_exceeded" || entries[0].Revision != failed.Revision || entries[1].Level != "INFO" || entries[1].State != "connected" || entries[1].Revision <= repeated.Revision || entries[1].Revision > recovered.Revision {
					t.Fatalf("timed-out background observations = %+v", entries)
				}
			})
		})
	}
}

func healthyCodexHealthFixture() (codexConnectionMetadata, *agentStatusRuntime) {
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	metadata.Acceptance = codexAcceptanceAccepted
	lifetime := time.Now().Add(time.Hour)
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire(metadata.Generation, lifetime, lifetime)}
	return metadata, runtime
}

func TestCodexManagerClaimWaitsForAHealthObservation(t *testing.T) {
	for _, failure := range []error{nil, io.ErrUnexpectedEOF} {
		name := "healthy first probe"
		if failure != nil {
			name = "failed first probe"
		}
		t.Run(name, func(t *testing.T) {
			metadata, agent := healthyCodexHealthFixture()
			expired, access := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
			metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "connected", FreshUntil: &expired, AccessExpiresAt: &access}}
			runtime := &diagnosticReadRuntime{agentStatusRuntime: agent, failure: failure}
			service, _, logs := diagnosticService(t, runtime)
			reserveLifecycleRegression(t, service, metadata)
			if err := service.SetManagerGeneration(metadata.ManagerGeneration + 1); err != nil {
				t.Fatal(err)
			}
			if err := service.drainCodexConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(t.Context(), "owner")
			if err != nil || status.Codex.Revision != metadata.Revision+2 {
				t.Fatalf("expected both claim and probe to commit: %+v, %v", status.Codex, err)
			}
			events := healthLogEntries(t, logs)
			if failure == nil {
				if status.Codex.State != "connected" || len(events) != 0 {
					t.Fatalf("healthy claim produced an incident: %+v, %+v", status.Codex, events)
				}
				return
			}
			if len(events) != 1 || events[0].Level != "WARN" || events[0].Reason != "owner_unavailable" || events[0].Class != "runtime_transport_closed" || events[0].Revision != status.Codex.Revision {
				t.Fatalf("invalid first outage observation: %+v, %+v", status.Codex, events)
			}
		})
	}
}

func stopHealthCoordinator(t *testing.T, service *Service) {
	t.Helper()
	if err := service.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
}

func readCodexHealth(t *testing.T, service *Service, state, reason string) CodexConnectionStatus {
	t.Helper()
	synctest.Wait()
	status, err := service.Status(t.Context(), "owner")
	if err != nil || status.Codex.State != state || status.Codex.Reason != reason {
		t.Fatalf("workspace status = %+v, err = %v", status.Codex, err)
	}
	return status.Codex
}

func TestConfirmedCodexOutageAfterLostWriteReply(t *testing.T) {
	metadata, healthy := healthyCodexHealthFixture()
	runtime := &diagnosticReadRuntime{agentStatusRuntime: healthy}
	service, repo, logs := diagnosticService(t, runtime)
	reserveLifecycleRegression(t, service, metadata)
	if err := service.reconcileCodexConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	runtime.failure = io.ErrUnexpectedEOF
	repo.loseNextReply = true
	if err := service.reconcileCodexConnection(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("lost write reply: %v", err)
	}
	stored, err := service.connections.load(t.Context(), "owner")
	if err != nil || stored.Metadata.Health == nil || stored.Metadata.Health.Status.State != "unavailable" || len(healthLogEntries(t, logs)) != 0 {
		t.Fatalf("write was applied without a confirmed reply: %+v %v", stored.Metadata, err)
	}
	for range 2 {
		if err := service.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	runtime.failure = nil
	if err := service.reconcileCodexConnection(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries := healthLogEntries(t, logs)
	if len(entries) != 2 || entries[0].Level != "WARN" || entries[0].Class != "runtime_transport_closed" || entries[0].Revision != stored.Metadata.Revision+1 || entries[1].Level != "INFO" {
		t.Fatalf("health observations after lost reply = %+v", entries)
	}
}

func TestCodexRecoveryConfirmationRequiresFreshHealth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		metadata, healthy := healthyCodexHealthFixture()
		metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "unavailable", Reason: "owner_unavailable"}}
		service, repo, logs := diagnosticService(t, healthy)
		reserveLifecycleRegression(t, service, metadata)
		fresh := healthy.status
		healthy.status = codexConnectionStatusWire(metadata.Generation, time.Now().Add(time.Second), time.Now().Add(time.Hour))
		repo.beforeReplace = func() { time.Sleep(2 * time.Second) }
		if err := service.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
		readCodexHealth(t, service, "unavailable", "verification_stale")
		if events := healthLogEntries(t, logs); len(events) != 0 {
			t.Fatalf("expired verification ended the outage: %+v", events)
		}
		healthy.status, repo.beforeReplace = fresh, nil
		if err := service.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
		status := readCodexHealth(t, service, "connected", "")
		events := healthLogEntries(t, logs)
		if len(events) != 1 || events[0].Level != "INFO" || events[0].Revision != status.Revision {
			t.Fatalf("fresh recovery observations = %+v", events)
		}
	})
}

func TestConfirmedCodexHealthDistinguishesRuntimeRejectionFromUnrelatedResponse(t *testing.T) {
	for _, test := range []struct {
		name, class, code string
		id                string
	}{
		{name: "runtime rejection", class: "runtime_rejected", code: "unsupported_operation"},
		{name: "unrelated response", class: "response_request_mismatch", id: "another-request"},
	} {
		t.Run(test.name, func(t *testing.T) {
			metadata, runtime := healthyCodexHealthFixture()
			service, _, logs := diagnosticService(t, runtime)
			reserveLifecycleRegression(t, service, metadata)
			if err := service.reconcileCodexConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			runtime.status = map[string]any{"type": "error", "code": "unsupported_operation", "retryable": true, "message": "PRIVATE_PROVIDER_PAYLOAD"}
			if test.id != "" {
				runtime.status["request_id"] = test.id
			}
			if err := service.reconcileCodexConnection(t.Context()); err != nil {
				t.Fatal(err)
			}
			entries := healthLogEntries(t, logs)
			if len(entries) != 1 || entries[0].Class != test.class || entries[0].RuntimeCode != test.code || entries[0].Retryable != (test.code != "") || strings.Contains(logs.String(), "PRIVATE_PROVIDER_PAYLOAD") {
				t.Fatalf("protocol failure observations = %+v", entries)
			}
		})
	}
}

func TestBackgroundCodexOutageAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		metadata, healthy := healthyCodexHealthFixture()
		now := time.Now()
		runtime := &diagnosticReadRuntime{agentStatusRuntime: healthy}
		service, _, logs := diagnosticService(t, runtime)
		reserveLifecycleRegression(t, service, metadata)
		changed, stopWatching := service.watchWorkspaceChanges("owner")
		defer stopWatching()
		service.StartCoordinator()
		defer stopHealthCoordinator(t, service)
		setFailure := func(failure error) {
			service.coordinatorRunMu.Lock()
			defer service.coordinatorRunMu.Unlock()
			runtime.failure = failure
		}
		checkProjection := func(state, reason string) int64 {
			t.Helper()
			status := readCodexHealth(t, service, state, reason)
			select {
			case <-changed:
			default:
				t.Fatal("workspace was not notified of persisted health")
			}
			return status.Revision
		}
		checkProjection("connected", "")

		setFailure(fmt.Errorf("PRIVATE_AUTH_TOKEN: %w", io.ErrUnexpectedEOF))
		time.Sleep(500 * time.Millisecond)
		failedRevision := checkProjection("unavailable", "owner_unavailable")
		// Ordinary diagnostics can repeat after their quiet period. The alert
		// is tied to the durable state, even across those repeated observations.
		time.Sleep(time.Minute)
		if repeated := checkProjection("unavailable", "owner_unavailable"); repeated <= failedRevision {
			t.Fatalf("repeated observation was not committed: %d <= %d", repeated, failedRevision)
		}
		setFailure(nil)
		time.Sleep(500 * time.Millisecond)
		recoveredRevision := checkProjection("connected", "")
		if runtime.lastRequestType != "codex.auth.status" {
			t.Fatalf("background check sent %q", runtime.lastRequestType)
		}

		events := healthLogEntries(t, logs)
		if strings.Contains(logs.String(), "PRIVATE_AUTH_TOKEN") {
			t.Fatal("raw transport error was logged")
		}
		if len(events) != 2 {
			t.Fatalf("expected exactly one outage and one recovery, got %+v", events)
		}
		failed, recovered := events[0], events[1]
		if failed.Level != "WARN" || failed.State != "unavailable" || failed.Reason != "owner_unavailable" || failed.Class != "runtime_transport_closed" || failed.Generation != metadata.Generation || failed.Revision != failedRevision || failed.Confirmed.Before(now) {
			t.Fatalf("outage record = %+v", failed)
		}
		if recovered.Level != "INFO" || recovered.State != "connected" || recovered.PreviousReason != failed.Reason || recovered.Generation != failed.Generation || recovered.Revision != recoveredRevision || !recovered.Confirmed.After(failed.Confirmed) {
			t.Fatalf("recovery record = %+v", recovered)
		}
		t.Logf("confirmed outage: %+v; confirmed recovery: %+v", failed, recovered)
	})
}

func TestRestartedCodexOwnerKeepsOutageOpenUntilConnected(t *testing.T) {
	service, runtime := restartedOwnerFixture(t, nil)
	var logs bytes.Buffer
	service.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	healthy := runtime.status
	runtime.incarnation = "before-restart"
	step := func(state, reason string) string {
		t.Helper()
		if err := service.reconcileCodexConnection(t.Context()); err != nil {
			t.Fatal(err)
		}
		status, err := service.Status(t.Context(), "owner")
		if err != nil || status.Codex.State != state || status.Codex.Reason != reason {
			t.Fatalf("status = %+v, err = %v", status.Codex, err)
		}
		return status.Codex.Generation
	}
	generation := step("connected", "")
	wireState := func(state, reason string) map[string]any {
		return map[string]any{"status": map[string]any{"state": state, "reason": reason, "generation": generation}}
	}
	runtime.incarnation, runtime.unpinned = "after-restart", io.ErrUnexpectedEOF
	step("unavailable", "owner_unavailable")
	runtime.unpinned = nil
	runtime.status = wireState("checking", "awaiting_verification")
	step("checking", "awaiting_verification")
	runtime.status = wireState("unavailable", "verification_unavailable")
	step("unavailable", "verification_unavailable")
	runtime.status = wireState("checking", "awaiting_verification")
	step("checking", "awaiting_verification")
	runtime.status = healthy
	step("connected", "")
	events := healthLogEntries(t, &logs)
	if len(events) != 2 || events[0].Level != "WARN" || events[0].Class != "runtime_transport_closed" || events[1].Level != "INFO" || events[1].State != "connected" || events[1].PreviousState != "unavailable" || events[1].PreviousReason != "owner_unavailable" {
		t.Fatalf("restart observations = %+v", events)
	}
}

func TestBackgroundCodexHealthLosesCASAfterDisconnect(t *testing.T) {
	metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
	metadata.Acceptance = codexAcceptanceAccepted
	metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: "unavailable", Reason: "owner_unavailable"}}
	now := time.Now()
	runtime := &agentStatusRuntime{fakeRuntime: &fakeRuntime{}, status: codexConnectionStatusWire(metadata.Generation, now.Add(time.Minute), now.Add(time.Hour))}
	service, _, logs := diagnosticService(t, runtime)
	reserveLifecycleRegression(t, service, metadata)
	changed, stopWatching := service.watchWorkspaceChanges("owner")
	defer stopWatching()
	disconnected := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	runtime.onReceive = func() {
		runtime.onReceive = nil
		go func() { disconnected <- service.Disconnect(ctx, "owner", "codex") }()
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatal("Disconnect did not commit while the owner read was in flight")
		}
	}
	func() {
		// Hold the same lock as drainCodexConnection so cleanup cannot run
		// until the stale health write has had its chance to race Disconnect.
		service.coordinatorRunMu.Lock()
		defer service.coordinatorRunMu.Unlock()
		if err := service.reconcileCodexConnection(t.Context()); !errors.Is(err, errCodexLifecycleChanged) {
			t.Fatalf("stale reconcile returned %v", err)
		}
		stored, err := service.connections.load(t.Context(), "owner")
		if err != nil || stored.Metadata.Phase != connectionClosing || stored.Metadata.Health == nil || stored.Metadata.Health.Status.State != "unavailable" {
			t.Fatalf("stale read changed the closing record: %+v, %v", stored.Metadata, err)
		}
	}()
	if err := <-disconnected; err != nil {
		t.Fatalf("Disconnect failed: %v", err)
	}
	if err := service.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if events := healthLogEntries(t, logs); len(events) != 0 {
		t.Fatalf("Disconnect and a stale read logged a health transition: %+v", events)
	}
}
