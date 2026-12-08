package execution

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestAgentExecutionLostAcknowledgementDoesNotSpawnTwice(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.loseStartAck.Store(true)
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "lost-ack", Argv: []string{"/bin/true"}}
	first, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Create(context.Background(), request)
	if err != nil || second.ID != first.ID {
		t.Fatalf("retry = %+v, %v", second, err)
	}
	if runtime.starts.Load() != 1 {
		t.Fatalf("agent starts = %d, want 1", runtime.starts.Load())
	}
	waitAgentState(t, service, first.ID, StateSucceeded)
}

func TestExecutionEnvironmentIsCanonicalAndSupervisorControlsAreRejected(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "canonical-environment", Argv: []string{"/bin/true"}, Environment: []string{"PATH=/custom/bin", "EMPTY=", "HOME=/workspace/repo/home", "NODE_OPTIONS=--no-warnings"}}
	first, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	reordered := request
	reordered.Environment = []string{"NODE_OPTIONS=--no-warnings", "HOME=/workspace/repo/home", "EMPTY=", "PATH=/custom/bin"}
	second, err := service.Create(context.Background(), reordered)
	if err != nil || second.ID != first.ID || !sort.StringsAreSorted(second.Environment) {
		t.Fatalf("canonical retry = %+v, %v", second, err)
	}
	invalid := request
	invalid.IdempotencyKey = "supervisor-control"
	invalid.Environment = []string{"PANDBOX_SUPERVISOR=/tmp/evil"}
	if _, err := service.Create(context.Background(), invalid); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("supervisor environment override error = %v", err)
	}
	duplicate := request
	duplicate.IdempotencyKey = "duplicate-environment"
	duplicate.Environment = []string{"HOME=/one", "HOME=/two"}
	if _, err := service.Create(context.Background(), duplicate); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate environment error = %v", err)
	}
}

type permanentRejectionRuntime struct{ *agentExecutionRuntime }

func (runtime *permanentRejectionRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &permanentRejectionBridge{AgentBridge: bridge}, nil
}

type permanentRejectionBridge struct {
	appRuntime.AgentBridge
	reply         map[string]any
	code, message string // invalid_process_spec unless set
}

func (bridge *permanentRejectionBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	if message["type"] == "execution.start" {
		code, text := "invalid_process_spec", "process specification is invalid"
		if bridge.code != "" {
			code, text = bridge.code, bridge.message
		}
		bridge.reply = map[string]any{"type": "error", "request_id": message["request_id"], "code": code, "message": text, "retryable": false, "acceptance": "rejected_before_acceptance"}
		return nil
	}
	return bridge.AgentBridge.Send(ctx, value)
}

func (bridge *permanentRejectionBridge) Receive(ctx context.Context, destination any) error {
	if bridge.reply != nil {
		encoded, _ := json.Marshal(bridge.reply)
		bridge.reply = nil
		return json.Unmarshal(encoded, destination)
	}
	return bridge.AgentBridge.Receive(ctx, destination)
}

func TestPermanentAgentStartRejectionTerminatesExecution(t *testing.T) {
	runtime := &permanentRejectionRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	record := checkpointJob("rejected", StateQueued)
	profile := processSpecExecutionIdentity().ProcessProfile
	record.ProcessProfileID, record.ProcessProfileDigest = profile.ID, profile.Digest
	repository := checkpointRecords(record)
	service, sessions := checkpointService(t, runtime, repository, 1)
	got, err := service.dispatchAgent(context.Background(), sessions.record, record, 0)
	if !appRuntime.IsAgentError(err, "invalid_process_spec") || got.Status != StateFailed {
		t.Fatalf("permanent rejection = status %s, error %v", got.Status, err)
	}
}

type acceptedAgentErrorRuntime struct {
	*agentExecutionRuntime
	acceptance string
}

func (runtime *acceptedAgentErrorRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &acceptedAgentErrorBridge{AgentBridge: bridge, acceptance: runtime.acceptance}, nil
}

type acceptedAgentErrorBridge struct {
	appRuntime.AgentBridge
	reply      map[string]any
	acceptance string
}

func (bridge *acceptedAgentErrorBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	if err := bridge.AgentBridge.Send(ctx, value); err != nil {
		return err
	}
	if message["type"] == "execution.start" {
		bridge.reply = map[string]any{
			"type": "error", "request_id": message["request_id"], "code": "runtime_error",
			"message": "execution state publication failed", "retryable": bridge.acceptance == "accepted",
		}
		if bridge.acceptance != "" {
			bridge.reply["acceptance"] = bridge.acceptance
		}
	}
	return nil
}

func (bridge *acceptedAgentErrorBridge) Receive(ctx context.Context, destination any) error {
	if bridge.reply != nil {
		encoded, _ := json.Marshal(bridge.reply)
		bridge.reply = nil
		return json.Unmarshal(encoded, destination)
	}
	return bridge.AgentBridge.Receive(ctx, destination)
}

func TestAcceptedAgentStartErrorRetainsExecutionOwnership(t *testing.T) {
	for _, acceptance := range []string{"accepted", ""} {
		name := acceptance
		if name == "" {
			name = "unknown_nonretryable"
		}
		t.Run(name, func(t *testing.T) {
			runtime := &acceptedAgentErrorRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), acceptance: acceptance}
			runtime.holdStarts.Store(true)
			repository := checkpointRecords()
			service, _ := checkpointService(t, runtime, repository, 1)

			got, err := service.Create(context.Background(), CreateRequest{
				OwnerID: "owner", SessionID: "session", IdempotencyKey: "accepted-error",
				Argv: []string{"sleep", "300"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != StateDispatching {
				t.Fatalf("accepted execution status = %s, want dispatching", got.Status)
			}
			service.mu.Lock()
			reservations, monitors := len(service.reservations), len(service.active)
			service.mu.Unlock()
			if reservations != 1 || monitors != 1 {
				t.Fatalf("accepted execution ownership = reservations %d monitors %d, want 1 and 1", reservations, monitors)
			}
			runtime.mu.Lock()
			remote := runtime.executions[got.ID]
			runtime.mu.Unlock()
			if remote.Status != StateRunning {
				t.Fatalf("accepted runtime execution = %s, want running", remote.Status)
			}
		})
	}
}

func TestAcceptedAgentRetryErrorRetainsMonitorUntilRemoteCompletion(t *testing.T) {
	runtime := &acceptedAgentErrorRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), acceptance: appRuntime.AgentAcceptanceAccepted}
	runtime.holdStarts.Store(true)
	runtime.dropStartRequest.Store(true)
	repository := checkpointRecords()
	service, _ := checkpointService(t, runtime, repository, 1)
	got, err := service.Create(context.Background(), CreateRequest{
		OwnerID: "owner", SessionID: "session", IdempotencyKey: "retry-accepted-error",
		Argv: []string{"sleep", "300"},
	})
	if err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	active := service.active[got.ID]
	service.mu.Unlock()
	if active == nil {
		t.Fatal("initial monitor was not installed")
	}
	deadline := time.After(time.Second)
	for runtime.subscriberCount(got.ID) == 0 {
		select {
		case <-active.done:
			t.Fatal("monitor released accepted execution ownership before completion")
		case <-deadline:
			t.Fatal("monitor did not resume the accepted execution subscription")
		case <-time.After(time.Millisecond):
		}
	}
	service.mu.Lock()
	_, reserved := service.reservations[got.ID]
	service.mu.Unlock()
	if !reserved {
		t.Fatal("accepted execution reservation was released before completion")
	}
}

type transientMonitorRepository struct {
	*executionRepo
	failRead             atomic.Bool
	failTerminalUpdate   atomic.Bool
	readFailureObserved  chan struct{}
	terminalUpdateFailed chan struct{}
	releaseTerminalError chan struct{}
	terminalCASConflict  bool
}

func (r *transientMonitorRepository) ExecutionByID(ctx context.Context, id string) (Record, error) {
	if r.failRead.CompareAndSwap(true, false) {
		if r.readFailureObserved != nil {
			close(r.readFailureObserved)
		}
		return Record{}, errors.New("temporary execution lookup failure")
	}
	return r.executionRepo.ExecutionByID(ctx, id)
}

func (r *transientMonitorRepository) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if to.Terminal() && r.failTerminalUpdate.CompareAndSwap(true, false) {
		if r.terminalUpdateFailed != nil {
			close(r.terminalUpdateFailed)
		}
		if r.releaseTerminalError != nil {
			select {
			case <-r.releaseTerminalError:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		}
		if r.terminalCASConflict {
			return false, nil
		}
		return false, errors.New("temporary execution projection failure")
	}
	return r.executionRepo.UpdateExecution(ctx, id, from, to, fields)
}

type delayedAcceptanceRuntime struct {
	*agentExecutionRuntime
	repository *transientMonitorRepository
	interleave atomic.Bool
}

func (r *delayedAcceptanceRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &delayedAcceptanceBridge{AgentBridge: bridge, runtime: r}, nil
}

type delayedAcceptanceBridge struct {
	appRuntime.AgentBridge
	runtime *delayedAcceptanceRuntime
}

func (b *delayedAcceptanceBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	if err := b.AgentBridge.Send(ctx, value); err != nil {
		return err
	}
	if message["type"] == "execution.subscribe" && b.runtime.interleave.CompareAndSwap(true, false) {
		id, _ := message["execution_id"].(string)
		b.runtime.starts.Add(1)
		b.runtime.set(id, agentExecution{ID: id, Status: StateRunning, RuntimeIncarnation: "incarnation", SupervisorPID: 1234})
		b.runtime.repository.failRead.Store(true)
	}
	return nil
}

func TestTransientStoreFailureAfterRuntimeNotFoundRetainsOwnership(t *testing.T) {
	record := checkpointJob("delayed-delivery", StateDispatching)
	record.RuntimeIncarnation = "incarnation"
	repository := &transientMonitorRepository{executionRepo: checkpointRecords(record)}
	runtime := &delayedAcceptanceRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), repository: repository}
	runtime.holdStarts.Store(true)
	runtime.interleave.Store(true)
	service, sessions := checkpointService(t, runtime, repository, 1)
	service.restoreReservation(record.ID, record.SessionID)
	service.startAgentMonitor(sessions.record, record)
	service.mu.Lock()
	active := service.active[record.ID]
	service.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for runtime.subscriberCount(record.ID) == 0 {
		select {
		case <-active.done:
			t.Fatal("monitor released ownership while durable state was unavailable")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("monitor did not retry the accepted execution subscription")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "blocked-by-live-process", Argv: []string{"/bin/true"}}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("second execution error = %v, want capacity rejection", err)
	}

	runtime.publish(record.ID, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "b2s="})
	waitAgentState(t, service, record.ID, StateSucceeded)
	select {
	case <-active.done:
	case <-time.After(time.Second):
		t.Fatal("monitor did not release ownership after durable terminal projection")
	}
	if _, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "after-completion", Argv: []string{"/bin/true"}}); err != nil {
		t.Fatalf("execution after durable completion: %v", err)
	}
}

func TestTerminalProjectionFailureRetainsOwnership(t *testing.T) {
	for _, test := range []struct {
		name     string
		conflict bool
	}{
		{name: "storage error"},
		{name: "CAS conflict", conflict: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &transientMonitorRepository{
				executionRepo:        checkpointRecords(),
				terminalUpdateFailed: make(chan struct{}),
				releaseTerminalError: make(chan struct{}),
				terminalCASConflict:  test.conflict,
			}
			runtime := newAgentExecutionRuntime()
			runtime.holdStarts.Store(true)
			service, _ := checkpointService(t, runtime, repository, 1)
			record, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "projection-retry", Argv: []string{"sleep", "300"}})
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(time.Second)
			for runtime.subscriberCount(record.ID) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("monitor did not subscribe")
				}
				time.Sleep(time.Millisecond)
			}
			repository.failTerminalUpdate.Store(true)
			runtime.publish(record.ID, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "b2s="})
			select {
			case <-repository.terminalUpdateFailed:
			case <-time.After(time.Second):
				t.Fatal("terminal projection did not reach repository")
			}
			if _, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "blocked-by-unprojected-result", Argv: []string{"/bin/true"}}); !errors.Is(err, ErrCapacity) {
				t.Fatalf("execution during failed terminal projection = %v, want capacity rejection", err)
			}
			close(repository.releaseTerminalError)
			waitAgentState(t, service, record.ID, StateSucceeded)
			service.mu.Lock()
			active := service.active[record.ID]
			service.mu.Unlock()
			select {
			case <-active.done:
			case <-time.After(time.Second):
				t.Fatal("monitor did not finish after terminal projection retry")
			}
			if _, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "after-projection", Argv: []string{"/bin/true"}}); err != nil {
				t.Fatalf("execution after terminal projection: %v", err)
			}
		})
	}
}

func TestShutdownDuringTransientMonitorBackoffReleasesOwnership(t *testing.T) {
	record := checkpointJob("shutdown-during-backoff", StateDispatching)
	record.RuntimeIncarnation = "incarnation"
	repository := &transientMonitorRepository{
		executionRepo:       checkpointRecords(record),
		readFailureObserved: make(chan struct{}),
	}
	runtime := &delayedAcceptanceRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), repository: repository}
	runtime.holdStarts.Store(true)
	runtime.interleave.Store(true)
	service, sessions := checkpointService(t, runtime, repository, 1)
	service.restoreReservation(record.ID, record.SessionID)
	service.startAgentMonitor(sessions.record, record)
	select {
	case <-repository.readFailureObserved:
	case <-time.After(time.Second):
		t.Fatal("monitor did not reach transient repository failure")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := service.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	reservations := len(service.reservations)
	live := service.liveMonitorLocked(record.ID)
	service.mu.Unlock()
	if reservations != 0 || live {
		t.Fatalf("shutdown retained monitor ownership: reservations=%d live=%v", reservations, live)
	}
	runtime.mu.Lock()
	remote := runtime.executions[record.ID]
	runtime.mu.Unlock()
	if remote.Status != StateRunning {
		t.Fatalf("shutdown changed persistent runtime operation to %s", remote.Status)
	}
	durable, err := repository.ExecutionByID(context.Background(), record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if durable.Status.Terminal() {
		t.Fatalf("shutdown fabricated terminal durable state %s", durable.Status)
	}
	if runtime.starts.Load() != 1 {
		t.Fatalf("persistent operation starts = %d, want 1", runtime.starts.Load())
	}
}

type admissionReplayRuntime struct {
	*agentExecutionRuntime
	explicit bool
}

func (runtime *admissionReplayRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &admissionReplayBridge{AgentBridge: bridge, runtime: runtime}, nil
}

type admissionReplayBridge struct {
	appRuntime.AgentBridge
	runtime *admissionReplayRuntime
	reply   map[string]any
}

func (bridge *admissionReplayBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	if message["type"] == "execution.start" {
		bridge.reply = map[string]any{
			"type": "error", "request_id": message["request_id"],
			"code": "admission_closed", "message": "sandbox lifecycle admission is closed",
		}
		if bridge.runtime.explicit {
			bridge.reply["acceptance"] = appRuntime.AgentAcceptanceRejectedBeforeAcceptance
		}
		return nil
	}
	if err := bridge.AgentBridge.Send(ctx, value); err != nil {
		return err
	}
	if message["type"] == "execution.inspect" {
		// The first inspect observed absence, but another delivery accepted the
		// same durable operation before recovery consumed that observation.
		bridge.runtime.set(message["execution_id"].(string), agentExecution{
			ID: message["execution_id"].(string), Status: StateRunning, RuntimeIncarnation: "incarnation",
		})
	}
	return nil
}

func (bridge *admissionReplayBridge) Receive(ctx context.Context, destination any) error {
	if bridge.reply != nil {
		encoded, _ := json.Marshal(bridge.reply)
		bridge.reply = nil
		return json.Unmarshal(encoded, destination)
	}
	return bridge.AgentBridge.Receive(ctx, destination)
}

func TestAdmissionAttemptCannotFinalizeConcurrentlyAcceptedExecution(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		name := "implicit"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			runtime := &admissionReplayRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), explicit: explicit}
			record := checkpointJob("pending", StateDispatching)
			record.RuntimeIncarnation = "incarnation"
			repository := checkpointRecords(record)
			service, sessions := checkpointService(t, runtime, repository, 1)
			_, _ = service.reconcileAgentExecution(context.Background(), sessions.record, record)
			current, err := repository.ExecutionByID(context.Background(), record.ID)
			if err != nil {
				t.Fatal(err)
			}
			runtime.mu.Lock()
			remote := runtime.executions[record.ID]
			runtime.mu.Unlock()
			if current.Status.Terminal() && remote.Status == StateRunning {
				t.Fatalf("admission attempt finalized live execution as %s", current.Status)
			}
		})
	}
}

func TestScopedRecoveryDoesNotCancelLiveReplayMonitor(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	record := checkpointJob("scoped-live-monitor", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	repository := checkpointRecords(record)
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: intPointer(0)})
	service, _ := checkpointService(t, runtime, repository, 4)
	monitorCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	active := &activeExecution{cancel: cancel, done: make(chan struct{})}
	service.active[record.ID] = active
	service.restoreReservation(record.ID, record.SessionID)
	if err := service.RecoverSession(context.Background(), agentSessionRecord()); err != nil {
		t.Fatal(err)
	}
	if monitorCtx.Err() != nil {
		t.Fatalf("scoped recovery canceled the live replay owner: %v", monitorCtx.Err())
	}
}

type recoveryOwnershipRuntime struct {
	*agentExecutionRuntime
	inspections atomic.Int32
	reached     [3]chan struct{}
	release     [3]chan struct{}
}

func (r *recoveryOwnershipRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	return &recoveryOwnershipBridge{AgentBridge: bridge, runtime: r, index: -1}, err
}

type recoveryOwnershipBridge struct {
	appRuntime.AgentBridge
	runtime *recoveryOwnershipRuntime
	index   int
}

func (b *recoveryOwnershipBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(raw, &message)
	switch message["type"] {
	case "execution.inspect":
		b.index = int(b.runtime.inspections.Add(1)) - 1
	case "execution.subscribe", "execution.read":
		b.index = 2
	}
	return b.AgentBridge.Send(ctx, value)
}

func (b *recoveryOwnershipBridge) Receive(ctx context.Context, target any) error {
	if err := b.AgentBridge.Receive(ctx, target); err != nil {
		return err
	}
	if b.index >= 0 && b.index < len(b.runtime.reached) {
		index := b.index
		b.index = -1
		select {
		case <-b.runtime.reached[index]:
		default:
			close(b.runtime.reached[index])
		}
		select {
		case <-b.runtime.release[index]:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func waitRecoveryOwnershipSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatal("recovery ownership barrier timed out")
	}
}

func TestScopedRecoveryCannotCancelMonitorAcquiredDuringInspection(t *testing.T) {
	runtime := &recoveryOwnershipRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	for index := range runtime.reached {
		runtime.reached[index] = make(chan struct{})
		runtime.release[index] = make(chan struct{})
	}
	record := checkpointJob("recovery-owner", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	repository := checkpointRecords(record)
	service, _ := checkpointService(t, runtime, repository, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	globalDone := make(chan error, 1)
	go func() { globalDone <- service.Reconcile(ctx) }()
	waitRecoveryOwnershipSignal(t, runtime.reached[0])
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: intPointer(0)})
	runtime.mu.Lock()
	runtime.output[record.ID] = []agentOutputChunk{{Cursor: 1, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte("last output\n"))}}
	runtime.mu.Unlock()
	scopedDone := make(chan error, 1)
	go func() { scopedDone <- service.RecoverSession(ctx, agentSessionRecord()) }()
	waitRecoveryOwnershipSignal(t, runtime.reached[1])
	close(runtime.release[0])
	waitRecoveryOwnershipSignal(t, runtime.reached[2])
	if err := <-globalDone; err != nil {
		t.Fatal(err)
	}
	close(runtime.release[1])
	if err := <-scopedDone; err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	active, ok := service.active[record.ID]
	done := active.done
	service.mu.Unlock()
	if !ok {
		t.Fatal("monitor ownership disappeared")
	}
	select {
	case <-done:
		t.Fatal("scoped recovery canceled monitor before its final replay")
	default:
	}
	close(runtime.release[2])
	waitRecoveryOwnershipSignal(t, done)
	events := readTestOutput(t, service, record.ID)
	if len(events) != 1 {
		t.Fatalf("final replay output=%+v", events)
	}
	decoded, decodeErr := base64.StdEncoding.DecodeString(events[0].Data)
	if decodeErr != nil || string(decoded) != "last output\n" {
		t.Fatalf("final replay output=%+v", events)
	}
}

func TestScopedRecoveryIsRejectedAfterShutdown(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	record := checkpointJob("scoped-after-shutdown", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	repository := checkpointRecords(record)
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: intPointer(0)})
	service, _ := checkpointService(t, runtime, repository, 4)
	if err := service.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverSession(context.Background(), agentSessionRecord()); !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("RecoverSession after Shutdown error=%v, want ErrShuttingDown", err)
	}
	got, _ := repository.ExecutionByID(context.Background(), record.ID)
	if got.Status != StateRunning {
		t.Fatalf("recovery mutated terminal record after shutdown: %s", got.Status)
	}
}

func TestAgentExecutionRetriesWhenInitialStartWasNotDelivered(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.dropStartRequest.Store(true)
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	record, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "not-delivered", Argv: []string{"/bin/true"}})
	if err != nil {
		t.Fatal(err)
	}
	waitAgentState(t, service, record.ID, StateSucceeded)
	if runtime.starts.Load() != 1 {
		t.Fatalf("agent starts = %d, want exactly one", runtime.starts.Load())
	}
}

func TestDeleteIntentImmediatelyClosesNewExecutionAdmission(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sandbox := agentSessionRecord()
	now := time.Now().UTC()
	sandbox.Lifecycle = session.NewLifecycle(sandbox.ID, now)
	sandbox.Lifecycle.OwnerGeneration = 1
	sandbox.Lifecycle.ResourcesRecoveredGeneration = 1
	sandbox.Lifecycle.Provision.Step = session.StepComplete
	sandbox.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "delete-session", RequestedAt: now}
	sessionRepo := &executionSessionRepo{record: sandbox}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))

	_, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "blocked", Argv: []string{"/bin/true"}})
	if !errors.Is(err, ErrCapacity) || !errors.Is(err, ErrSandboxDeleting) {
		t.Fatalf("execution create after durable delete intent error = %v", err)
	}
	if runtime.starts.Load() != 0 {
		t.Fatalf("runtime execution started after delete intent: %d", runtime.starts.Load())
	}
}

// A Create refusal says why, so a conversation knows whether to
// wait. A sandbox being deleted is also not ready and is reported as being
// deleted; one that is not ready (failed, deleting) or a store error while
// reading it are told apart; only a missing sandbox is not found.
func TestCreateRefusalNamesWhyTheSandboxCannotTakeIt(t *testing.T) {
	now := time.Now().UTC()
	ready := func() session.Record {
		sandbox := agentSessionRecord()
		sandbox.Lifecycle = session.NewLifecycle(sandbox.ID, now)
		sandbox.Lifecycle.OwnerGeneration = 1
		sandbox.Lifecycle.ResourcesRecoveredGeneration = 1
		sandbox.Lifecycle.Provision.Step = session.StepComplete
		return sandbox
	}
	for _, c := range []struct {
		name    string
		change  func(*session.Record, *executionSessionRepo)
		want    error
		capable bool // errors.Is(err, ErrCapacity)
	}{
		{"failed", func(r *session.Record, _ *executionSessionRepo) {
			r.Status, r.RuntimeReachable = session.StateFailed, false
		}, ErrSandboxNotReady, true},
		{"incompatible", func(r *session.Record, _ *executionSessionRepo) { r.Status = session.StateIncompatible }, ErrSandboxNotReady, true},
		{"recovering", func(r *session.Record, _ *executionSessionRepo) {
			r.Status, r.RuntimeReachable = session.StateFailed, false
			r.Lifecycle.Recovery = &session.RecoveryLifecycle{State: session.RecoveryRecovering, Trigger: "container_stopped"}
		}, ErrSandboxNotReady, true},
		{"recovery required", func(r *session.Record, _ *executionSessionRepo) {
			r.Status, r.RuntimeReachable = session.StateFailed, false
			r.Lifecycle.Recovery = &session.RecoveryLifecycle{State: session.RecoveryRequired, Trigger: "container_stopped", ReasonCode: session.RecoveryVolumeMissing}
		}, ErrSandboxRecoveryRequired, true},
		{"earlier in-place failure given its verdict", func(r *session.Record, _ *executionSessionRepo) {
			r.Status, r.RuntimeReachable, r.Failure = session.StateFailed, false, "sandbox runtime identity changed; automatic replacement is disabled"
			r.Lifecycle.Recovery = &session.RecoveryLifecycle{State: session.RecoveryRequired, Trigger: "runtime_changed", ReasonCode: session.RecoveryRestartedInPlace}
		}, ErrSandboxRecoveryRequired, true},
		{"failed for another reason", func(r *session.Record, _ *executionSessionRepo) {
			r.Status, r.RuntimeReachable = session.StateFailed, false
		}, ErrSandboxNotReady, true},
		{"resources not recovered", func(r *session.Record, _ *executionSessionRepo) { r.Lifecycle.ResourcesRecoveredGeneration = 0 }, ErrSandboxNotReady, true},
		{"deleting and not ready", func(r *session.Record, _ *executionSessionRepo) { r.Status = session.StateDeleting }, ErrSandboxDeleting, true},
		{"deleted", func(r *session.Record, _ *executionSessionRepo) { r.Status = session.StateDeleted }, ErrSandboxDeleting, true},
		{"store error", func(_ *session.Record, repo *executionSessionRepo) {
			repo.loadErr = errors.New("server selection timeout")
		}, nil, false},
		{"not found", func(_ *session.Record, repo *executionSessionRepo) { repo.loadErr = session.ErrNotFound }, ErrNotFound, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			sandbox := ready()
			sessionRepo := &executionSessionRepo{}
			c.change(&sandbox, sessionRepo)
			sessionRepo.record = sandbox
			sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
			repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
			service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			_, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "refused", Argv: []string{"/bin/true"}})
			if err == nil || errors.Is(err, ErrCapacity) != c.capable || (c.want != nil && !errors.Is(err, c.want)) ||
				(c.want == nil && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrSandboxNotReady))) {
				t.Fatalf("error = %v, want %v (capacity %v)", err, c.want, c.capable)
			}
			if runtime.starts.Load() != 0 {
				t.Fatalf("runtime execution started: %d", runtime.starts.Load())
			}
		})
	}
}

func TestAgentExecutionCancelAfterManagerRestart(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{"job": {ID: "job", OwnerID: "owner", SessionID: "session", IdempotencyKey: "job", SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo", Status: StateRunning, RuntimeIncarnation: "incarnation"}}, keys: map[string]string{"session:job": "job"}}
	runtime.set("job", agentExecution{ID: "job", Status: StateRunning, RuntimeIncarnation: "incarnation"})
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := service.Cancel(context.Background(), "owner", "job"); err != nil {
		t.Fatal(err)
	}
	waitAgentState(t, service, "job", StateCanceled)
}

func TestAgentExecutionResumesDurableCancellationAfterManagerRestart(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{"job": {ID: "job", OwnerID: "owner", SessionID: "session", IdempotencyKey: "job", SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "30"}, WorkingDir: "/workspace/repo", Status: StateCanceling, RuntimeIncarnation: "incarnation"}}, keys: map[string]string{"session:job": "job"}}
	runtime.set("job", agentExecution{ID: "job", Status: StateRunning, RuntimeIncarnation: "incarnation"})
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitAgentState(t, service, "job", StateCanceled)
}

func TestAgentDurableReplayWithoutBackendCache(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.set("done", agentExecution{ID: "done", Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: intPointer(0)})
	runtime.output["done"] = []agentOutputChunk{{Cursor: 1, Stream: "stdout", Data: "aGVsbG8K"}}
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{"done": {ID: "done", OwnerID: "owner", SessionID: "session", Status: StateSucceeded, RuntimeIncarnation: "incarnation"}}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	events := readTestOutput(t, service, "done")
	record, err := service.Get(context.Background(), "owner", "done")
	truncated := false
	if err != nil || truncated || record.Status != StateSucceeded || len(events) != 1 || events[0].Data != "aGVsbG8K" || events[0].Encoding != "base64" {
		t.Fatalf("replay=%+v record=%+v truncated=%v err=%v", events, record, truncated, err)
	}
}

func TestAgentMonitorRetainsLiveOutputWithoutRequestID(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.set("job", agentExecution{ID: "job", Status: StateRunning, RuntimeIncarnation: "incarnation"})
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{"job": {ID: "job", OwnerID: "owner", SessionID: "session", Status: StateRunning, RuntimeIncarnation: "incarnation"}}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for runtime.subscriberCount("job") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("execution monitor did not subscribe")
		}
		time.Sleep(time.Millisecond)
	}
	runtime.publish("job", agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "bGl2ZS1vdXRwdXQ="})
	waitAgentState(t, service, "job", StateSucceeded)
	events := readTestOutput(t, service, "job")
	active := service.active["job"] != nil
	if !active || len(events) != 1 || events[0].Data != "bGl2ZS1vdXRwdXQ=" || events[0].Encoding != "base64" {
		t.Fatalf("live events=%+v active=%v", events, active)
	}
}

func TestDispatchPersistsTargetIncarnationBeforeLostAcknowledgement(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	runtime.loseStartAck.Store(true)
	record := checkpointJob("job", StateQueued)
	repository := checkpointRecords(record)
	service, _ := checkpointService(t, runtime, repository, 4)
	if _, err := service.dispatchAgent(context.Background(), agentSessionRecord(), record, 0); err == nil {
		t.Fatal("fixture must lose the start acknowledgement")
	}
	durable, _ := repository.ExecutionByID(context.Background(), record.ID)
	if durable.RuntimeIncarnation != "incarnation" {
		t.Fatalf("durable target incarnation=%q", durable.RuntimeIncarnation)
	}

	replacement := newAgentExecutionRuntime()
	replacement.holdStarts.Store(true)
	replacementService, sessionRepository := checkpointService(t, replacement, repository, 4)
	sessionRepository.record.RuntimeIncarnation = "replacement"
	reconciled, err := replacementService.reconcileAgentExecution(context.Background(), sessionRepository.record, durable)
	if err != nil || reconciled.Status != StateLost || replacement.starts.Load() != 0 {
		t.Fatalf("reconcile=%+v starts=%d error=%v", reconciled, replacement.starts.Load(), err)
	}
}

func TestScopedRuntimeLossStopsLiveMonitorAndReleasesCapacity(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	record := checkpointJob("lost-live-job", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	repository := checkpointRecords(record)
	service, sessionRepository := checkpointService(t, runtime, repository, 1)
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for runtime.subscriberCount(record.ID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("execution monitor did not subscribe")
		}
		time.Sleep(time.Millisecond)
	}

	sandbox := sessionRepository.record
	sandbox.Status = session.StateFailed
	sandbox.RuntimeReachable = false
	sandbox.ActiveExecutions = 1
	sessionRepository.record = sandbox
	if err := service.RecoverSession(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}

	lost, err := repository.ExecutionByID(context.Background(), record.ID)
	if err != nil || lost.Status != StateLost {
		t.Fatalf("lost execution=%+v error=%v", lost, err)
	}
	service.mu.Lock()
	outstanding := service.outstanding
	_, reserved := service.reservations[record.ID]
	service.mu.Unlock()
	if outstanding != 0 || reserved {
		t.Fatalf("runtime-loss capacity outstanding=%d reserved=%v", outstanding, reserved)
	}
	sessionRepository.mu.Lock()
	activeExecutions := sessionRepository.record.ActiveExecutions
	sessionRepository.mu.Unlock()
	if activeExecutions != 0 {
		t.Fatalf("runtime-loss activity projection=%d, want 0", activeExecutions)
	}
}

type delayedActivityRuntime struct {
	*agentExecutionRuntime
	listCaptured chan struct{}
	release      chan struct{}
	once         sync.Once
}

func (r *delayedActivityRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &delayedActivityBridge{AgentBridge: bridge, runtime: r}, nil
}

type delayedActivityBridge struct {
	appRuntime.AgentBridge
	runtime *delayedActivityRuntime
	isList  bool
}

func (b *delayedActivityBridge) Send(ctx context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(encoded, &request)
	if err := b.AgentBridge.Send(ctx, value); err != nil {
		return err
	}
	if request["type"] == "execution.list" {
		b.isList = true
		b.runtime.once.Do(func() { close(b.runtime.listCaptured) })
	}
	return nil
}

func (b *delayedActivityBridge) Receive(ctx context.Context, destination any) error {
	if b.isList {
		select {
		case <-b.runtime.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.AgentBridge.Receive(ctx, destination)
}

func TestCompletedMonitorCannotOverwriteRuntimeLossActivity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	runtime := &delayedActivityRuntime{
		agentExecutionRuntime: newAgentExecutionRuntime(),
		listCaptured:          make(chan struct{}),
		release:               make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(runtime.release) }) }
	defer release()

	completed := checkpointJob("finished", StateRunning)
	completed.RuntimeIncarnation = "incarnation"
	running := checkpointJob("still-running", StateRunning)
	running.RuntimeIncarnation = "incarnation"
	zero := 0
	runtime.set(completed.ID, agentExecution{ID: completed.ID, Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: &zero})
	runtime.set(running.ID, agentExecution{ID: running.ID, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	repository := checkpointRecords(completed, running)
	service, sessions := checkpointService(t, runtime, repository, 2)
	sessions.mu.Lock()
	sandbox := sessions.record
	sessions.mu.Unlock()
	service.startAgentMonitor(sandbox, completed)
	service.mu.Lock()
	monitor := service.active[completed.ID]
	service.mu.Unlock()
	if monitor == nil {
		t.Fatal("monitor not started")
	}

	select {
	case <-runtime.listCaptured:
	case <-ctx.Done():
		t.Fatal("monitor did not reach final activity refresh", ctx.Err())
	}
	sessions.mu.Lock()
	sessions.record.Status = session.StateFailed
	sessions.record.RuntimeReachable = false
	sandbox = sessions.record
	sessions.mu.Unlock()
	if err := service.RecoverSession(ctx, sandbox); err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case <-monitor.done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sessions.mu.Lock()
	after := sessions.record.ActiveExecutions
	sessions.mu.Unlock()
	if after != 0 {
		t.Fatalf("stale monitor overwrote runtime-loss activity: got %d, want 0", after)
	}
}

type lostAgentRuntime struct {
	*agentExecutionRuntime
	opens atomic.Int32
}

func (r *lostAgentRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.opens.Add(1)
	return nil, appRuntime.ErrSandboxContainerStopped
}

func TestRuntimeLossRecoveryCompletesWithoutLostAgent(t *testing.T) {
	runtime := &lostAgentRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	record := checkpointJob("lost-activity", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	repository := checkpointRecords(record)
	service, sessions := checkpointService(t, runtime, repository, 1)
	sessions.record.Status = session.StateFailed
	sessions.record.RuntimeReachable = false
	sessions.record.ActiveExecutions = 1
	sandbox := sessions.record

	monitorCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.active[record.ID] = &activeExecution{cancel: cancel, done: make(chan struct{})}
	service.restoreReservation(record.ID, sandbox.ID)

	if err := service.RecoverSession(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
	if err := service.RecoverSession(context.Background(), sandbox); err != nil {
		t.Fatalf("repeated recovery: %v", err)
	}
	got, err := repository.ExecutionByID(context.Background(), record.ID)
	if err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	outstanding := service.outstanding
	service.mu.Unlock()
	sessions.mu.Lock()
	activeExecutions := sessions.record.ActiveExecutions
	sessions.mu.Unlock()
	if got.Status != StateLost || outstanding != 0 || monitorCtx.Err() == nil || activeExecutions != 0 {
		t.Fatalf("loss recovery state=%s outstanding=%d monitor_error=%v active_executions=%d", got.Status, outstanding, monitorCtx.Err(), activeExecutions)
	}
	if runtime.opens.Load() != 0 {
		t.Fatalf("lost runtime bridge attempts=%d, want 0", runtime.opens.Load())
	}
}

func TestRuntimeLossActivityWriteFailureRemainsRetryable(t *testing.T) {
	runtime := &lostAgentRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	record := checkpointJob("lost-activity-retry", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	repository := checkpointRecords(record)
	service, sessions := checkpointService(t, runtime, repository, 1)
	sessions.record.Status = session.StateFailed
	sessions.record.RuntimeReachable = false
	sessions.record.ActiveExecutions = 1
	sessions.activeProjectionErr = errors.New("activity store unavailable")

	if err := service.RecoverSession(context.Background(), sessions.record); !errors.Is(err, sessions.activeProjectionErr) {
		t.Fatalf("first recovery error=%v", err)
	}
	sessions.activeProjectionErr = nil
	if err := service.RecoverSession(context.Background(), sessions.record); err != nil {
		t.Fatalf("retry recovery: %v", err)
	}
	if runtime.opens.Load() != 0 {
		t.Fatalf("lost runtime bridge attempts=%d, want 0", runtime.opens.Load())
	}
	sessions.mu.Lock()
	activeExecutions := sessions.record.ActiveExecutions
	sessions.mu.Unlock()
	if activeExecutions != 0 {
		t.Fatalf("activity projection after retry=%d, want 0", activeExecutions)
	}
}

func TestRecoveryCountsEveryRunningExecutionAfterLimitDecrease(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	repository := checkpointRecords()
	for _, id := range []string{"old-a", "old-b", "old-c"} {
		record := checkpointJob(id, StateRunning)
		record.RuntimeIncarnation = "incarnation"
		repository.records[id] = record
		runtime.set(id, agentExecution{ID: id, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	}
	service, _ := checkpointService(t, runtime, repository, 1)
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	count := service.outstanding
	service.mu.Unlock()
	if count != 3 {
		t.Fatalf("reconstructed outstanding=%d, want 3", count)
	}
	if _, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "extra", Argv: []string{"true"}}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("new execution admitted over lowered limit: %v", err)
	}
}

func TestDurableCancellationRetriesWhileMonitorIsConnected(t *testing.T) {
	runtime := &checkpointCancelRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	runtime.holdStarts.Store(true)
	service, _ := checkpointService(t, runtime, checkpointRecords(), 4)
	record, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "cancel", Argv: []string{"sleep", "300"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Cancel(context.Background(), "owner", record.ID); err == nil {
		t.Fatal("fixture must lose the first cancellation")
	}
	for range 3 {
		if err := service.Reconcile(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	current, _ := service.Get(context.Background(), "owner", record.ID)
	if runtime.cancelCalls.Load() != 2 || current.Status != StateCanceled {
		t.Fatalf("cancel calls=%d state=%s", runtime.cancelCalls.Load(), current.Status)
	}
}

func TestCompletedExecutionDrainsEveryReplayPage(t *testing.T) {
	runtime := &checkpointPagedRuntime{}
	service, _ := checkpointService(t, runtime, checkpointRecords(checkpointJob("done", StateRunning)), 4)
	service.active["done"] = &activeExecution{cancel: func() {}, done: make(chan struct{})}
	defer delete(service.active, "done")
	after := uint64(0)
	ended, err := service.monitorAgentConnection(context.Background(), agentSessionRecord(), checkpointJob("done", StateRunning), &after)
	if err != nil || !ended || runtime.subscriptions.Load() != 2 || after != 2 {
		t.Fatalf("ended=%v pages=%d cursor=%d error=%v", ended, runtime.subscriptions.Load(), after, err)
	}
}

func TestExecutionOutputPreservesSplitUTF8AndBinaryBytes(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	service, _ := checkpointService(t, runtime, checkpointRecords(Record{ID: "bytes", OwnerID: "owner", SessionID: "session", RuntimeIncarnation: "incarnation", Status: StateSucceeded}), 4)
	runtime.set("bytes", agentExecution{ID: "bytes", RuntimeIncarnation: "incarnation", Status: StateSucceeded})
	service.active["bytes"] = &activeExecution{cancel: func() {}, done: make(chan struct{})}
	defer delete(service.active, "bytes")
	runtime.output["bytes"] = []agentOutputChunk{{Cursor: 1, Stream: "stdout", Data: "4g=="}, {Cursor: 2, Stream: "stdout", Data: "gqwA/w=="}}
	events := readTestOutput(t, service, "bytes")
	var received []byte
	for _, event := range events {
		wire, _ := json.Marshal(event)
		var decoded Event
		if err := json.Unmarshal(wire, &decoded); err != nil || decoded.Encoding != "base64" {
			t.Fatalf("wire event=%s error=%v", wire, err)
		}
		chunk, err := base64.StdEncoding.DecodeString(decoded.Data)
		if err != nil {
			t.Fatal(err)
		}
		received = append(received, chunk...)
	}
	if !slices.Equal(received, []byte{0xe2, 0x82, 0xac, 0x00, 0xff}) {
		t.Fatalf("received bytes=%x", received)
	}
}

func TestLateObservationCannotReopenCompletedExecution(t *testing.T) {
	for _, terminalState := range []State{StateSucceeded, StateFailed, StateCanceled, StateLost} {
		t.Run(string(terminalState), func(t *testing.T) {
			record := checkpointJob("completed-"+string(terminalState), terminalState)
			record.RuntimeIncarnation = "incarnation"
			record.ExitCode = intPointer(0)
			repository := checkpointRecords(record)
			service, _ := checkpointService(t, newAgentExecutionRuntime(), repository, 4)
			if _, err := service.applyAgentProjection(context.Background(), record, agentExecution{ID: record.ID, Status: StateRunning, RuntimeIncarnation: "incarnation", LatestCursor: 3}); err != nil {
				t.Fatal(err)
			}
			durable, _ := service.Get(context.Background(), "owner", record.ID)
			if durable.Status != terminalState || durable.LatestCursor != 3 {
				t.Fatalf("late projection changed terminal result: %+v", durable)
			}
		})
	}
}

func checkpointService(t *testing.T, runtime appRuntime.SandboxRuntime, repository Repository, capacity int) (*Service, *executionSessionRepo) {
	t.Helper()
	sessionRepository := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepository, runtime, executionProvisioner{}, executionImages{})
	service, err := NewService(repository, sessions, runtime, capacity, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = service.Shutdown(ctx)
	})
	return service, sessionRepository
}

func checkpointRecords(records ...Record) *executionRepo {
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	for _, record := range records {
		repository.records[record.ID] = record
		repository.keys[record.SessionID+":"+record.IdempotencyKey] = record.ID
	}
	return repository
}

func checkpointJob(id string, status State) Record {
	return Record{ID: id, OwnerID: "owner", SessionID: "session", IdempotencyKey: id, SpecFingerprint: strings.Repeat("a", 64), Argv: []string{"sleep", "300"}, WorkingDir: "/workspace/repo", Status: status}
}

type checkpointPagedRuntime struct {
	executionRuntime
	subscriptions atomic.Int32
}

type checkpointCancelRuntime struct {
	*agentExecutionRuntime
	cancelCalls atomic.Int32
}

func (runtime *checkpointCancelRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	return &checkpointCancelBridge{AgentBridge: bridge, runtime: runtime}, err
}

type checkpointCancelBridge struct {
	appRuntime.AgentBridge
	runtime *checkpointCancelRuntime
}

func (bridge *checkpointCancelBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(raw, &message)
	if message["type"] == "execution.cancel" && bridge.runtime.cancelCalls.Add(1) == 1 {
		return io.ErrUnexpectedEOF
	}
	return bridge.AgentBridge.Send(ctx, value)
}

func (runtime *checkpointPagedRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &checkpointPagedBridge{runtime: runtime}, nil
}

type checkpointPagedBridge struct {
	runtime *checkpointPagedRuntime
	reply   any
}

func (*checkpointPagedBridge) Identity() appRuntime.AgentIdentity { return appRuntime.AgentIdentity{} }
func (*checkpointPagedBridge) Close() error                       { return nil }
func (bridge *checkpointPagedBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	page := bridge.runtime.subscriptions.Add(1)
	bridge.reply = map[string]any{
		"type": "execution.subscribe.result", "request_id": request["request_id"],
		"execution": map[string]any{"id": "done", "status": "succeeded", "exit_code": 0, "runtime_incarnation": "incarnation", "output_complete": true},
		"output":    map[string]any{"chunks": []map[string]any{{"cursor": page, "stream": "stdout", "data": "eA=="}}, "has_more": page < 2, "next_cursor": page, "earliest_cursor": 1, "latest_cursor": 2},
	}
	return nil
}
func (bridge *checkpointPagedBridge) Receive(_ context.Context, target any) error {
	raw, _ := json.Marshal(bridge.reply)
	return json.Unmarshal(raw, target)
}

func TestExecutionListUsesStableCursor(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	base := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	repository := &executionRepo{records: map[string]Record{
		"c": {ID: "c", OwnerID: "owner", SessionID: "session", CreatedAt: base.Add(time.Second)},
		"b": {ID: "b", OwnerID: "owner", SessionID: "session", CreatedAt: base},
		"a": {ID: "a", OwnerID: "owner", SessionID: "session", CreatedAt: base},
	}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	first, err := service.List(context.Background(), "owner", "session", "", 2)
	if err != nil || len(first.Executions) != 2 || first.Executions[0].ID != "c" || first.Executions[1].ID != "b" || first.NextCursor == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	second, err := service.List(context.Background(), "owner", "session", first.NextCursor, 2)
	if err != nil || len(second.Executions) != 1 || second.Executions[0].ID != "a" || second.NextCursor != "" {
		t.Fatalf("second page = %+v, %v", second, err)
	}
	if _, err := service.List(context.Background(), "owner", "session", "not-a-cursor", 2); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid cursor error = %v", err)
	}
}

func TestAgentExecutionAdmissionIsBoundedAndShutdownOnlyDetaches(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	started, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "first", Argv: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "second", Argv: []string{"true"}}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("second execution error=%v, want capacity rejection", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := service.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	remote := runtime.executions[started.ID]
	runtime.mu.Unlock()
	if remote.Status != StateRunning {
		t.Fatalf("shutdown changed agent process status to %s", remote.Status)
	}
}

func agentSessionRecord() session.Record {
	identity := processSpecExecutionIdentity()
	return session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: identity.ProcessProfile, RuntimeReachable: true}
}
func intPointer(value int) *int { return &value }
func waitAgentState(t *testing.T, service *Service, id string, want State) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		record, _ := service.Get(context.Background(), "owner", id)
		if record.Status == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	record, _ := service.Get(context.Background(), "owner", id)
	t.Fatalf("execution state=%s, want %s", record.Status, want)
}

type agentExecutionRuntime struct {
	executionRuntime
	startRequests    []map[string]any
	mu               sync.Mutex
	executions       map[string]agentExecution
	output           map[string][]agentOutputChunk
	subscribers      map[string][]chan map[string]any
	starts           atomic.Int32
	loseStartAck     atomic.Bool
	dropStartRequest atomic.Bool
	holdStarts       atomic.Bool
	cancelReasons    []string
	// releases are the executions asked to release their resources.
	releases []string
	// inputs counts live input writes; refuseInput answers accepted:false
	// without writing, loseInputAck writes and then loses the reply.
	inputs       atomic.Int32
	refuseInput  atomic.Bool
	loseInputAck atomic.Bool
	// backpressureInput answers input_backpressure without writing;
	// failOpen makes the runtime bridge fail to open.
	backpressureInput atomic.Bool
	failOpen          atomic.Bool
	// closedInput answers input_closed (plain input) or not_attempted
	// (sequenced input); sequences are the sequenced input of each execution,
	// resolved like the runtime agent; noInputOnce answers it as unknown;
	// wrongEcho answers it for another sequence.
	closedInput atomic.Bool
	sequences   map[string]*inputSequence
	noInputOnce atomic.Bool
	wrongEcho   atomic.Bool
	// failAfterWrite writes and then answers runtime_error; writeFails
	// begins the write and answers it attempted, failed (no written).
	failAfterWrite atomic.Bool
	writeFails     atomic.Bool
	// identify changes the identity a bridge announces; peerReplies are the
	// peer-channel answers the runtime was sent.
	identify    func(*appRuntime.AgentIdentity)
	peerReplies []map[string]any
}

type inputSequence struct {
	seq          int64
	data, result string
	reason       string
}

func newAgentExecutionRuntime() *agentExecutionRuntime {
	return &agentExecutionRuntime{executions: map[string]agentExecution{}, output: map[string][]agentOutputChunk{}, subscribers: map[string][]chan map[string]any{}}
}
func (r *agentExecutionRuntime) set(id string, value agentExecution) {
	r.mu.Lock()
	r.executions[id] = completeAgentExecutionProfile(value)
	r.mu.Unlock()
}
func completeAgentExecutionProfile(value agentExecution) agentExecution {
	if value.Status.Terminal() && !value.OutputIncomplete && !value.OutputUnavailable {
		value.OutputComplete = true
	}
	if value.ProcessProfileID == "" {
		value.ProcessProfileID = "sandbox-user-v1"
		value.ProcessProfileDigest = strings.Repeat("a", 64)
		value.ProcessSpecDigest = strings.Repeat("b", 64)
	}
	return value
}
func (r *agentExecutionRuntime) subscriberCount(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.subscribers[id])
}
func (r *agentExecutionRuntime) publish(id string, output agentOutputChunk) {
	r.mu.Lock()
	execution := r.executions[id]
	r.output[id] = append(r.output[id], output)
	execution.EarliestCursor = 1
	execution.LatestCursor = output.Cursor
	zero := 0
	execution.Status = StateSucceeded
	execution.OutputComplete = true
	execution.ExitCode = &zero
	now := time.Now().UTC()
	execution.FinishedAt = &now
	r.executions[id] = execution
	subscribers := slices.Clone(r.subscribers[id])
	r.mu.Unlock()
	for _, subscriber := range subscribers {
		subscriber <- map[string]any{"type": "execution.output", "execution_id": id, "cursor": output.Cursor, "stream": output.Stream, "data": output.Data}
		subscriber <- map[string]any{"type": "execution.state", "execution": execution}
	}
}
func (r *agentExecutionRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.failOpen.Load() {
		return nil, errors.New("runtime bridge negotiation failed")
	}
	identity := processSpecExecutionIdentity()
	if r.identify != nil {
		r.identify(&identity)
	}
	return &agentExecutionBridge{runtime: r, queue: make(chan map[string]any, 8), identity: identity}, nil
}

func processSpecExecutionIdentity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "installation", SessionID: "session", Role: appRuntime.RoleWorkspace, Incarnation: "incarnation", Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: &appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}}
}

type agentExecutionBridge struct {
	runtime     *agentExecutionRuntime
	queue       chan map[string]any
	identity    appRuntime.AgentIdentity
	closed      atomic.Bool
	loseReceive atomic.Bool
}

func (b *agentExecutionBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (b *agentExecutionBridge) Send(_ context.Context, value any) error {
	encoded, _ := json.Marshal(value)
	var message map[string]any
	_ = json.Unmarshal(encoded, &message)
	kind, _ := message["type"].(string)
	requestID, _ := message["request_id"].(string)
	id, _ := message["execution_id"].(string)
	b.runtime.mu.Lock()
	defer b.runtime.mu.Unlock()
	switch kind {
	case "execution.start":
		b.runtime.startRequests = append(b.runtime.startRequests, message)
		if b.runtime.dropStartRequest.CompareAndSwap(true, false) {
			return errors.New("transport failed before delivery")
		}
		if _, ok := b.runtime.executions[id]; !ok {
			b.runtime.starts.Add(1)
			if b.runtime.holdStarts.Load() {
				b.runtime.executions[id] = agentExecution{ID: id, Status: StateRunning, RuntimeIncarnation: "incarnation"}
			} else {
				zero := 0
				b.runtime.executions[id] = agentExecution{ID: id, Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: &zero}
			}
		}
		b.runtime.executions[id] = completeAgentExecutionProfile(b.runtime.executions[id])
		if b.runtime.loseStartAck.CompareAndSwap(true, false) {
			b.loseReceive.Store(true)
			return nil
		}
		b.queue <- map[string]any{"type": "execution.start.result", "request_id": requestID, "execution": b.runtime.executions[id]}
	case "execution.subscribe", "execution.read":
		execution, ok := b.runtime.executions[id]
		if !ok {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "execution_not_found", "message": "missing"}
			break
		}
		b.queue <- map[string]any{"type": kind + ".result", "request_id": requestID, "execution": execution, "output": map[string]any{"chunks": b.runtime.output[id], "has_more": false, "truncated": false, "earliest_cursor": 1, "latest_cursor": len(b.runtime.output[id])}}
		if kind == "execution.subscribe" && !execution.Status.Terminal() {
			b.runtime.subscribers[id] = append(b.runtime.subscribers[id], b.queue)
		}
	case "execution.cancel":
		reason, _ := message["reason"].(string)
		if message["release_resources"] == true {
			// Like the runtime: a finished execution keeps its status; its
			// supervisor stops what it left running.
			b.runtime.releases = append(b.runtime.releases, id)
			execution := b.runtime.executions[id]
			if execution.Status.Terminal() {
				execution.ResourceState = "drained"
				b.runtime.executions[id] = execution
			}
			b.queue <- map[string]any{"type": "execution.cancel.result", "request_id": requestID, "execution": execution}
			break
		}
		b.runtime.cancelReasons = append(b.runtime.cancelReasons, reason)
		execution := b.runtime.executions[id]
		execution.Status = StateCanceled
		execution.OutputComplete = true
		execution.ResourceState = "drained"
		now := time.Now().UTC()
		execution.FinishedAt = &now
		b.runtime.executions[id] = execution
		b.queue <- map[string]any{"type": "execution.cancel.result", "request_id": requestID, "execution": execution}
		for _, subscriber := range b.runtime.subscribers[id] {
			subscriber <- map[string]any{"type": "execution.state", "execution": execution}
		}
	case "execution.inspect":
		execution, ok := b.runtime.executions[id]
		if !ok {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "execution_not_found"}
		} else {
			b.queue <- map[string]any{"type": "execution.inspect.result", "request_id": requestID, "execution": execution}
		}
	case "execution.input_once":
		if b.runtime.noInputOnce.Load() {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "unsupported_operation", "message": "runtime operation is not supported"}
			break
		}
		seq := int64(message["input_seq"].(float64))
		data, _ := message["data"].(string)
		if b.runtime.sequences == nil {
			b.runtime.sequences = map[string]*inputSequence{}
		}
		record := b.runtime.sequences[id]
		if record == nil {
			record = &inputSequence{}
			b.runtime.sequences[id] = record
		}
		written, replayed := false, false
		answer := func(state, reason string) {
			echo := seq
			if b.runtime.wrongEcho.Load() {
				echo++
			}
			result := map[string]any{"type": "execution.input_once.result", "request_id": requestID, "state": state, "reason": reason,
				"execution_id": id, "input_seq": echo, "runtime_incarnation": message["runtime_incarnation"]}
			if written {
				result["written"] = true
			}
			if replayed {
				result["replayed"] = true
			}
			b.queue <- result
		}
		switch {
		case seq < record.seq:
			answer("superseded", "")
		case seq == record.seq && data != record.data:
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "input_conflict"}
		case seq == record.seq:
			replayed = true
			answer(record.result, record.reason)
		case b.runtime.closedInput.Load() || b.runtime.backpressureInput.Load():
			reason := "input_closed"
			if !b.runtime.closedInput.Load() {
				reason = "input_backpressure"
			}
			*record = inputSequence{seq: seq, data: data, result: "not_attempted", reason: reason}
			answer("not_attempted", reason)
		default:
			*record = inputSequence{seq: seq, data: data, result: "attempted"}
			b.runtime.inputs.Add(1)
			if b.runtime.failAfterWrite.Load() {
				b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "runtime_error", "message": "runtime operation failed"}
				break
			}
			if b.runtime.writeFails.Load() {
				answer("attempted", "input_closed")
				break
			}
			if b.runtime.loseInputAck.Load() {
				b.loseReceive.Store(true)
				break
			}
			written = true
			answer("attempted", "")
		}
	case "execution.input":
		if b.runtime.closedInput.Load() {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "input_closed", "message": "live execution input is closed"}
			break
		}
		if b.runtime.backpressureInput.Load() {
			b.queue <- map[string]any{"type": "error", "request_id": requestID, "code": "input_backpressure", "message": "live execution is not reading its input"}
			break
		}
		if b.runtime.refuseInput.Load() {
			b.queue <- map[string]any{"type": "execution.input.result", "request_id": requestID, "accepted": false}
			break
		}
		b.runtime.inputs.Add(1)
		if b.runtime.loseInputAck.Load() {
			b.loseReceive.Store(true)
			break
		}
		b.queue <- map[string]any{"type": "execution.input.result", "request_id": requestID, "accepted": true}
	case "execution.peer_reply":
		b.runtime.peerReplies = append(b.runtime.peerReplies, message)
		b.queue <- map[string]any{"type": "execution.peer_reply.result", "request_id": requestID, "accepted": true}
	case "execution.list":
		values := make([]agentExecution, 0, len(b.runtime.executions))
		for _, execution := range b.runtime.executions {
			values = append(values, execution)
		}
		b.queue <- map[string]any{"type": "execution.list.result", "request_id": requestID, "executions": values}
	}
	return nil
}
func (b *agentExecutionBridge) Receive(ctx context.Context, destination any) error {
	if b.loseReceive.CompareAndSwap(true, false) {
		return io.EOF
	}
	select {
	case value := <-b.queue:
		encoded, _ := json.Marshal(value)
		return json.Unmarshal(encoded, destination)
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *agentExecutionBridge) Close() error { b.closed.Store(true); return nil }

func TestShutdownRejectsExecutionInsertedBeforeActiveRegistration(t *testing.T) {
	sessionRepo := &executionSessionRepo{record: agentSessionRecord()}
	runtime := newAgentExecutionRuntime()
	sessions, _ := session.NewService(sessionRepo, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}, inserted: make(chan struct{}), releaseInsert: make(chan struct{})}
	service, _ := NewService(repository, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	createErr := make(chan error, 1)
	go func() {
		_, err := service.Create(context.Background(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "turn", Argv: []string{"codex"}})
		createErr <- err
	}()
	<-repository.inserted
	shutdownErr := make(chan error, 1)
	go func() { shutdownErr <- service.Shutdown(context.Background()) }()
	deadline := time.Now().Add(time.Second)
	for {
		service.mu.Lock()
		stopping := service.stopping
		service.mu.Unlock()
		if stopping {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Shutdown did not close admission")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-shutdownErr:
		t.Fatalf("Shutdown returned before in-flight Create completed: %v", err)
	default:
	}
	close(repository.releaseInsert)
	if err := <-createErr; !errors.Is(err, ErrShuttingDown) {
		t.Fatalf("Create error = %v, want ErrShuttingDown", err)
	}
	if err := <-shutdownErr; err != nil {
		t.Fatal(err)
	}
	if runtime.starts.Load() != 0 {
		t.Fatalf("runtime starts=%d after shutdown", runtime.starts.Load())
	}
	record, err := repository.ExecutionByIdempotencyKey(context.Background(), "session", "turn")
	if err != nil || record.Status != StateCanceled {
		t.Fatalf("persisted execution = %+v, %v; want canceled", record, err)
	}
}

func TestMongoMutationBoundaryRejectsExpiredFenceBeforeContextPropagation(t *testing.T) {
	done := make(chan struct{})
	close(done)
	fence := &delayedMutationContext{done: done, expired: true}
	repository := &executionRepo{records: map[string]Record{"execution": {ID: "execution", Status: StateRunning}}, keys: map[string]string{}}
	service := &Service{mutationCtx: fence, repository: repository}
	updated, err := service.updateExecution(context.Background(), "execution", StateRunning, StateSucceeded, nil)
	if updated || err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("update = %v, %v; want fenced failure", updated, err)
	}
	repository.mu.Lock()
	defer repository.mu.Unlock()
	if repository.updateCalls != 0 {
		t.Fatalf("repository writes after expiry = %d", repository.updateCalls)
	}
}

func TestCompletedOwnershipTombstoneExpiresWithoutTimer(t *testing.T) {
	now := time.Now()
	service := &Service{now: func() time.Time { return now }, active: map[string]*activeExecution{"expired": {done: make(chan struct{}), completedAt: now.Add(-completedRetention)}}, completed: []string{"expired"}}
	service.pruneCompletedLocked(now)
	if len(service.active) != 0 || len(service.completed) != 0 {
		t.Fatal("expired lifecycle tombstone retained")
	}
}

type executionRepo struct {
	mu            sync.Mutex
	records       map[string]Record
	keys          map[string]string
	inserted      chan struct{}
	releaseInsert chan struct{}
	updateCalls   int
}

func (r *executionRepo) InsertExecution(_ context.Context, record Record) (bool, error) {
	r.mu.Lock()
	key := record.SessionID + ":" + record.IdempotencyKey
	if _, ok := r.keys[key]; ok {
		r.mu.Unlock()
		return false, nil
	}
	r.records[record.ID] = record
	r.keys[key] = record.ID
	r.mu.Unlock()
	if r.inserted != nil {
		close(r.inserted)
	}
	if r.releaseInsert != nil {
		<-r.releaseInsert
	}
	return true, nil
}
func (r *executionRepo) ExecutionByID(_ context.Context, id string) (Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.records[id]
	if !ok {
		return Record{}, ErrNotFound
	}
	return record, nil
}
func (r *executionRepo) ExecutionByIdempotencyKey(_ context.Context, sessionID, key string) (Record, error) {
	r.mu.Lock()
	id := r.keys[sessionID+":"+key]
	r.mu.Unlock()
	return r.ExecutionByID(context.Background(), id)
}
func (r *executionRepo) UpdateExecution(_ context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if from.Terminal() && from != to {
		return false, errors.New("terminal execution result is immutable")
	}
	r.updateCalls++
	record := r.records[id]
	if record.Status != from {
		return false, nil
	}
	record.Status = to
	if value, ok := fields["claude_context"].(*ClaudeContext); ok {
		record.ClaudeContext = value
	}
	if value, ok := fields["provider"].(*ProviderState); ok {
		record.Provider = value
	}
	if value, ok := fields["exit_code"].(int); ok {
		record.ExitCode = &value
	}
	if value, ok := fields["failure"].(string); ok {
		record.Failure = value
	}
	if value, ok := fields["cancel_reason"].(string); ok {
		record.CancelReason = CancelReason(value)
	}
	if value, ok := fields["observation"].(*Observation); ok {
		record.Observation = value
	}
	if value, ok := fields["runtime_incarnation"].(string); ok {
		record.RuntimeIncarnation = value
	}
	if value, ok := fields["dispatching_at"].(time.Time); ok {
		record.DispatchingAt = &value
	}
	if value, ok := fields["earliest_cursor"].(uint64); ok {
		record.EarliestCursor = value
	}
	if value, ok := fields["latest_cursor"].(uint64); ok {
		record.LatestCursor = value
	}
	if value, ok := fields["output_truncated"].(bool); ok {
		record.OutputTruncated = value
	}
	if value, ok := fields["output_complete"].(bool); ok {
		record.OutputComplete = value
	}
	if value, ok := fields["output_incomplete"].(bool); ok {
		record.OutputIncomplete = value
	}
	if value, ok := fields["output_unavailable"].(bool); ok {
		record.OutputUnavailable = value
	}
	if value, ok := fields["output_failure"].(string); ok {
		record.OutputFailure = value
	}
	if value, ok := fields["output_pending_bytes"].(int64); ok {
		record.OutputPendingBytes = value
	}
	if value, ok := fields["resource_state"].(string); ok {
		record.ResourceState = value
	}
	if value, ok := fields["resource_ended_at"].(time.Time); ok {
		record.ResourceEndedAt = &value
	}
	if value, ok := fields["exit_signal"].(string); ok {
		record.ExitSignal = value
	}
	if value, ok := fields["finished_at"].(time.Time); ok {
		record.FinishedAt = &value
	}
	if value, ok := fields["reason"].(string); ok {
		record.Reason = value
	}
	if value, ok := fields["start_rejection_code"].(string); ok {
		record.StartRejectionCode = value
	}
	r.records[id] = record
	return true, nil
}
func (r *executionRepo) ListIncompleteExecutions(context.Context) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]Record, 0, len(r.records))
	for _, record := range r.records {
		if !record.Status.Terminal() {
			result = append(result, record)
		}
	}
	return result, nil
}
func (r *executionRepo) ListSessionExecutions(_ context.Context, ownerID, sessionID string, before time.Time, beforeID string, limit int) ([]Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var records []Record
	for _, record := range r.records {
		beforeCursor := before.IsZero() || record.CreatedAt.Before(before) || (record.CreatedAt.Equal(before) && record.ID < beforeID)
		if record.OwnerID == ownerID && record.SessionID == sessionID && beforeCursor {
			records = append(records, record)
		}
	}
	slices.SortFunc(records, func(left, right Record) int {
		if order := right.CreatedAt.Compare(left.CreatedAt); order != 0 {
			return order
		}
		return strings.Compare(right.ID, left.ID)
	})
	if len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}

type delayedMutationContext struct {
	done    chan struct{}
	expired bool
}

func (*delayedMutationContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *delayedMutationContext) Done() <-chan struct{}     { return c.done }
func (c *delayedMutationContext) Err() error {
	if c.expired {
		return context.DeadlineExceeded
	}
	return nil
}
func (*delayedMutationContext) Value(any) any { return nil }

type executionSessionRepo struct {
	mu                  sync.Mutex
	record              session.Record
	loadErr             error // SessionByID fails (a store error)
	releaseStarted      chan struct{}
	releaseAllowed      <-chan struct{}
	activeProjectionErr error
}

func (*executionSessionRepo) InsertSession(context.Context, session.Record) (bool, error) {
	return false, nil
}
func (r *executionSessionRepo) SessionByID(context.Context, string) (session.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadErr != nil {
		return session.Record{}, r.loadErr
	}
	return r.record, nil
}
func (*executionSessionRepo) SessionByIdempotencyKey(context.Context, string) (session.Record, error) {
	return session.Record{}, errors.New("unused")
}
func (*executionSessionRepo) ListSessions(context.Context, string) ([]session.Record, error) {
	return nil, nil
}
func (r *executionSessionRepo) TransitionSession(_ context.Context, _ string, from, to session.State, fields map[string]any, _ time.Time) (bool, error) {
	if from == session.StateRunning && to == session.StateReady && r.releaseStarted != nil {
		close(r.releaseStarted)
		<-r.releaseAllowed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.record.Status != from {
		return false, nil
	}
	r.record.Status = to
	if value, ok := fields["cleanup_pending"].(bool); ok {
		r.record.CleanupPending = value
	}
	if value, ok := fields["failure"].(string); ok {
		r.record.Failure = value
	}
	return true, nil
}
func (*executionSessionRepo) UpdateSession(context.Context, string, session.State, map[string]any, time.Time) (bool, error) {
	return true, nil
}
func (r *executionSessionRepo) SetActiveExecutionsProjection(_ context.Context, id string, count int, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeProjectionErr != nil {
		return false, r.activeProjectionErr
	}
	if r.record.ID != id || r.record.Status == session.StateDeleted {
		return false, nil
	}
	r.record.ActiveExecutions = count
	return true, nil
}
func (r *executionSessionRepo) SetRuntimeActiveExecutionsProjection(_ context.Context, id string, expected appRuntime.Sandbox, count int, _ time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeProjectionErr != nil {
		return false, r.activeProjectionErr
	}
	if r.record.ID != id || r.record.Status == session.StateDeleted || !r.record.RuntimeReachable ||
		r.record.ContainerID != expected.ContainerID || r.record.RuntimeIncarnation != expected.RuntimeIncarnation {
		return false, nil
	}
	r.record.ActiveExecutions = count
	return true, nil
}
func (*executionSessionRepo) ListRecoverableSessions(context.Context) ([]session.Record, error) {
	return nil, nil
}

type executionRuntime struct{}

func (*executionRuntime) ResolveImage(_ context.Context, image string) (string, error) {
	return image, nil
}

func (*executionRuntime) Create(context.Context, appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*executionRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*executionRuntime) Delete(context.Context, appRuntime.Sandbox) error          { return nil }
func (*executionRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) { return nil, nil }
func (*executionRuntime) PutFile(context.Context, appRuntime.Sandbox, string, []byte, int64) error {
	return nil
}
func (*executionRuntime) Run(context.Context, appRuntime.RunRequest) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*executionRuntime) RunStream(_ context.Context, _ appRuntime.RunRequest, stdout, _ io.Writer) (appRuntime.RunResult, error) {
	_, _ = io.WriteString(stdout, "hello\n")
	return appRuntime.RunResult{ExitCode: 0}, nil
}
func (*executionRuntime) Check(context.Context) error { return nil }

type executionProvisioner struct{}

func (executionProvisioner) Prepare(context.Context, session.Record) error { return nil }

type executionImages struct{}

func (executionImages) Resolve(_ []string, selected []session.Tool) (string, []session.Tool, error) {
	return "image", append([]session.Tool{}, selected...), nil
}

type orderedExecutionRepo struct {
	*executionRepo
	order []string
}

func (r *orderedExecutionRepo) ListIncompleteExecutions(ctx context.Context) ([]Record, error) {
	values := make([]Record, 0, len(r.order))
	for _, id := range r.order {
		value, err := r.ExecutionByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if !value.Status.Terminal() {
			values = append(values, value)
		}
	}
	return values, nil
}

func TestReconcileInventoriesRunningWorkBeforeQueuedAdmission(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	queued := checkpointJob("pending", StateQueued)
	running := checkpointJob("already-running", StateRunning)
	running.RuntimeIncarnation = "incarnation"
	runtime.set(running.ID, agentExecution{ID: running.ID, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	repository := &orderedExecutionRepo{executionRepo: checkpointRecords(queued, running), order: []string{queued.ID, running.ID}}
	service, _ := checkpointService(t, runtime, repository, 1)
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	outstanding := service.outstanding
	service.mu.Unlock()
	if runtime.starts.Load() != 0 || outstanding != 1 {
		t.Fatalf("queued work crossed recovered capacity: starts=%d outstanding=%d", runtime.starts.Load(), outstanding)
	}
}

type disappearingAgentRuntime struct {
	*agentExecutionRuntime
	disappeared chan struct{}
}

func (r *disappearingAgentRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	select {
	case <-r.disappeared:
		return nil, errors.New("stale runtime incarnation")
	default:
	}
	bridge, err := r.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &disappearingAgentBridge{agentExecutionBridge: bridge.(*agentExecutionBridge), disappeared: r.disappeared}, nil
}

type disappearingAgentBridge struct {
	*agentExecutionBridge
	disappeared <-chan struct{}
}

func (b *disappearingAgentBridge) Receive(ctx context.Context, target any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.disappeared:
		return io.ErrUnexpectedEOF
	case message := <-b.queue:
		raw, _ := json.Marshal(message)
		return json.Unmarshal(raw, target)
	}
}

func TestReconcileLostRuntimeReleasesMonitorReservation(t *testing.T) {
	runtime := &disappearingAgentRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), disappeared: make(chan struct{})}
	runtime.holdStarts.Store(true)
	record := checkpointJob("lost-job", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	service, sessions := checkpointService(t, runtime, checkpointRecords(record), 1)
	audit := observability.NewRecorder(slog.New(slog.NewTextHandler(io.Discard, nil)), "installation")
	service.SetAuditRecorder(audit)
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for runtime.subscriberCount(record.ID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("monitor never connected")
		}
		time.Sleep(time.Millisecond)
	}
	close(runtime.disappeared)
	sessions.mu.Lock()
	sessions.record.RuntimeIncarnation = "replacement"
	sessions.mu.Unlock()
	if err := service.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	service.mu.Lock()
	active := service.active[record.ID]
	service.mu.Unlock()
	select {
	case <-active.done:
	case <-time.After(time.Second):
		t.Fatal("lost execution monitor did not stop")
	}
	service.mu.Lock()
	outstanding := service.outstanding
	service.mu.Unlock()
	if outstanding != 0 {
		t.Fatalf("lost execution retained capacity: outstanding=%d", outstanding)
	}
	if got := audit.Snapshot().AuditEventsTotal; got != 1 {
		t.Fatalf("loss audit events=%d, want 1", got)
	}
}

type interleavedOutputRuntime struct {
	executionRuntime
	bridge *interleavedOutputBridge
}

func (r *interleavedOutputRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return r.bridge, nil
}

type interleavedOutputBridge struct {
	queue    []any
	requests int
	finish   bool
}

func (*interleavedOutputBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{}
}
func (*interleavedOutputBridge) Close() error { return nil }
func (b *interleavedOutputBridge) Send(_ context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	b.requests++
	cursor := uint64(b.requests)
	reply := map[string]any{"type": "execution.subscribe.result", "request_id": request["request_id"], "execution": map[string]any{"id": "job", "status": "succeeded", "runtime_incarnation": "incarnation", "output_complete": true}, "output": map[string]any{"chunks": []map[string]any{{"cursor": cursor, "stream": "stdout", "data": "eA=="}}, "has_more": b.requests == 1, "next_cursor": cursor, "earliest_cursor": 1, "latest_cursor": 3}}
	if b.requests == 1 {
		reply["execution"] = map[string]any{"id": "job", "status": "running", "runtime_incarnation": "incarnation", "output_complete": false}
		reply["output"] = map[string]any{"chunks": []map[string]any{{"cursor": uint64(1), "stream": "stdout", "data": "eA=="}}, "has_more": false, "next_cursor": uint64(1), "earliest_cursor": 1, "latest_cursor": 1}
		b.queue = append(b.queue, reply, map[string]any{"type": "execution.output", "execution_id": "job", "cursor": uint64(2), "stream": "stdout", "data": "eA=="})
		if b.finish {
			b.queue = append(b.queue, map[string]any{"type": "execution.state", "execution": map[string]any{"id": "job", "status": "succeeded", "runtime_incarnation": "incarnation", "output_complete": true}})
		} else {
			b.queue = append(b.queue, map[string]any{"type": "execution.state", "execution": map[string]any{"id": "job", "status": "succeeded", "runtime_incarnation": "incarnation", "output_complete": true, "earliest_cursor": 1, "latest_cursor": 2}})
		}
	} else {
		reply["output"] = map[string]any{"chunks": []map[string]any{{"cursor": uint64(2), "stream": "stdout", "data": "eA=="}}, "has_more": false, "next_cursor": uint64(2), "earliest_cursor": 1, "latest_cursor": 2}
		b.queue = append(b.queue, reply)
	}
	return nil
}

func (b *interleavedOutputBridge) Receive(ctx context.Context, target any) error {
	if len(b.queue) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	raw, _ := json.Marshal(b.queue[0])
	b.queue = b.queue[1:]
	return json.Unmarshal(raw, target)
}

func TestMonitorOrdersReplayBeforeLiveOutputAndCompletion(t *testing.T) {
	for _, finish := range []bool{false, true} {
		name := map[bool]string{false: "live-output", true: "live-completion"}[finish]
		t.Run(name, func(t *testing.T) {
			bridge := &interleavedOutputBridge{finish: finish}
			service, _ := checkpointService(t, &interleavedOutputRuntime{bridge: bridge}, checkpointRecords(checkpointJob("job", StateRunning)), 4)
			service.active["job"] = &activeExecution{cancel: func() {}, done: make(chan struct{})}
			after := uint64(0)
			ended, err := service.monitorAgentConnection(context.Background(), agentSessionRecord(), checkpointJob("job", StateRunning), &after)
			if err != nil || !ended {
				t.Fatalf("monitor ended=%v error=%v", ended, err)
			}
			if after != 2 {
				t.Fatalf("drained cursor=%d, want 2", after)
			}
		})
	}
}

func TestMonitorCannotReplaceDurableCanceledResult(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	record := checkpointJob("canceled-before-dispatch", StateCanceled)
	record.RuntimeIncarnation = "incarnation"
	service, _ := checkpointService(t, runtime, checkpointRecords(record), 1)
	active := &activeExecution{cancel: func() {}, done: make(chan struct{})}
	service.active[record.ID] = active
	service.restoreReservation(record.ID, record.SessionID)
	service.monitorAgent(context.Background(), agentSessionRecord(), record, active)
	current, _ := service.Get(context.Background(), "owner", record.ID)
	if current.Status != StateCanceled {
		t.Fatalf("monitor replaced immutable result: state=%s reason=%s", current.Status, current.Reason)
	}
}

type pausedDispatchRepository struct {
	*executionRepo
	entered          chan struct{}
	release          chan struct{}
	once             sync.Once
	inventoryEntered chan struct{}
	inventoryRelease chan struct{}
	inventoryOnce    sync.Once
}

func (r *pausedDispatchRepository) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	if from == StateQueued && to == StateDispatching {
		r.once.Do(func() {
			close(r.entered)
			select {
			case <-r.release:
			case <-ctx.Done():
			}
		})
	}
	return r.executionRepo.UpdateExecution(ctx, id, from, to, fields)
}

func (r *pausedDispatchRepository) ListIncompleteExecutions(ctx context.Context) ([]Record, error) {
	records, err := r.executionRepo.ListIncompleteExecutions(ctx)
	r.inventoryOnce.Do(func() {
		close(r.inventoryEntered)
		select {
		case <-r.inventoryRelease:
		case <-ctx.Done():
		}
	})
	return records, err
}

func TestCreateAndReconcileOwnIndependentOperations(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	repository := &pausedDispatchRepository{
		executionRepo: checkpointRecords(), entered: make(chan struct{}), release: make(chan struct{}),
		inventoryEntered: make(chan struct{}), inventoryRelease: make(chan struct{}),
	}
	service, _ := checkpointService(t, runtime, repository, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	created := make(chan error, 1)
	go func() {
		_, err := service.Create(ctx, CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "concurrent-create", Argv: []string{"sleep", "300"}})
		created <- err
	}()
	select {
	case <-repository.entered:
	case <-ctx.Done():
		t.Fatal("Create never reached durable dispatch")
	}
	reconciled := make(chan error, 1)
	go func() { reconciled <- service.Reconcile(ctx) }()
	select {
	case <-repository.inventoryEntered:
	case <-ctx.Done():
		t.Fatal("Reconcile did not capture queued inventory")
	}
	close(repository.inventoryRelease)
	close(repository.release)
	select {
	case err := <-reconciled:
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Reconcile did not finish")
	}
	select {
	case err := <-created:
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Create did not finish")
	}
}

type pausedInventoryRepository struct {
	*executionRepo
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *pausedInventoryRepository) ListIncompleteExecutions(ctx context.Context) ([]Record, error) {
	records, err := r.executionRepo.ListIncompleteExecutions(ctx)
	r.once.Do(func() {
		close(r.entered)
		select {
		case <-r.release:
		case <-ctx.Done():
		}
	})
	return records, err
}

func TestReconcileDoesNotRestoreCapacityFromStaleInventory(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	runtime.holdStarts.Store(true)
	repository := &pausedInventoryRepository{executionRepo: checkpointRecords(), entered: make(chan struct{}), release: make(chan struct{})}
	service, _ := checkpointService(t, runtime, repository, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	record, err := service.Create(ctx, CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "finishing-job", Argv: []string{"sleep", "300"}})
	if err != nil {
		t.Fatal(err)
	}
	for runtime.subscriberCount(record.ID) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("monitor not subscribed")
		case <-time.After(time.Millisecond):
		}
	}
	reconciled := make(chan error, 1)
	go func() { reconciled <- service.Reconcile(ctx) }()
	select {
	case <-repository.entered:
	case <-ctx.Done():
		t.Fatal("inventory not captured")
	}
	service.mu.Lock()
	active := service.active[record.ID]
	service.mu.Unlock()
	runtime.publish(record.ID, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte("done"))})
	select {
	case <-active.done:
	case <-ctx.Done():
		t.Fatal("monitor not completed")
	}
	close(repository.release)
	select {
	case err := <-reconciled:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("recovery not complete")
	}
	service.mu.Lock()
	outstanding := service.outstanding
	service.mu.Unlock()
	durable, _ := service.Get(ctx, "owner", record.ID)
	_, nextErr := service.Create(ctx, CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "next-job", Argv: []string{"sleep", "300"}})
	if durable.Status != StateSucceeded || outstanding != 0 || errors.Is(nextErr, ErrCapacity) {
		t.Fatalf("completed=%s outstanding=%d next Create=%v", durable.Status, outstanding, nextErr)
	}
}

func TestAgentOwnershipCompletionIsAtomicWithReservationRelease(t *testing.T) {
	service, _ := checkpointService(t, newAgentExecutionRuntime(), checkpointRecords(), 1)
	active := &activeExecution{cancel: func() {}, done: make(chan struct{})}
	service.active["finished-job"] = active
	service.reservations["finished-job"] = "session"
	service.outstanding = 1
	service.outstandingBySession["session"] = 1

	restoreStarted := make(chan struct{})
	restoreDone := make(chan struct{})
	service.mu.Lock()
	go func() {
		close(restoreStarted)
		service.restoreReservation("finished-job", "session")
		close(restoreDone)
	}()
	<-restoreStarted
	service.completeAgentOwnershipLocked("finished-job", active)
	service.mu.Unlock()

	select {
	case <-restoreDone:
	case <-time.After(time.Second):
		t.Fatal("reservation restore did not finish")
	}
	service.mu.Lock()
	outstanding := service.outstanding
	_, reserved := service.reservations["finished-job"]
	service.mu.Unlock()
	select {
	case <-active.done:
	default:
		t.Fatal("execution ownership was not marked complete")
	}
	if outstanding != 0 || reserved {
		t.Fatalf("completed execution regained capacity: outstanding=%d reserved=%v", outstanding, reserved)
	}
}

func TestUserManagedExecutionWaitsForProjectReadiness(t *testing.T) {
	for _, mode := range []string{session.LaunchInteractive, session.LaunchHeadless} {
		t.Run(mode, func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			record := agentSessionRecord()
			record.LaunchMode = mode
			record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "running", Phase: "installing", Generation: 1, ContextConfirmed: true, FeatureAvailable: true}
			record.Lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
			sessions, err := session.NewService(&executionSessionRepo{record: record}, runtime, executionProvisioner{}, executionImages{})
			if err != nil {
				t.Fatal(err)
			}
			repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
			service, err := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = service.Shutdown(t.Context()) })
			_, err = service.Create(t.Context(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "too-early", Argv: []string{"/bin/true"}})
			if !errors.Is(err, ErrCapacity) || runtime.starts.Load() != 0 {
				t.Fatal("managed execution bypassed preparation", err, runtime.starts.Load())
			}
		})
	}
}

type rejectedOutputRuntime struct {
	*agentExecutionRuntime
	reads atomic.Int32
}

func (r *rejectedOutputRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := r.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &rejectedOutputBridge{agentExecutionBridge: bridge.(*agentExecutionBridge), owner: r}, nil
}

type rejectedOutputBridge struct {
	*agentExecutionBridge
	owner *rejectedOutputRuntime
}

func (b *rejectedOutputBridge) Send(ctx context.Context, input any) error {
	encoded, _ := json.Marshal(input)
	var request map[string]any
	_ = json.Unmarshal(encoded, &request)
	if request["type"] == "execution.subscribe" {
		b.owner.reads.Add(1)
		b.queue <- map[string]any{"type": "error", "request_id": request["request_id"], "code": "output_storage_failed", "retryable": false}
		return nil
	}
	return b.agentExecutionBridge.Send(ctx, input)
}
func TestPermanentOutputFailureKeepsIndependentLifecycleObservation(t *testing.T) {
	runtime := &rejectedOutputRuntime{agentExecutionRuntime: newAgentExecutionRuntime()}
	record := checkpointJob("output-failed", StateRunning)
	record.RuntimeIncarnation = "incarnation"
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateRunning, RuntimeIncarnation: "incarnation"})
	service, _ := checkpointService(t, runtime, checkpointRecords(record), 1)
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.reads.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("monitor did not observe permanent output rejection")
		}
		time.Sleep(time.Millisecond)
	}
	zero := 0
	finished := time.Now().UTC()
	runtime.set(record.ID, agentExecution{ID: record.ID, Status: StateSucceeded, RuntimeIncarnation: "incarnation", ExitCode: &zero, FinishedAt: &finished})
	for {
		durable, err := service.repository.ExecutionByID(t.Context(), record.ID)
		if err == nil && durable.Status == StateSucceeded {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lifecycle was held behind unreadable output: %+v %v", durable, err)
		}
		time.Sleep(time.Millisecond)
	}
	if runtime.reads.Load() != 1 || runtime.starts.Load() != 0 {
		t.Fatalf("permanent output retried or work replayed: reads=%d starts=%d", runtime.reads.Load(), runtime.starts.Load())
	}
}

// Match Mongo's optional-positive PID contract at the projection boundary.
type positivePIDRepository struct{ *executionRepo }

func (r *positivePIDRepository) UpdateExecution(ctx context.Context, id string, from, to State, fields map[string]any) (bool, error) {
	for _, key := range []string{"payload_pid", "supervisor_pid"} {
		if value, present := fields[key]; present && value.(int) <= 0 {
			return false, errors.New("invalid process identity")
		}
	}
	return r.executionRepo.UpdateExecution(ctx, id, from, to, fields)
}
func TestPreSpawnStorageFailureReachesDurableTerminalWithoutProcessIDs(t *testing.T) {
	current := checkpointJob("storage-failed-before-spawn", StateDispatching)
	repository := &positivePIDRepository{executionRepo: checkpointRecords(current)}
	service, _ := checkpointService(t, newAgentExecutionRuntime(), repository, 1)
	finished := time.Now().UTC()
	remote := agentExecution{ID: current.ID, Status: StateFailed, RuntimeIncarnation: "runtime", EarliestCursor: 1, Failure: "execution output storage unavailable", Reason: "transport_setup_failed", FinishedAt: &finished}
	durable, err := service.applyAgentProjection(context.Background(), current, remote)
	if err != nil || durable.Status != StateFailed || durable.FinishedAt == nil || durable.PayloadPID != 0 || durable.SupervisorPID != 0 {
		t.Fatalf("pre-spawn terminal = %+v, %v", durable, err)
	}
	pending, err := repository.ListIncompleteExecutions(context.Background())
	if err != nil || len(pending) != 0 {
		t.Fatalf("failed start still requires reconciliation: %+v, %v", pending, err)
	}
}

func TestRootProjectionReleasesCapacityBeforeOutputAndFencesStaleRecovery(t *testing.T) {
	for _, fault := range []string{"read", "write", "CAS", "none"} {
		t.Run(fault, func(t *testing.T) {
			record := checkpointJob("root-boundary", StateRunning)
			repository := &transientMonitorRepository{executionRepo: checkpointRecords(record)}
			service, _ := checkpointService(t, newAgentExecutionRuntime(), repository, 1)
			active := &activeExecution{cancel: func() {}, done: make(chan struct{})}
			service.active[record.ID] = active
			if reserved, err := service.reserve(record.ID, record.SessionID, true); err != nil || !reserved {
				t.Fatalf("reserve original command: reserved=%t err=%v", reserved, err)
			}
			if fault == "read" {
				repository.failRead.Store(true)
			}
			if fault == "write" || fault == "CAS" {
				repository.failTerminalUpdate.Store(true)
			}
			repository.terminalCASConflict = fault == "CAS"
			zero := 0
			ended := time.Now().UTC()
			remote := agentExecution{ID: record.ID, RuntimeIncarnation: "incarnation", Status: StateSucceeded,
				ExitCode: &zero, FinishedAt: &ended, ResourceState: "retained", OutputComplete: false}
			projected, err := service.applyAgentProjectionByID(t.Context(), record.ID, remote)
			if fault != "none" {
				if err == nil {
					t.Fatal("injected durable projection failure was acknowledged")
				}
				if _, err := service.reserve("next-turn", record.SessionID, true); !errors.Is(err, ErrCapacity) {
					t.Fatalf("failed root projection released capacity: %v", err)
				}
				projected, err = service.applyAgentProjectionByID(t.Context(), record.ID, remote)
			}
			if err != nil || projected.Status != StateSucceeded || projected.OutputComplete {
				t.Fatalf("root boundary was coupled to output: projected=%+v err=%v", projected, err)
			}
			if reserved, err := service.reserve("next-turn", record.SessionID, true); err != nil || !reserved {
				t.Fatalf("durable root completion pinned admission: reserved=%t err=%v", reserved, err)
			}
			service.restoreReservation(record.ID, record.SessionID)
			service.mu.Lock()
			_, restored := service.reservations[record.ID]
			live := service.liveMonitorLocked(record.ID)
			service.completeAgentOwnershipLocked(record.ID, active)
			service.mu.Unlock()
			service.releaseReservation("next-turn")
			if restored || !live {
				t.Fatalf("stale recovery restored capacity=%t; output monitor live=%t", restored, live)
			}
		})
	}
}

func TestOutputBoundaryProjectionFailureIsRetriedAfterRootCompletion(t *testing.T) {
	record := checkpointJob("output-boundary", StateSucceeded)
	repository := &transientMonitorRepository{executionRepo: checkpointRecords(record)}
	service, _ := checkpointService(t, newAgentExecutionRuntime(), repository, 1)
	remote := agentExecution{ID: record.ID, RuntimeIncarnation: "incarnation", Status: StateSucceeded, OutputComplete: true, LatestCursor: 5}
	repository.failTerminalUpdate.Store(true)
	if _, err := service.applyAgentProjectionByID(t.Context(), record.ID, remote); err == nil {
		t.Fatal("failed output checkpoint was acknowledged as terminal delivery")
	}
	durable, _ := repository.ExecutionByID(t.Context(), record.ID)
	if durable.OutputComplete {
		t.Fatal("failed checkpoint changed the durable boundary")
	}
	projected, err := service.applyAgentProjectionByID(t.Context(), record.ID, remote)
	if err != nil || !projected.OutputComplete || projected.LatestCursor != 5 {
		t.Fatalf("checkpoint retry did not converge: projected=%+v err=%v", projected, err)
	}
}

func TestTerminalReadRefreshesDrainAndOutputAfterManagerRestart(t *testing.T) {
	record := checkpointJob("retained-read", StateSucceeded)
	record.RuntimeIncarnation, record.ResourceState = "incarnation", "retained"
	zero := 0
	record.ExitCode = &zero
	rootTime := time.Now().UTC().Add(-time.Minute)
	record.FinishedAt = &rootTime
	runtime := newAgentExecutionRuntime()
	drainTime := time.Now().UTC()
	runtime.set(record.ID, agentExecution{ID: record.ID, RuntimeIncarnation: "incarnation", Status: StateSucceeded,
		ResourceState: "drained", ResourceEndedAt: &drainTime, LatestCursor: 3, OutputComplete: true})
	repository := checkpointRecords(record)
	service, _ := checkpointService(t, runtime, repository, 1)
	refreshed, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || refreshed.ResourceState != "drained" || !refreshed.OutputComplete || refreshed.LatestCursor != 3 {
		t.Fatalf("terminal metadata did not converge without a monitor: record=%+v err=%v", refreshed, err)
	}
	if refreshed.Status != StateSucceeded || refreshed.ExitCode == nil || *refreshed.ExitCode != 0 || !refreshed.FinishedAt.Equal(rootTime) {
		t.Fatalf("resource refresh changed the immutable root result: %+v", refreshed)
	}
	runtime.set(record.ID, agentExecution{ID: record.ID, RuntimeIncarnation: "foreign", Status: StateSucceeded, ResourceState: "retained"})
	again, err := service.Get(t.Context(), "owner", record.ID)
	if err != nil || again.ResourceState != "drained" {
		t.Fatalf("stale owner regressed drain: %+v %v", again, err)
	}
}

func TestExecutionConcurrencyDoesNotResizeObservationOrRetentionPolicy(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, concurrency := range []int{1, 100, 1024} {
		service, err := NewService(&executionRepo{records: map[string]Record{}, keys: map[string]string{}}, sessions, runtime, concurrency, logger)
		if err != nil {
			t.Fatal(err)
		}
		if service.maxConcurrent != concurrency {
			t.Fatal("execution admission lost explicit override")
		}
		if cap(service.readers) != streamReaderLimit || service.maxRetained != completedMetadataLimit || service.maxOutstanding != concurrency*legacyOutstandingPerExecution {
			t.Fatal("observation policy depends on execution concurrency")
		}
	}
}

func TestLegacyCapacityOneKeepsItsExistingTwoOutstandingReservations(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	service, err := NewService(&executionRepo{records: map[string]Record{}, keys: map[string]string{}}, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if acquired, err := service.reserve(id, id, false); err != nil || !acquired {
			t.Fatal("legacy reservation refused before existing bound", err)
		}
	}
	if _, err := service.reserve("third", "third", false); !errors.Is(err, ErrCapacity) {
		t.Fatal("explicit execution override lost its Legacy admission bound", err)
	}
	service.releaseReservation("first")
	if acquired, err := service.reserve("third", "third", false); err != nil || !acquired {
		t.Fatal("released exact owner did not restore capacity", err)
	}
}

func TestFailedAgentExecutionNotifiesOnce(t *testing.T) {
	record := checkpointJob("failed-agent", StateRunning)
	record.Agent = &AgentAnnotation{Kind: "claude", Model: "sonnet"}
	repository := checkpointRecords(record)
	service, _ := checkpointService(t, newAgentExecutionRuntime(), repository, 1)
	var events []string
	service.SetAgentFailureNotifier(func(owner, sessionID, kind string) { events = append(events, owner+":"+sessionID+":"+kind) })
	if ok, err := service.updateExecution(t.Context(), record.ID, StateRunning, StateFailed, map[string]any{"exit_code": 1}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if len(events) != 1 || events[0] != "owner:session:claude" {
		t.Fatal(events)
	}
	if _, err := service.updateExecution(t.Context(), record.ID, StateFailed, StateFailed, map[string]any{"output_complete": true}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatal("repeated terminal observation emitted another failure")
	}
}

func TestReviewExecutionLauncherIsRetired(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	service, _ := checkpointService(t, runtime, checkpointRecords(), 2)
	defer service.Shutdown(context.Background())
	request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "retired-launcher", Argv: []string{"codex"},
		Agent: &AgentAnnotation{Launcher: "old_provider", Kind: "codex"}}
	if _, err := service.Create(t.Context(), request); !errors.Is(err, ErrInvalidInput) || runtime.starts.Load() != 0 {
		t.Fatalf("retired launcher: error = %v, starts = %d", err, runtime.starts.Load())
	}
}

func TestPairLauncherIsReservedForLiveInputExecutions(t *testing.T) {
	runtime := newAgentExecutionRuntime()
	sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
	repository := &executionRepo{records: map[string]Record{}, keys: map[string]string{}}
	service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
	request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "public-pair", Argv: []string{"/bin/true"}, Agent: &AgentAnnotation{Launcher: PairLauncher, Kind: "claude"}}
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("pair launcher without live input error = %v", err)
	}
	if runtime.starts.Load() != 0 {
		t.Fatalf("agent starts = %d, want 0", runtime.starts.Load())
	}
}

// codedRejectionRuntime answers every execution.start with a confirmed
// pre-acceptance rejection of code and message.
type codedRejectionRuntime struct {
	*agentExecutionRuntime
	code, message string
}

func (runtime *codedRejectionRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge, err := runtime.agentExecutionRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	return &permanentRejectionBridge{AgentBridge: bridge, code: runtime.code, message: runtime.message}, nil
}

// A start the runtime rejects because it is full keeps the runtime's code
// beside its text: the conversation repeats such a start, and
// only the code, not the text, says that no process ran for want of room.
func TestRuntimeCapacityRejectionKeepsItsCode(t *testing.T) {
	for _, c := range []struct {
		code, message string
		capacity      bool
	}{
		{"capacity_exhausted", "runtime execution capacity is exhausted", true},
		{"resource_capacity_exhausted", "Sandbox process-owner capacity is exhausted", true},
		{"resource_capacity_exhausted", "a reworded text", true},
		{"invalid_process_spec", "runtime execution capacity is exhausted", false},
	} {
		t.Run(c.code+"/"+c.message, func(t *testing.T) {
			runtime := &codedRejectionRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), code: c.code, message: c.message}
			service, _ := checkpointService(t, runtime, checkpointRecords(), 2)
			defer service.Shutdown(context.Background())
			request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "pair-start", Argv: []string{"claude"}, LiveInput: true,
				Agent: &AgentAnnotation{Launcher: PairLauncher, Kind: "claude"}}
			created, err := service.Create(t.Context(), request)
			if err != nil || created.Status != StateFailed || created.Reason != "start_rejected" || created.StartRejectionCode != c.code || created.Failure != c.message {
				t.Fatalf("created %s/%s code %q failure %q, error %v", created.Status, created.Reason, created.StartRejectionCode, created.Failure, err)
			}
			replayed, err := service.Create(t.Context(), request)
			if err != nil || replayed.ID != created.ID || replayed.RuntimeCapacityRejected() != c.capacity || recordStreamState(replayed).RuntimeCapacityRejected() != c.capacity {
				t.Fatalf("replayed %+v (capacity %v), error %v", replayed, c.capacity, err)
			}
		})
	}
}

// The execution service's own stream of such an execution ends with the
// code, which is not part of the published stream state.
func TestRuntimeCapacityRejectionStreamsItsCode(t *testing.T) {
	runtime := &codedRejectionRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), code: "capacity_exhausted", message: "full"}
	service, _ := checkpointService(t, runtime, checkpointRecords(), 2)
	defer service.Shutdown(context.Background())
	created, err := service.Create(t.Context(), CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "pair-start", Argv: []string{"claude"}, LiveInput: true,
		Agent: &AgentAnnotation{Launcher: PairLauncher, Kind: "claude"}})
	if err != nil {
		t.Fatal(err)
	}
	var terminal *StreamState
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_ = service.Stream(ctx, "owner", created.ID, 0, func(frame StreamFrame) error {
		if frame.Kind == "terminal" && frame.State != nil {
			terminal = frame.State
			return errors.New("done")
		}
		return nil
	})
	if terminal == nil || !terminal.RuntimeCapacityRejected() {
		t.Fatalf("terminal frame %+v", terminal)
	}
	encoded, _ := json.Marshal(terminal)
	if strings.Contains(string(encoded), "capacity_exhausted") || strings.Contains(string(encoded), "rejection") {
		t.Fatalf("published state carries the code: %s", encoded)
	}
}
