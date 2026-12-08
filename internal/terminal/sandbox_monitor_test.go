package terminal

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type metadataRuntime struct {
	appRuntime.AgentRuntime
	base     *terminalAgentRuntime
	frames   chan map[string]any
	opens    atomic.Int32
	allOpens atomic.Int32
	inspects atomic.Int32
}

func TestSandboxSubscriptionEvictsCompletedTabsAcrossChurn(t *testing.T) {
	service, _, base := newTerminalService(t)
	runtime := &metadataRuntime{AgentRuntime: base, base: base, frames: make(chan map[string]any, 128)}
	service.runtime = runtime
	defer service.Shutdown()
	for i := range 32 {
		record, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: fmt.Sprintf("churn-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		base.mu.Lock()
		remote := base.terminals[record.ID]
		remote.Status = StateEnded
		base.terminals[record.ID] = remote
		base.mu.Unlock()
		runtime.frames <- map[string]any{"type": "sandbox.terminal", "runtime_incarnation": "incarnation", "terminal": remote}
		deadline := time.Now().Add(2 * time.Second)
		for {
			stored, err := service.repository.TerminalByID(t.Context(), record.ID)
			service.streamMu.Lock()
			active, retained := false, 0
			for _, monitor := range service.streams {
				active = monitor.active
				retained += len(monitor.records)
			}
			service.streamMu.Unlock()
			if err == nil && stored.State == StateEnded && active && retained == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("cycle%d: state=%s retained=%d active=%t err=%v", i, stored.State, retained, active, err)
			}
			time.Sleep(time.Millisecond)
		}
	}
	if runtime.opens.Load() != 1 {
		t.Fatalf("churn replaced healthy subscription: opens=%d", runtime.opens.Load())
	}
}

func TestSandboxSubscriptionEvictsCloseReplyBeforeMetadata(t *testing.T) {
	service, _, runtime := newTerminalService(t)
	defer service.Shutdown()
	monitor := &sandboxMonitor{active: true, records: map[string]Record{}}
	subscription := sandboxSubscription{service: service, owner: Record{OwnerID: "owner", SessionID: "session"}, target: RuntimeTarget{Sandbox: appRuntime.Sandbox{RuntimeIncarnation: "incarnation"}}, monitor: monitor}
	for i := range 32 {
		record, err := service.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: fmt.Sprintf("close-churn-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		runtime.mu.Lock()
		remote := runtime.terminals[record.ID]
		runtime.mu.Unlock()
		if err := subscription.applyTerminal(t.Context(), remote); err != nil {
			t.Fatal(err)
		}
		closed, err := service.Close(t.Context(), "owner", record.ID, fmt.Sprintf("close-%d", i), false)
		if err != nil || closed.State != StateEnded || closed.ClosedAt == nil {
			t.Fatalf("Close=%+v err=%v", closed, err)
		}
		foreign := remote
		foreign.Generation++
		if err := subscription.applyTerminal(t.Context(), foreign); err != nil {
			t.Fatal(err)
		}
		if len(monitor.records) != 1 {
			t.Fatal("foreign generation changed the live cache")
		}
		if i%2 == 0 {
			remote.Status = StateEnded
		}
		if err := subscription.applyTerminal(t.Context(), remote); err != nil {
			t.Fatal(err)
		}
		if len(monitor.records) != 0 {
			t.Fatalf("cycle%d: closed reply retained %d records", i, len(monitor.records))
		}
		stored, err := service.repository.TerminalByID(t.Context(), record.ID)
		if err != nil || stored.State != StateEnded || stored.ClosedAt == nil {
			t.Fatalf("late metadata rewound Close: %+v %v", stored, err)
		}
	}
}

func (r *metadataRuntime) OpenAgent(ctx context.Context, sandbox appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.allOpens.Add(1)
	bridge, err := r.AgentRuntime.OpenAgent(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	if !appRuntime.IsMetadataContext(ctx) {
		return &inspectCountingBridge{AgentBridge: bridge, count: &r.inspects}, nil
	}
	r.opens.Add(1)
	identity := bridge.Identity()
	identity.Capabilities = appRuntime.CurrentCapabilities()
	return &metadataBridge{runtime: r, identity: identity}, nil
}

type inspectCountingBridge struct {
	appRuntime.AgentBridge
	count *atomic.Int32
}

func (b *inspectCountingBridge) Send(ctx context.Context, value any) error {
	if message, ok := value.(map[string]any); ok && message["type"] == "terminal.inspect" {
		b.count.Add(1)
	}
	return b.AgentBridge.Send(ctx, value)
}

type metadataBridge struct {
	runtime  *metadataRuntime
	identity appRuntime.AgentIdentity
}

func (b *metadataBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (b *metadataBridge) Close() error                       { return nil }
func (b *metadataBridge) Send(context.Context, any) error {
	b.runtime.frames <- map[string]any{"type": "sandbox.snapshot.begin", "runtime_incarnation": "incarnation"}
	b.runtime.base.mu.Lock()
	for _, terminal := range b.runtime.base.terminals {
		b.runtime.frames <- map[string]any{"type": "sandbox.terminal", "runtime_incarnation": "incarnation", "terminal": terminal}
	}
	b.runtime.base.mu.Unlock()
	b.runtime.frames <- map[string]any{"type": "sandbox.snapshot.end", "runtime_incarnation": "incarnation"}
	return nil
}
func (b *metadataBridge) Receive(ctx context.Context, value any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case frame := <-b.runtime.frames:
		payload, _ := json.Marshal(frame)
		return json.Unmarshal(payload, value)
	}
}

func TestSandboxSubscriptionReplacesPerTerminalInspect(t *testing.T) {
	s, _, base := newTerminalService(t)
	runtime := &metadataRuntime{AgentRuntime: base, base: base, frames: make(chan map[string]any, 32)}
	s.runtime = runtime
	defer s.Shutdown()
	first, err := s.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "stream-one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Open(t.Context(), OpenRequest{OwnerID: "owner", SessionID: "session", OperationID: "stream-two"})
	if err != nil {
		t.Fatal(err)
	}
	base.mu.Lock()
	remote := base.terminals[second.ID]
	base.mu.Unlock()
	runtime.frames <- map[string]any{"type": "sandbox.terminal", "runtime_incarnation": "incarnation", "terminal": remote}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s.streamMu.Lock()
		ready := false
		for _, monitor := range s.streams {
			ready = monitor.active && len(monitor.records) == 2
		}
		s.streamMu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.streamMu.Lock()
	ready := false
	for _, monitor := range s.streams {
		ready = monitor.active && len(monitor.records) == 2
	}
	s.streamMu.Unlock()
	if !ready {
		t.Fatal("metadata snapshot did not load both terminals")
	}
	before := runtime.inspects.Load()
	beforeOpens := runtime.allOpens.Load()
	for range 3 {
		if err := s.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.allOpens.Load() != beforeOpens || runtime.inspects.Load() != before {
		t.Fatalf("healthy periodic reconciliation opened %d bridges and sent %d inspects", runtime.allOpens.Load()-beforeOpens, runtime.inspects.Load()-before)
	}
	timer := time.NewTimer(2100 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	case <-timer.C:
	}
	if runtime.opens.Load() != 1 || runtime.inspects.Load() != before {
		t.Fatalf("one sandbox used %d metadata opens and %d periodic terminal inspects", runtime.opens.Load(), runtime.inspects.Load()-before)
	}
	base.mu.Lock()
	changed := base.terminals[first.ID]
	changed.DisplayState = DisplayPaused
	base.mu.Unlock()
	runtime.frames <- map[string]any{"type": "sandbox.terminal", "runtime_incarnation": "incarnation", "terminal": changed}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		record, _ := s.repository.TerminalByID(t.Context(), first.ID)
		if record.DisplayState == DisplayPaused {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("metadata delta was not applied without PTY attachment")
}

func TestSandboxCleanupResultNotifiesWithoutReconciliation(t *testing.T) {
	service, repository, _ := newTerminalService(t)
	defer service.Shutdown()
	stopped := time.Now().UTC().Add(-10 * time.Second)
	current := Record{ID: "stopping", OwnerID: "owner", SessionID: "session", OperationID: "open", CloseOperationID: "close", Generation: 1, RuntimeIncarnation: "incarnation", State: StateStopping, LaunchKind: "terminal", EndReason: EndTerminationUnconfirmed, StopRequestedAt: &stopped}
	repository.records[current.ID] = current
	changes := 0
	service.SetSessionChangeNotifier(func(owner, sessionID string) {
		if owner != "owner" || sessionID != "session" {
			t.Error("wrong invalidation scope")
		}
		changes++
	})
	monitor := &sandboxMonitor{records: map[string]Record{current.ID: current}}
	target := RuntimeTarget{Sandbox: appRuntime.Sandbox{ContainerID: "container", RuntimeIncarnation: "incarnation"}}
	subscription := sandboxSubscription{service: service, target: target, owner: current, monitor: monitor}
	remote := runtimeTerminal{ID: current.ID, Generation: 1, RuntimeIncarnation: "incarnation", Status: StateStopping, EndReason: EndTerminationUnconfirmed, CleanupStatus: "unconfirmed", CleanupReason: "cgroup_populated", StopRequestedAt: &stopped}
	if err := subscription.applyTerminal(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	record, _ := repository.TerminalByID(t.Context(), current.ID)
	if record.CleanupStatus != "unconfirmed" || changes != 1 {
		t.Fatalf("cleanup result was hidden until reconciliation: record=%+v notifications=%d", record, changes)
	}
	if err := subscription.applyTerminal(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	if changes != 1 {
		t.Fatal("identical cleanup result republished")
	}
	remote.Status, remote.CleanupStatus, remote.CleanupReason, remote.EndReason, remote.Closed = StateEnded, "confirmed", "drained", EndUserTerminated, true
	if err := subscription.applyTerminal(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	record, _ = repository.TerminalByID(t.Context(), current.ID)
	if record.State != StateEnded || record.ClosedAt == nil || changes != 2 {
		t.Fatalf("confirmed cleanup did not remove the tab immediately: %+v notifications=%d", record, changes)
	}
}
