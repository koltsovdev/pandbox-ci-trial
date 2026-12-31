package observability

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
	"github.com/koltsovdev/pandbox/internal/session"
)

type collectorRuntime struct {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
	sandboxes []appRuntime.Sandbox
	response  map[string]any
}

type collectorFrozenSession struct{ record session.Record }

func (r collectorFrozenSession) SessionByID(context.Context, string) (session.Record, error) {
	return r.record, nil
}

type collectorDynamicRuntime struct {
	appRuntime.SandboxRuntime
	appRuntime.AgentRuntime
	sandboxes []appRuntime.Sandbox
	open      func(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error)
}

func (r collectorDynamicRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return r.sandboxes, nil
}

func (r collectorDynamicRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return r.open(ctx, sandbox)
}

type collectorDynamicBridge struct {
	request  map[string]any
	reply    func(map[string]any) map[string]any
	identity appRuntime.AgentIdentity
}

func (b *collectorDynamicBridge) Identity() appRuntime.AgentIdentity {
	return b.identity
}
func (b *collectorDynamicBridge) Close() error { return nil }
func (b *collectorDynamicBridge) Send(_ context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	return json.Unmarshal(encoded, &b.request)
}
func (b *collectorDynamicBridge) Receive(_ context.Context, value any) error {
	response := b.reply(b.request)
	response["type"] = "runtime.diagnostics.result"
	response["request_id"] = b.request["request_id"]
	encoded, _ := json.Marshal(response)
	return json.Unmarshal(encoded, value)
}

type collectorHangingBridge struct{ identity appRuntime.AgentIdentity }

func (b *collectorHangingBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (*collectorHangingBridge) Close() error                         { return nil }
func (*collectorHangingBridge) Send(context.Context, any) error      { return nil }
func (*collectorHangingBridge) Receive(ctx context.Context, _ any) error {
	<-ctx.Done()
	return ctx.Err()
}

func (r collectorRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) {
	return r.sandboxes, nil
}

func (r collectorRuntime) OpenAgent(_ context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &collectorBridge{response: r.response, identity: collectorIdentity(sandbox)}, nil
}

type collectorBridge struct {
	requestID string
	response  map[string]any
	identity  appRuntime.AgentIdentity
}

func (b *collectorBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (b *collectorBridge) Close() error                       { return nil }
func (b *collectorBridge) Send(_ context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var request map[string]any
	if err := json.Unmarshal(encoded, &request); err != nil {
		return err
	}
	b.requestID, _ = request["request_id"].(string)
	return nil
}

func collectorIdentity(sandbox appRuntime.Sandbox) appRuntime.AgentIdentity {
	incarnation := sandbox.RuntimeIncarnation
	if incarnation == "" {
		incarnation = "runtime-" + sandbox.ContainerID
	}
	return appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.ContractDigestForRole(sandbox.Role),
		InstallationID: "installation-1", SessionID: sandbox.SessionID,
		Role: sandbox.Role, Incarnation: incarnation,
	}
}
func (b *collectorBridge) Receive(_ context.Context, value any) error {
	response := map[string]any{"type": "runtime.diagnostics.result", "request_id": b.requestID}
	for key, item := range b.response {
		response[key] = item
	}
	encoded, _ := json.Marshal(response)
	return json.Unmarshal(encoded, value)
}

func TestCollectorDeduplicatesReplayAndDetectsRetentionGap(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := NewRecorder(logger, "installation-1")
	runtime := collectorRuntime{
		// Docker inventory deliberately has no incarnation. The authenticated
		// bridge identity is the source of truth for this process identity.
		sandboxes: []appRuntime.Sandbox{{ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}},
		response: map[string]any{
			"audit":   map[string]any{"earliest_sequence": 1, "latest_sequence": 1, "events": []map[string]any{{"action": "execution_started", "resource_type": "execution", "resource_id": "execution-1", "sequence": 1, "outcome": "accepted"}}},
			"metrics": map[string]any{"active_jobs": 1, "queue_bytes": 12},
		},
	}
	collector, err := NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatalf("NewCollector() error = %v", err)
	}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if got := recorder.Snapshot(); got.AuditEventsTotal != 1 || got.Runtime.ActiveJobs != 1 || got.Runtime.QueueBytes != 12 {
		t.Fatalf("unexpected first snapshot: %+v", got)
	}

	// A reconnect may replay the last durable event. It must not produce a
	// duplicate audit log record or counter increment.
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatalf("replayed Collect() error = %v", err)
	}
	if got := recorder.Snapshot(); got.AuditEventsTotal != 1 {
		t.Fatalf("replayed event changed total: %+v", got)
	}

	runtime.response["audit"] = map[string]any{"earliest_sequence": 4, "latest_sequence": 4, "events": []map[string]any{{"action": "execution_ended", "resource_type": "execution", "resource_id": "execution-2", "sequence": 4, "reason": "runtime_lost", "outcome": "lost"}}}
	collector.runtime = runtime
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatalf("gap Collect() error = %v", err)
	}
	if got := recorder.Snapshot(); got.AuditReplayGapsTotal != 1 || got.AuditEventsTotal != 3 {
		t.Fatalf("retention gap was not accounted for: %+v", got)
	}
}

func TestCollectorIgnoresUnsupportedAndStoppedRuntimes(t *testing.T) {
	recorder := NewRecorder(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), "installation-1")
	runtime := collectorRuntime{sandboxes: []appRuntime.Sandbox{
		{ContainerID: "stopped", SessionID: "stopped", Role: appRuntime.RoleWorkspace, Running: false, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "stopped"},
		{ContainerID: "installer", SessionID: "installer", Role: "installer", Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "installer"},
	}}
	collector, _ := NewCollector(runtime, recorder, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if got := recorder.Snapshot(); got.RuntimeIncarnations != 0 {
		t.Fatalf("unexpected runtimes: %+v", got)
	}
}

func TestCollectorIncludesCompatibleAuthOwnerAlongsideWorkspaces(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := NewRecorder(logger, "installation-1")
	runtime := collectorRuntime{response: map[string]any{"metrics": map[string]any{"active_jobs": 1}},
		sandboxes: []appRuntime.Sandbox{
			{ContainerID: "workspace-1", SessionID: "workspace-1", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.ContractDigestForRole(appRuntime.RoleWorkspace)},
			{ContainerID: "workspace-2", SessionID: "workspace-2", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.ContractDigestForRole(appRuntime.RoleWorkspace)},
			{ContainerID: "login", SessionID: "login", Role: appRuntime.RoleLogin, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.ContractDigestForRole(appRuntime.RoleLogin)},
			{ContainerID: "historical-login", SessionID: "historical-login", Role: appRuntime.RoleLogin, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()},
		}}
	collector, err := NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := collector.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.Snapshot(); got.RuntimeIncarnations != 3 || got.Runtime.ActiveJobs != 3 || got.RuntimeCollectionFailures != 0 {
		t.Fatalf("compatible role was omitted or historical role was admitted: %+v", got)
	}
	if _, ok := collector.knownRuntimes["login"]; !ok {
		t.Fatal("current auth owner was omitted")
	}
	if _, ok := collector.knownRuntimes["historical-login"]; ok {
		t.Fatal("historical auth owner was admitted by the workspace contract")
	}
}

func TestCollectorPagesFixedAuditTraversalAndRecordsInitialGapOnce(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := NewRecorder(logger, "installation-1")
	sandbox := appRuntime.Sandbox{ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "runtime-1"}
	var wrongThrough atomic.Bool
	var opens atomic.Int32
	runtime := collectorDynamicRuntime{sandboxes: []appRuntime.Sandbox{sandbox}}
	runtime.open = func(_ context.Context, opened appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
		opens.Add(1)
		return &collectorDynamicBridge{identity: collectorIdentity(opened), reply: func(request map[string]any) map[string]any {
			after := uint64(request["after_sequence"].(float64))
			if after < 101 {
				return map[string]any{"audit": map[string]any{"earliest_sequence": 100, "latest_sequence": 104, "through_sequence": 103, "next_sequence": 101, "has_more": true, "events": []map[string]any{{"action": "terminal_started", "sequence": 100, "outcome": "accepted"}, {"action": "terminal_attached", "sequence": 101, "outcome": "accepted"}}}, "metrics": map[string]any{"pids_current": 12, "pids_max": 512}}
			}
			if after < 103 {
				if through := uint64(request["through_sequence"].(float64)); through != 103 {
					wrongThrough.Store(true)
				}
				return map[string]any{"audit": map[string]any{"earliest_sequence": 100, "latest_sequence": 104, "through_sequence": 103, "next_sequence": 103, "has_more": false, "events": []map[string]any{{"action": "terminal_detached", "sequence": 102, "outcome": "completed"}, {"action": "terminal_ended", "sequence": 103, "outcome": "completed"}}}, "metrics": map[string]any{"pids_current": 12, "pids_max": 512}}
			}
			return map[string]any{"audit": map[string]any{"earliest_sequence": 100, "latest_sequence": 104, "through_sequence": 104, "next_sequence": 104, "has_more": false, "events": []map[string]any{{"action": "manager_authority_renewed", "sequence": 104, "outcome": "accepted"}}}, "metrics": map[string]any{"pids_current": 12, "pids_max": 512}}
		}}, nil
	}
	collector, _ := NewCollector(runtime, recorder, logger)
	pidRepository := &pidHistoryRepository{stored: make(chan struct{}, 2)}
	pidHistory, _ := NewPIDHistory(t.Context(), pidRepository, "installation-1", logger)
	defer pidHistory.Close()
	collector.SetPIDHistory(pidHistory)
	collector.now = func() time.Time { return time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC) }
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if wrongThrough.Load() {
		t.Fatal("collector did not preserve through_sequence across pages")
	}
	if got := recorder.Snapshot(); got.AuditReplayGapsTotal != 1 || got.AuditEventsTotal != 5 {
		t.Fatalf("unexpected first traversal: %+v", got)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("OpenAgent() calls for paged traversal = %d, want one bridge", got)
	}
	select {
	case <-pidRepository.stored:
	case <-time.After(time.Second):
		t.Fatal("paged diagnostics did not persist its single final PID sample")
	}
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.Snapshot(); got.AuditReplayGapsTotal != 1 || got.AuditEventsTotal != 6 {
		t.Fatalf("gap repeated or fixed upper bound lost: %+v", got)
	}
	select {
	case <-pidRepository.stored:
	case <-time.After(time.Second):
		t.Fatal("second diagnostics pass did not finish PID persistence")
	}
	pidRepository.mu.Lock()
	pidSamples := len(pidRepository.samples)
	pidRepository.mu.Unlock()
	if pidSamples != 1 {
		t.Fatalf("diagnostics pagination/retry persisted %d PID samples in one bucket, want 1", pidSamples)
	}
}

func TestCollectorRetainsConfirmedRuntimeAcrossTransientHandshakeFailure(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := NewRecorder(logger, "installation-1")
	sandbox := appRuntime.Sandbox{ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
	var fail atomic.Bool
	runtime := collectorDynamicRuntime{sandboxes: []appRuntime.Sandbox{sandbox}}
	runtime.open = func(_ context.Context, opened appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
		if fail.Load() {
			return nil, errors.New("temporary bridge failure")
		}
		return &collectorBridge{identity: collectorIdentity(opened), response: map[string]any{"metrics": map[string]any{"active_jobs": 3}}}, nil
	}
	collector, _ := NewCollector(runtime, recorder, logger)
	if err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if err := collector.Collect(context.Background()); err == nil {
		t.Fatal("Collect() error = nil, want transient bridge failure")
	}
	got := recorder.Snapshot()
	if got.RuntimeIncarnations != 1 || got.Runtime.ActiveJobs != 3 || got.RuntimeCollectionFailures != 1 {
		t.Fatalf("transient failure discarded confirmed runtime: %+v", got)
	}
}

func TestCollectorAuditsConfirmedRuntimeStopAndRemoval(t *testing.T) {
	for _, test := range []struct {
		name      string
		inventory []appRuntime.Sandbox
	}{
		{name: "stopped", inventory: []appRuntime.Sandbox{{ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace, Running: false, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}}},
		{name: "missing"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			recorder := NewRecorder(logger, "installation-1")
			running := appRuntime.Sandbox{ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}
			collector, _ := NewCollector(collectorRuntime{sandboxes: []appRuntime.Sandbox{running}, response: map[string]any{"metrics": map[string]any{"active_jobs": 1}}}, recorder, logger)
			if err := collector.Collect(context.Background()); err != nil {
				t.Fatal(err)
			}
			collector.runtime = collectorRuntime{sandboxes: test.inventory}
			if err := collector.Collect(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := recorder.Snapshot()
			if got.RuntimeIncarnations != 0 || got.Runtime.ActiveJobs != 0 || got.AuditEventsTotal != 1 {
				t.Fatalf("confirmed runtime loss was not reflected once: %+v", got)
			}
			if err := collector.Collect(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := recorder.Snapshot(); got.AuditEventsTotal != 1 {
				t.Fatalf("runtime loss was reported repeatedly: %+v", got)
			}
		})
	}
}

func TestCollectorHungRuntimeDoesNotStarveHealthyNeighbor(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	recorder := NewRecorder(logger, "installation-1")
	var healthy atomic.Int32
	runtime := collectorDynamicRuntime{sandboxes: []appRuntime.Sandbox{
		{ContainerID: "hung", SessionID: "hung", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "hung"},
		{ContainerID: "healthy", SessionID: "healthy", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "healthy"},
	}}
	runtime.open = func(_ context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
		if sandbox.ContainerID == "hung" {
			return &collectorHangingBridge{identity: collectorIdentity(sandbox)}, nil
		}
		healthy.Add(1)
		return &collectorBridge{identity: collectorIdentity(sandbox), response: map[string]any{"metrics": map[string]any{"active_jobs": 1}}}, nil
	}
	collector, _ := NewCollector(runtime, recorder, logger)
	collector.runtimeTimeout = 20 * time.Millisecond
	if err := collector.Collect(context.Background()); err == nil {
		t.Fatal("Collect() error = nil, want hung runtime timeout")
	}
	if healthy.Load() != 1 || recorder.Snapshot().Runtime.ActiveJobs != 1 {
		t.Fatalf("healthy runtime was starved: calls=%d snapshot=%+v", healthy.Load(), recorder.Snapshot())
	}
}

func TestCollectorTypedFailureRetainsOriginalCodeAndParentAuthority(t *testing.T) {
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	recorder := NewRecorder(logger, "installation-parent")
	sandbox := appRuntime.Sandbox{ContainerID: "container-1", SessionID: "sandbox-parent", Role: appRuntime.RoleWorkspace, Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), ImageID: "sha256:frozen"}
	identity := collectorIdentity(sandbox)
	response := map[string]any{"audit": map[string]any{"earliest_sequence": 1, "latest_sequence": 1, "events": []any{map[string]any{"action": "codex_observer_failed", "installation_id": "spoofed", "sandbox_id": "spoofed", "image_id": "spoofed", "artifact_key": "spoofed", "platform": "spoofed", "runtime_incarnation": identity.Incarnation, "sequence": 1, "resource_type": "terminal", "resource_id": "tab-1", "outcome": "failed", "diagnostic": map[string]any{"error_code": "EACCES", "stage": "setup", "syscall": "mkdir", "path": "/tmp/.pandbox-codex-fixture", "euid": 1000, "requested_uid": 1000, "message": "PROMPT_SENTINEL", "token": "TOKEN_SENTINEL"}}}}, "metrics": RuntimeMetrics{}}
	runtime := collectorRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, response: response}
	collector, err := NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.SetSessions(collectorFrozenSession{record: session.Record{Tools: []session.Tool{{Name: "codex", Version: "0.157.0", AdapterContract: "codex-app-server-v1", MetadataProvider: "proxy-v1", CapabilityEvidence: "codex-managed-auth-v3"}}}})
	event := response["audit"].(map[string]any)["events"].([]any)[0].(map[string]any)
	for _, key := range []string{"adapter_contract", "metadata_provider", "capability_evidence"} {
		event[key] = "spoofed"
	}
	if err = collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err = collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw := output.String()
	for _, value := range []string{"EACCES", "mkdir", "/tmp/.pandbox-codex-fixture", "sandbox-parent", "tab-1", "installation-parent", "sha256:frozen", "codex-app-server-v1", "proxy-v1", "codex-managed-auth-v3"} {
		if !strings.Contains(raw, value) {
			t.Fatalf("diagnostic field lost: %s %s", value, raw)
		}
	}
	for _, secret := range []string{"spoofed", "PROMPT_SENTINEL", "TOKEN_SENTINEL"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("child authority/payload escaped: %s", raw)
		}
	}
	if strings.Count(raw, "codex_observer_failed") != 2 { // event name and audit action, exactly one delivered record
		t.Fatalf("duplicate replay diagnostic: %s", raw)
	}
}

// Keep the periodic scheduling boundary cheap; real inventory and authenticated
// bridge contents are exercised at explicit states in Docker API acceptance.
type collectorPollingRuntime struct {
	collectorRuntime
	samples chan struct{}
}

func (r collectorPollingRuntime) ListManaged(ctx context.Context) ([]appRuntime.Sandbox, error) {
	select {
	case r.samples <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return nil, nil
}

type firstWriteTimeout struct {
	slog.Handler
	ids []string
}

func (h *firstWriteTimeout) Handle(_ context.Context, record slog.Record) error {
	record.Attrs(func(a slog.Attr) bool {
		if a.Key == "event_id" {
			h.ids = append(h.ids, a.Value.String())
		}
		return true
	})
	if len(h.ids) == 1 {
		return context.DeadlineExceeded
	}
	return nil
}

func TestCollectorRetriesUnconfirmedDiagnostic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sandbox := appRuntime.Sandbox{ContainerID: "container", SessionID: "session", Role: appRuntime.RoleWorkspace,
			Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "runtime"}
		handler := &firstWriteTimeout{Handler: slog.DiscardHandler}
		recorder := NewRecorder(slog.New(handler), "installation")
		recorder.AdvanceSequence(sandbox.RuntimeIncarnation, 7)
		event := Event{Action: "diagnostic_incident", Sequence: 8, OccurredAt: time.Now()}
		var cursors []float64
		runtime := collectorDynamicRuntime{sandboxes: []appRuntime.Sandbox{sandbox}}
		runtime.open = func(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
			return &collectorDynamicBridge{identity: collectorIdentity(sandbox), reply: func(request map[string]any) map[string]any {
				cursors = append(cursors, request["after_sequence"].(float64))
				return map[string]any{"audit": map[string]any{"latest_sequence": 8, "events": []Event{event}}}
			}}, nil
		}
		collector, err := NewCollector(runtime, recorder, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go collector.Run(ctx, DiagnosticCollectionInterval)
		synctest.Wait()
		if recorder.LastSequence("runtime") != 7 || recorder.Snapshot().AuditEventsTotal != 0 {
			t.Fatal("the unconfirmed write advanced the cursor")
		}
		time.Sleep(DiagnosticCollectionInterval)
		synctest.Wait()
		if len(cursors) != 2 || cursors[0] != 7 || cursors[1] != 7 || len(handler.ids) != 2 || handler.ids[0] == "" || handler.ids[0] != handler.ids[1] {
			t.Fatalf("retry cursors = %v, event IDs = %v", cursors, handler.ids)
		}
		if recorder.LastSequence("runtime") != 8 || recorder.Snapshot().AuditEventsTotal != 1 {
			t.Fatal("retry did not confirm exactly one event")
		}
	})
}

func TestCollectorRunRepeatsAndStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runtime := collectorPollingRuntime{samples: make(chan struct{}, 4)}
	collector, err := NewCollector(runtime, NewRecorder(logger, "polling-test"), logger)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); collector.Run(ctx, time.Millisecond) }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for range 3 {
		select {
		case <-runtime.samples:
		case <-deadline.C:
			t.Fatal("collector did not repeat its initial measurement")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("collector did not stop after cancellation")
	}
}

func TestCollectorBoundsPeriodicJournalReplayWithoutLosingCriticalEvents(t *testing.T) {
	now := time.Date(2026, 12, 13, 4, 6, 0, 0, time.UTC)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	recorder := NewRecorder(logger, "installation-1")
	sandbox := appRuntime.Sandbox{
		ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace,
		Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(),
	}
	var events []Event
	add := func(action, reason string, at time.Time, evidence *LivenessEvidence) {
		events = append(events, Event{
			Action: action, Reason: reason, OccurredAt: at, Liveness: evidence,
			Sequence: uint64(len(events) + 1), Outcome: "observed",
		})
	}
	yesterday := now.Add(-24 * time.Hour)
	for range 30 {
		add("diagnostic_snapshot_part", "periodic", now, &LivenessEvidence{CapturedAt: &yesterday, PartCount: 1})
		add("diagnostic_delivery_gap", "local_capacity", yesterday, &LivenessEvidence{DroppedCount: 2, DroppedPeriodicCount: 2})
	}
	for range 40 {
		add("diagnostic_snapshot_part", "periodic", now, &LivenessEvidence{PartCount: 3, SnapshotData: strings.Repeat("A", 8000)})
		add("diagnostic_snapshot_part", "periodic", now, &LivenessEvidence{PartIndex: 1, PartCount: 3})
		add("diagnostic_delivery_gap", "local_capacity", now, &LivenessEvidence{DroppedCount: 2, DroppedPeriodicCount: 2})
	}
	add("execution_root_completed", "execution_cancelled", yesterday, nil)
	add("diagnostic_delivery_gap", "local_capacity", yesterday, &LivenessEvidence{DroppedCount: 2, DroppedPeriodicCount: 1})
	add("diagnostic_delivery_gap", "local_capacity", now, &LivenessEvidence{DroppedCount: 1})
	add("diagnostic_delivery_gap", "local_capacity", yesterday, nil)
	runtime := collectorRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, response: map[string]any{
		"audit": map[string]any{"earliest_sequence": 1, "latest_sequence": len(events), "events": events},
	}}
	collector, err := NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.now = func() time.Time { return now }
	if err := collector.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantAccepted := uint64(periodicPerInterval + retentionGapsPerInterval + 4)
	wantShed := uint64(40 - periodicPerInterval + 40 - retentionGapsPerInterval)
	if got := recorder.Snapshot(); got.AuditEventsTotal != wantAccepted+1 || got.TelemetryShedTotal != wantShed {
		t.Fatalf("unexpected telemetry accounting: %+v, want %d accepted plus one summary and %d shed", got, wantAccepted, wantShed)
	}
	const marker = `"reason":"manager_admission"`
	if strings.Count(logs.String(), marker) != 1 {
		t.Fatal("expected one Manager summary")
	}
	summary := logs.String()[strings.Index(logs.String(), marker):]
	if field := fmt.Sprintf(`"dropped_count":%d,`, 40-periodicPerInterval); !strings.Contains(summary, field) {
		t.Fatalf("summary missing %s: %s", field, summary)
	}
	if got := recorder.LastSequence(collectorIdentity(sandbox).Incarnation); got != uint64(len(events)) {
		t.Fatalf("cursor stopped at %d during replay, want %d", got, len(events))
	}
	recorder.skipTelemetry(Event{RuntimeIncarnation: collectorIdentity(sandbox).Incarnation,
		Sequence: uint64(len(events) + 1), OccurredAt: now}, telemetryBudgetShed)
	recorder.reportTelemetryLoss(now)
	if got := strings.Count(logs.String(), `"reason":"manager_admission"`); got != 1 {
		t.Fatalf("reported %d summaries in one interval", got)
	}
	now = now.Add(diagnosticBudgetInterval)
	recorder.reportTelemetryLoss(now)
	if got := strings.Count(logs.String(), `"reason":"manager_admission"`); got != 2 ||
		!strings.Contains(logs.String(), `"dropped_count":1,`) {
		t.Fatalf("next summary did not carry the pending shed: got %d summaries", got)
	}
	attachment := strings.Repeat("A", snapshotBase64Bytes)
	sample := Event{Action: "diagnostic_snapshot_part", Reason: "periodic", OccurredAt: now,
		RuntimeIncarnation: collectorIdentity(sandbox).Incarnation, Sequence: uint64(len(events) + 2),
		Liveness: &LivenessEvidence{PartCount: 1, SnapshotData: attachment}}
	if collector.admitTelemetry(&sample) != telemetryAdmit {
		t.Fatal("maximum-size periodic sample was refused")
	}
	if accepted, err := recorder.RecordAgentDurable(sample); err != nil || !accepted ||
		!strings.Contains(logs.String(), `"snapshot_data":"`+attachment+`"`) {
		t.Fatalf("maximum-size periodic attachment was lost: accepted=%v err=%v", accepted, err)
	}

	part := Event{Action: "diagnostic_snapshot_part", Reason: "periodic", OccurredAt: now,
		Liveness: &LivenessEvidence{PartCount: 3, SnapshotData: strings.Repeat("A", 8000), Checksum: "source-checksum"}}
	if collector.admitTelemetry(&part) != telemetryAdmit || part.Liveness.PartCount != 0 || part.Liveness.SnapshotData != "" || part.Liveness.Checksum != "" {
		t.Fatalf("legacy sample should export only its projection: %+v", part.Liveness)
	}
}

func TestCollectorReplayFromPriorIncarnationDoesNotSpendBudget(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	recorder := NewRecorder(logger, "installation-1")
	sandbox := appRuntime.Sandbox{
		ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace,
		Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(),
	}
	recorder.AdvanceSequence("old-incarnation", periodicPerInterval)
	var events []Event
	for n := 1; n <= periodicPerInterval+1; n++ {
		incarnation := "old-incarnation"
		if n > periodicPerInterval {
			incarnation = ""
		}
		events = append(events, Event{
			Action: "diagnostic_snapshot_part", Reason: "periodic", OccurredAt: now,
			Sequence: uint64(n), RuntimeIncarnation: incarnation,
			Liveness: &LivenessEvidence{PartCount: 1, CapturedAt: &now},
		})
	}
	runtime := collectorRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, response: map[string]any{
		"audit": map[string]any{"earliest_sequence": 1, "latest_sequence": len(events), "events": events},
	}}
	collector, err := NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.now = func() time.Time { return now }
	if err := collector.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	snapshot := recorder.Snapshot()
	if snapshot.DuplicateAuditEventsTotal != periodicPerInterval || snapshot.AuditEventsTotal != 1 || snapshot.TelemetryShedTotal != 0 {
		t.Fatalf("prior-incarnation replay affected admission: %+v", snapshot)
	}
}

func TestSuppressedRetentionNoticeDoesNotCreateManagerLoss(t *testing.T) {
	now := time.Now()
	var logs bytes.Buffer
	r := NewRecorder(slog.New(slog.NewJSONHandler(&logs, nil)), "installation-1")
	r.skipTelemetry(Event{
		Action: "diagnostic_delivery_gap", Reason: "local_capacity",
		OccurredAt: now, RuntimeIncarnation: "runtime-1", Sequence: 7,
		Liveness: &LivenessEvidence{DroppedCount: 40, DroppedPeriodicCount: 40},
	}, telemetryBudgetShed)
	r.reportTelemetryLoss(now)
	if r.Snapshot().TelemetryShedTotal != 1 || logs.Len() != 0 {
		t.Fatalf("suppression of a runtime notice created Manager loss evidence: %s", &logs)
	}
}

func TestCollectorRestartSuppressesOldReplayAndLegacyMultipartTailWithoutLoss(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	sandbox := appRuntime.Sandbox{
		ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace,
		Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(),
	}
	events := []Event{
		{Action: "diagnostic_snapshot_part", Reason: "periodic", Sequence: 1, OccurredAt: old,
			Liveness: &LivenessEvidence{PartCount: 1, CapturedAt: &old}},
		{Action: "diagnostic_delivery_gap", Reason: "local_capacity", Sequence: 2, OccurredAt: old,
			Liveness: &LivenessEvidence{DroppedCount: 12, DroppedPeriodicCount: 12, UncoveredInterval: "bounded", UncoveredFrom: &old, UncoveredUntil: &old}},
		{Action: "diagnostic_snapshot_part", Reason: "periodic", Sequence: 3, OccurredAt: now,
			Liveness: &LivenessEvidence{PartCount: 2, Projection: map[string]json.RawMessage{"sandbox_pids_current": json.RawMessage("8")}}},
		{Action: "diagnostic_snapshot_part", Reason: "periodic", Sequence: 4, OccurredAt: now,
			Liveness: &LivenessEvidence{PartCount: 2, PartIndex: 1}},
	}
	runtime := collectorRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, response: map[string]any{
		"audit": map[string]any{"earliest_sequence": 1, "latest_sequence": len(events), "events": events},
	}}
	// A restarted Manager has no previous recorder cursor even though these
	// retained events may already be in Graylog.
	recorder := NewRecorder(logger, "installation-1")
	collector, err := NewCollector(runtime, recorder, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.now = func() time.Time { return now }
	if err := collector.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := recorder.Snapshot()
	if got.TelemetryShedTotal != 0 || got.AuditEventsTotal != 1 {
		t.Fatalf("unexpected replay accounting: %+v", got)
	}
	if !strings.Contains(logs.String(), `"sandbox_pids_current":8`) ||
		strings.Contains(logs.String(), `"event":"diagnostic_delivery_gap"`) {
		t.Fatalf("wanted the fresh projection without any dropped gap: %s", &logs)
	}
	if recorder.LastSequence(collectorIdentity(sandbox).Incarnation) != uint64(len(events)) {
		t.Fatal("replay cursor did not advance past suppressed records")
	}
}

func TestCollectorSkipsMalformedPeriodicPartsWithoutSpendingBudget(t *testing.T) {
	now := time.Now()
	sandbox := appRuntime.Sandbox{
		ContainerID: "container-1", SessionID: "session-1", Role: appRuntime.RoleWorkspace,
		Running: true, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(),
	}
	for _, tc := range []struct {
		name     string
		evidence *LivenessEvidence
	}{
		{name: "missing liveness"},
		{name: "negative index", evidence: &LivenessEvidence{PartCount: 2, PartIndex: -1}},
		{name: "index equals count", evidence: &LivenessEvidence{PartCount: 2, PartIndex: 2}},
		{name: "zero count", evidence: &LivenessEvidence{PartCount: 0}},
		{name: "oversized count", evidence: &LivenessEvidence{PartCount: maxDiagnosticSnapshotParts + 1, PartIndex: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			recorder := NewRecorder(logger, "installation-1")
			events := []Event{{
				Action: "diagnostic_snapshot_part", Reason: "periodic",
				Sequence: 1, OccurredAt: now, Liveness: tc.evidence,
			}}
			for range periodicPerInterval {
				events = append(events, Event{
					Action: "diagnostic_snapshot_part", Reason: "periodic", Sequence: uint64(len(events) + 1),
					OccurredAt: now, Liveness: &LivenessEvidence{PartCount: 1},
				})
			}
			runtime := collectorRuntime{sandboxes: []appRuntime.Sandbox{sandbox}, response: map[string]any{
				"audit": map[string]any{"earliest_sequence": 1, "latest_sequence": len(events), "events": events},
			}}
			collector, err := NewCollector(runtime, recorder, logger)
			if err != nil {
				t.Fatal(err)
			}
			collector.now = func() time.Time { return now }
			if err := collector.Collect(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := recorder.Snapshot()
			if got.TelemetryShedTotal != 0 || got.AuditEventsTotal != periodicPerInterval {
				t.Fatalf("unexpected malformed telemetry accounting: %+v", got)
			}
			if strings.Contains(logs.String(), `"event":"diagnostic_delivery_gap"`) {
				t.Fatalf("malformed evidence generated a Manager loss notice: %s", &logs)
			}
		})
	}
}
