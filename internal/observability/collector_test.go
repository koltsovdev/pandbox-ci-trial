package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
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
