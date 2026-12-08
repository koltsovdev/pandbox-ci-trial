package conversation

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func storeUndispatchedCancellation(f *fakeExecutions, id string) execution.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.processes[id]
	p.ended, p.record.Status, p.record.OutputComplete = true, execution.StateCanceled, true
	p.record.Reason, p.record.ResourceState = "canceled_before_dispatch", "retained"
	f.holdResources = true
	return p.record
}

type canceledCreate struct {
	*fakeExecutions
	resume bool
	id     string // set by Create on the runner
}

func (e *canceledCreate) Create(ctx context.Context, request execution.CreateRequest) (execution.Record, error) {
	record, err := e.fakeExecutions.Create(ctx, request)
	if err == nil && e.id == "" && e.resume == (argValue(request.Argv, "--resume") != "") {
		e.id = record.ID
		return storeUndispatchedCancellation(e.fakeExecutions, record.ID), nil
	}
	return record, err
}

func (e *canceledCreate) Stream(ctx context.Context, owner, id string, after uint64, emit func(execution.StreamFrame) error) error {
	if record := e.process(id).record; record.Reason == "canceled_before_dispatch" {
		return &execution.StreamError{ID: id, Code: "reader_capacity", Retryable: true}
	}
	return e.fakeExecutions.Stream(ctx, owner, id, after, emit)
}

type peerCancellationStreams struct {
	*fakeExecutions
	service            *execution.Service
	runtime            *cancellationRuntime
	ready              chan struct{}
	noCapacity         bool
	firstPeer          sync.Once
	peerID             string
	terminal           atomic.Pointer[execution.StreamState]
	readAttempts       atomic.Int32
	capacityRejections atomic.Int32
}

func (e *peerCancellationStreams) Lookup(ctx context.Context, owner, id string) (execution.Record, error) {
	return e.service.Lookup(ctx, owner, id)
}

func (e *peerCancellationStreams) Stream(ctx context.Context, owner, id string, after uint64, emit func(execution.StreamFrame) error) error {
	if e.process(id).record.Agent.Kind == "codex" {
		e.firstPeer.Do(func() { e.peerID = id })
		if id == e.peerID {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-e.ready:
			}
			e.readAttempts.Add(1)
			if e.noCapacity {
				e.capacityRejections.Add(1)
				return &execution.StreamError{ID: id, Code: "reader_capacity", Retryable: true}
			}
			return e.service.Stream(ctx, owner, id, after, func(frame execution.StreamFrame) error {
				if frame.Kind == "terminal" {
					e.terminal.Store(frame.State)
				}
				return emit(frame)
			})
		}
	}
	return e.fakeExecutions.Stream(ctx, owner, id, after, emit)
}

type cancellationRecords struct {
	execution.Repository
	fake *fakeExecutions
}

func (r cancellationRecords) ExecutionByID(ctx context.Context, id string) (execution.Record, error) {
	return r.fake.Lookup(ctx, "owner", id)
}

type cancellationSessions struct{ session.Repository }

func (cancellationSessions) SessionByID(_ context.Context, id string) (session.Record, error) {
	return session.Record{ID: id, OwnerID: "owner", Status: session.StateReady, RuntimeIncarnation: "incarnation", RuntimeReachable: true}, nil
}

type cancellationRuntime struct {
	appRuntime.SandboxRuntime
	terminal  chan struct{}
	reason    string
	startedAt *time.Time
	opens     atomic.Int32
}

func (r *cancellationRuntime) OpenAgent(_ context.Context, _ appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.opens.Add(1)
	return &cancellationBridge{terminal: r.terminal, reason: r.reason, startedAt: r.startedAt}, nil
}

type cancellationBridge struct {
	appRuntime.AgentBridge
	terminal      <-chan struct{}
	reason        string
	startedAt     *time.Time
	id, requestID string
}

func (b *cancellationBridge) Send(_ context.Context, input any) error {
	message := input.(map[string]any)
	b.id, b.requestID = message["execution_id"].(string), message["request_id"].(string)
	return nil
}

func (b *cancellationBridge) Receive(ctx context.Context, target any) error {
	message := map[string]any{"type": "execution.state"}
	state := map[string]any{"id": b.id, "runtime_incarnation": "incarnation", "status": "canceling", "earliest_cursor": 1}
	if b.startedAt != nil {
		state["started_at"] = b.startedAt
	}
	if b.requestID != "" {
		message["type"], message["request_id"] = "execution.subscribe.result", b.requestID
		message["output"] = map[string]any{"earliest_cursor": 1}
		b.requestID = ""
	} else {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.terminal:
		}
	}
	select {
	case <-b.terminal:
		state["status"], state["reason"] = "canceled", b.reason
		state["output_complete"], state["resource_state"] = true, "drained"
	default:
	}
	message["execution"] = state
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

func (*cancellationBridge) Close() error { return nil }
