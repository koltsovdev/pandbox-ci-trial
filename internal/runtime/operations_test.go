package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

type failingOperationRuntime struct {
	calls         int
	send, receive error
}

func (r *failingOperationRuntime) OpenAgent(context.Context, Sandbox) (AgentBridge, error) {
	r.calls++
	if r.calls == 1 {
		return &managedOutputBoundaryBridge{}, nil
	} // ProcessIdentity
	return &failingOperationBridge{send: r.send, receive: r.receive}, nil
}

type failingOperationBridge struct{ send, receive error }

func (*failingOperationBridge) Identity() AgentIdentity              { return processSpecTestIdentity() }
func (*failingOperationBridge) Close() error                         { return nil }
func (b *failingOperationBridge) Send(context.Context, any) error    { return b.send }
func (b *failingOperationBridge) Receive(context.Context, any) error { return b.receive }

func TestManagedRetryTimeoutPreservesActualRuntimeCause(t *testing.T) {
	for _, test := range []struct {
		step          string
		send, receive error
	}{
		{step: "runtime_request_send", send: io.ErrClosedPipe},
		{step: "runtime_response_receive", receive: io.EOF},
	} {
		t.Run(test.step, func(t *testing.T) {
			rt := &failingOperationRuntime{send: test.send, receive: test.receive}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			_, err := ObserveManagedStreamIdentified(ctx, rt, Sandbox{ContainerID: "container", SessionID: "sandbox", Role: RoleWorkspace}, "operation", "fingerprint", RunRequest{Argv: []string{"PRIVATE_CANARY"}}, io.Discard, io.Discard)
			cause := test.send
			if cause == nil {
				cause = test.receive
			}
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, cause) {
				t.Fatalf("causes lost: %v", err)
			}
			fields := fmt.Sprint(diagnostics.ErrorAttrs(err))
			if !strings.Contains(fields, test.step) || !strings.Contains(fields, "runtime_attempts=1") || strings.Contains(fields, "PRIVATE_CANARY") {
				t.Fatalf("diagnostic: %s", fields)
			}
		})
	}
}

func TestRunManagedRetriesExactExecutionAcrossLostAcknowledgementAndSubscription(t *testing.T) {
	runtime := &managedRuntime{loseStartReply: true, loseSubscription: true}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stdout strings.Builder
	result, err := RunManagedStream(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}, RunRequest{Argv: []string{"true"}, WorkingDir: "/workspace/repo", Timeout: time.Second}, &stdout, io.Discard)
	if err != nil || result.ExitCode != 0 || stdout.String() != "hello\n" {
		t.Fatalf("result=%+v stdout=%q err=%v", result, stdout.String(), err)
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.starts != 1 || runtime.subscriptions < 2 {
		t.Fatalf("starts=%d subscriptions=%d", runtime.starts, runtime.subscriptions)
	}
}

// An agent reply that could not be framed, or a diagnostics page that cannot
// fit, names its cause in the Manager's records.
func TestAgentErrorDiagnosticCodeNamesFramingFailures(t *testing.T) {
	for code, want := range map[string]string{
		"frame_too_large":            "frame_too_large",
		"diagnostics_page_too_small": "diagnostics_page_too_small",
		"runtime_error":              "runtime_error",
		"free text from a peer":      "unrecognized_runtime_error",
	} {
		if got := (&AgentError{Code: code}).DiagnosticCode(); got != want {
			t.Fatalf("DiagnosticCode(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestRequestIDsAreDurableResourceIdentifiers(t *testing.T) {
	seen := make(map[string]struct{}, 10_000)
	for range 10_000 {
		id := NewRequestID("internal-execution")
		if !strings.HasPrefix(id, "internal-execution-") {
			t.Fatalf("unexpected ID %q", id)
		}
		if _, exists := seen[id]; exists {
			t.Fatalf("duplicate durable ID %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestRunManagedOrdersReplayBeforeInterleavedLiveOutput(t *testing.T) {
	bridge := &managedInterleavedBridge{}
	runtime := &managedInterleavedRuntime{bridge: bridge}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stdout strings.Builder
	result, err := RunManagedStream(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}, RunRequest{Argv: []string{"true"}, WorkingDir: "/workspace/repo"}, &stdout, io.Discard)
	if err != nil || result.ExitCode != 0 || stdout.String() != "123" {
		t.Fatalf("result=%+v stdout=%q err=%v", result, stdout.String(), err)
	}
}

func TestRunManagedWaitsForFinalOutputBoundaryAfterRootExit(t *testing.T) {
	runtime := &managedOutputBoundaryRuntime{bridge: &managedOutputBoundaryBridge{}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var stdout strings.Builder
	result, err := RunManagedStream(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}, RunRequest{Argv: []string{"command"}}, &stdout, io.Discard)
	if err != nil || result.Status != "succeeded" || result.ExitCode != 0 || stdout.String() != "root output\nfinal marker\n" {
		t.Fatalf("result=%+v stdout=%q err=%v", result, stdout.String(), err)
	}
}

func TestRunManagedReceivesLiveOutputAfterReplay(t *testing.T) {
	runtime := &managedLiveRuntime{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var stdout, stderr strings.Builder
	result, err := RunManagedStream(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}, RunRequest{Argv: []string{"command"}}, &stdout, &stderr)
	if err != nil || result.ExitCode != 7 || result.Status != "failed" || result.Reason != "deadline_exceeded" || stdout.String() != "replay\nlive stdout\n" || stderr.String() != "live stderr\n" {
		t.Fatalf("result=%+v stdout=%q stderr=%q err=%v", result, stdout.String(), stderr.String(), err)
	}
}

func TestEnsureManagedExecutionPreservesRuntimeProcessIdentity(t *testing.T) {
	runtime := &managedLiveRuntime{}
	sandbox := Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}
	result, err := EnsureManagedExecution(context.Background(), runtime, sandbox, "execution", strings.Repeat("a", 64), RunRequest{Argv: []string{"true"}, WorkingDir: "/workspace/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if result.RuntimeIncarnation != "incarnation" || result.SupervisorPID != 101 || result.PayloadPID != 202 {
		t.Fatalf("managed execution identity=%+v", result)
	}
}

func TestRunManagedStreamIdentifiedUsesCallerDurableIdentity(t *testing.T) {
	runtime := &managedLiveRuntime{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := RunManagedStreamIdentified(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleLogin, RuntimeIncarnation: "incarnation"}, "codex-login-generation", strings.Repeat("b", 64), RunRequest{Argv: []string{"command"}, WorkingDir: "/home/sandbox"}, io.Discard, io.Discard)
	if err != nil || result.ExitCode != 7 || runtime.id != "codex-login-generation" {
		t.Fatalf("identified result=%+v id=%q err=%v", result, runtime.id, err)
	}
}

type managedOutputBoundaryRuntime struct{ bridge *managedOutputBoundaryBridge }

func (r *managedOutputBoundaryRuntime) OpenAgent(context.Context, Sandbox) (AgentBridge, error) {
	return r.bridge, nil
}

type managedOutputBoundaryBridge struct {
	queue                          []any
	terminalStatus, terminalReason string
}

func (*managedOutputBoundaryBridge) Identity() AgentIdentity { return processSpecTestIdentity() }
func (*managedOutputBoundaryBridge) Close() error            { return nil }
func (b *managedOutputBoundaryBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	kind, _ := request["type"].(string)
	requestID, _ := request["request_id"].(string)
	id, _ := request["execution_id"].(string)
	switch kind {
	case "execution.start":
		b.queue = append(b.queue, map[string]any{"type": "execution.start.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "running"}})
	case "execution.subscribe":
		status := b.terminalStatus
		if status == "" {
			status = "succeeded"
		}
		b.queue = append(b.queue,
			map[string]any{"type": "execution.subscribe.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "succeeded", "output_complete": false, "exit_code": 0}, "output": map[string]any{"chunks": []map[string]any{{"cursor": 1, "stream": "stdout", "data": base64.StdEncoding.EncodeToString([]byte("root output\n"))}}, "has_more": false, "next_cursor": 1}},
			map[string]any{"type": "execution.output", "execution_id": id, "cursor": 2, "stream": "stdout", "data": base64.StdEncoding.EncodeToString([]byte("final marker\n"))},
			map[string]any{"type": "execution.state", "execution": map[string]any{"id": id, "status": status, "reason": b.terminalReason, "output_complete": true, "exit_code": 0}},
		)
	}
	return nil
}
func (b *managedOutputBoundaryBridge) Receive(_ context.Context, target any) error {
	if len(b.queue) == 0 {
		return io.EOF
	}
	raw, _ := json.Marshal(b.queue[0])
	b.queue = b.queue[1:]
	return json.Unmarshal(raw, target)
}

func TestRunLifecycleManagedScopesAdmissionByOperation(t *testing.T) {
	runtime := &managedLiveRuntime{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	result, err := RunLifecycleManaged(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}, "delete-operation", RunRequest{Argv: []string{"command"}, WorkingDir: "/workspace/repo"})
	if err != nil || result.ExitCode != 7 || runtime.admissionOperationID != "delete-operation" {
		t.Fatalf("result=%+v admission_operation_id=%q err=%v", result, runtime.admissionOperationID, err)
	}
}

type managedLiveRuntime struct {
	id                   string
	admissionOperationID string
}

func (r *managedLiveRuntime) OpenAgent(context.Context, Sandbox) (AgentBridge, error) {
	return &managedLiveBridge{runtime: r}, nil
}

type managedLiveBridge struct {
	runtime *managedLiveRuntime
	queue   []any
}

func (*managedLiveBridge) Identity() AgentIdentity { return processSpecTestIdentity() }
func (*managedLiveBridge) Close() error            { return nil }
func (b *managedLiveBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	kind, _ := request["type"].(string)
	requestID, _ := request["request_id"].(string)
	id, _ := request["execution_id"].(string)
	switch kind {
	case "execution.start":
		b.runtime.id = id
		b.runtime.admissionOperationID, _ = request["admission_operation_id"].(string)
		b.queue = append(b.queue, map[string]any{"type": "execution.start.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "running", "runtime_incarnation": "incarnation", "supervisor_pid": 101, "payload_pid": 202}})
	case "execution.subscribe":
		chunk := func(cursor int, stream, data string) map[string]any {
			return map[string]any{"cursor": cursor, "stream": stream, "data": base64.StdEncoding.EncodeToString([]byte(data))}
		}
		liveOut := chunk(2, "stdout", "live stdout\n")
		liveOut["type"], liveOut["execution_id"] = "execution.output", id
		// V1 metadata streams (claude, peer) are journaled beside stdout.
		liveClaude := chunk(3, "claude", `{"type":"context","context":{"used":1,"window":null,"threshold":400000,"percentage_base":"threshold","limit":null,"percentage":null}}`)
		liveClaude["type"], liveClaude["execution_id"] = "execution.output", id
		liveErr := chunk(4, "stderr", "live stderr\n")
		liveErr["type"], liveErr["execution_id"] = "execution.output", id
		b.queue = append(b.queue,
			map[string]any{"type": "execution.subscribe.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "running"}, "output": map[string]any{"chunks": []any{chunk(1, "stdout", "replay\n")}, "has_more": false, "next_cursor": 1}},
			liveOut, liveClaude, liveErr,
			map[string]any{"type": "execution.state", "execution": map[string]any{"id": id, "status": "failed", "output_complete": true, "exit_code": 7, "reason": "deadline_exceeded"}},
		)
	}
	return nil
}
func (b *managedLiveBridge) Receive(_ context.Context, target any) error {
	if len(b.queue) == 0 {
		return io.EOF
	}
	raw, _ := json.Marshal(b.queue[0])
	b.queue = b.queue[1:]
	return json.Unmarshal(raw, target)
}

type managedInterleavedRuntime struct{ bridge *managedInterleavedBridge }

func (r *managedInterleavedRuntime) OpenAgent(context.Context, Sandbox) (AgentBridge, error) {
	return r.bridge, nil
}

type managedInterleavedBridge struct {
	id       string
	requests int
	queue    []any
}

func (*managedInterleavedBridge) Identity() AgentIdentity { return processSpecTestIdentity() }
func (*managedInterleavedBridge) Close() error            { return nil }
func (b *managedInterleavedBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	kind, _ := request["type"].(string)
	requestID, _ := request["request_id"].(string)
	if kind == "execution.start" {
		b.id, _ = request["execution_id"].(string)
		b.queue = append(b.queue, map[string]any{"type": "execution.start.result", "request_id": requestID, "execution": map[string]any{"id": b.id, "status": "running"}})
		return nil
	}
	if kind != "execution.subscribe" {
		return nil
	}
	b.requests++
	if b.requests == 1 {
		b.queue = append(b.queue,
			map[string]any{"type": "execution.subscribe.result", "request_id": requestID, "execution": map[string]any{"id": b.id, "status": "running"}, "output": map[string]any{"chunks": []map[string]any{{"cursor": 1, "stream": "stdout", "data": "MQ=="}}, "has_more": true, "next_cursor": 1}},
			map[string]any{"type": "execution.output", "execution_id": b.id, "cursor": 3, "stream": "stdout", "data": "Mw=="},
			map[string]any{"type": "execution.state", "execution": map[string]any{"id": b.id, "status": "succeeded", "output_complete": false, "exit_code": 0}},
		)
	} else {
		b.queue = append(b.queue, map[string]any{"type": "execution.subscribe.result", "request_id": requestID, "execution": map[string]any{"id": b.id, "status": "succeeded", "output_complete": true, "exit_code": 0}, "output": map[string]any{"chunks": []map[string]any{{"cursor": 2, "stream": "stdout", "data": "Mg=="}, {"cursor": 3, "stream": "stdout", "data": "Mw=="}}, "has_more": false, "next_cursor": 3}})
	}
	return nil
}
func (b *managedInterleavedBridge) Receive(_ context.Context, target any) error {
	if len(b.queue) == 0 {
		return io.EOF
	}
	raw, _ := json.Marshal(b.queue[0])
	b.queue = b.queue[1:]
	return json.Unmarshal(raw, target)
}

type managedRuntime struct {
	mu               sync.Mutex
	id               string
	starts           int
	subscriptions    int
	loseStartReply   bool
	loseSubscription bool
}

func (r *managedRuntime) OpenAgent(context.Context, Sandbox) (AgentBridge, error) {
	return &managedBridge{runtime: r}, nil
}

type managedBridge struct {
	runtime *managedRuntime
	reply   any
	lost    bool
}

func (*managedBridge) Identity() AgentIdentity { return processSpecTestIdentity() }
func (*managedBridge) Close() error            { return nil }
func (b *managedBridge) Send(_ context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(encoded, &request)
	kind, _ := request["type"].(string)
	requestID, _ := request["request_id"].(string)
	id, _ := request["execution_id"].(string)
	b.runtime.mu.Lock()
	defer b.runtime.mu.Unlock()
	switch kind {
	case "execution.start":
		if b.runtime.id == "" {
			b.runtime.id = id
			b.runtime.starts++
		}
		if b.runtime.id != id {
			panic("managed execution identity changed across retry")
		}
		if b.runtime.loseStartReply {
			b.runtime.loseStartReply = false
			b.lost = true
			return nil
		}
		b.reply = map[string]any{"type": "execution.start.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "running"}}
	case "execution.subscribe":
		b.runtime.subscriptions++
		if b.runtime.loseSubscription {
			b.runtime.loseSubscription = false
			b.lost = true
			return nil
		}
		b.reply = map[string]any{"type": "execution.subscribe.result", "request_id": requestID, "execution": map[string]any{"id": id, "status": "succeeded", "output_complete": true, "exit_code": 0}, "output": map[string]any{"chunks": []map[string]any{{"cursor": 1, "stream": "stdout", "data": "aGVsbG8K"}}, "has_more": false, "next_cursor": 1}}
	}
	return nil
}
func (b *managedBridge) Receive(_ context.Context, target any) error {
	if b.lost {
		return io.EOF
	}
	encoded, _ := json.Marshal(b.reply)
	return json.Unmarshal(encoded, target)
}

func processSpecTestIdentity() AgentIdentity {
	return AgentIdentity{
		Protocol:       AgentProtocolV1,
		Contract:       CurrentContractDigest(),
		Capabilities:   CurrentCapabilities(),
		VTProfile:      VTProfileV1,
		ProcessProfile: &ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"},
	}
}

func TestManagedInitializerCannotSucceedFromZeroRootCodeAfterCancellationOrLoss(t *testing.T) {
	for _, status := range []string{"failed", "canceled", "lost"} {
		t.Run(status, func(t *testing.T) {
			runtime := &managedOutputBoundaryRuntime{bridge: &managedOutputBoundaryBridge{terminalStatus: status, terminalReason: "required_group_stopped"}}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			result, err := RunManagedStream(ctx, runtime, Sandbox{ContainerID: "container", SessionID: "session", Role: RoleWorkspace, RuntimeIncarnation: "incarnation"}, RunRequest{Argv: []string{"true"}, ProcessMode: "initializer"}, io.Discard, io.Discard)
			if !IsAgentError(err, "operation_not_succeeded") || result.ExitCode != 0 || result.Status != status {
				t.Fatalf("successful root was confused with successful preparation: result=%+v error=%v", result, err)
			}
		})
	}
}
