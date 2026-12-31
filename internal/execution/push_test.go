package execution

import (
	"context"
	"encoding/json"
	"errors"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type quietPushBridge struct {
	streamFixture
	keepalive bool
}

func (b *quietPushBridge) Identity() appRuntime.AgentIdentity {
	if b.keepalive {
		return appRuntime.AgentIdentity{Capabilities: appRuntime.CurrentCapabilities()}
	}
	return appRuntime.AgentIdentity{}
}
func (b *quietPushBridge) Receive(ctx context.Context, value any) error {
	if len(b.queue) > 0 {
		return b.streamFixture.Receive(ctx, value)
	}
	if !b.keepalive {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		raw, _ := json.Marshal(agentSubscriptionMessage{AgentMessage: appRuntime.AgentMessage{Type: "execution.keepalive"}, ExecutionID: "job", RuntimeIncarnation: "incarnation"})
		return json.Unmarshal(raw, value)
	}
}
func TestQuietExecutionUsesPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &quietPushBridge{keepalive: true}
		b.page = func(int, uint64) agentSubscriptionMessage { return streamPage(StateRunning, 1, 0) }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		after := uint64(0)
		heartbeats := 0
		go func() {
			done <- readAgentStream(ctx, b, streamRecord(), &after, func(f StreamFrame) error {
				if f.Kind == "keepalive" {
					heartbeats++
				}
				return nil
			})
		}()
		time.Sleep(65 * time.Second)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if b.requests != 1 || heartbeats != 6 {
			t.Fatalf("subscriptions=%d keepalives=%d", b.requests, heartbeats)
		}
	})
}

func TestFanoutReplaysJournalThenDeduplicatesBufferedLiveFrames(t *testing.T) {
	hub := newExecutionFanout()
	hub.observe(StreamFrame{Kind: "keepalive"}, "incarnation")
	fixture := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
		return streamPage(StateRunning, 1, 2, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "eA=="}, agentOutputChunk{Cursor: 2, Stream: "stdout", Data: "eQ=="})
	}}
	var cursors []uint64
	var high uint64
	err := streamFanout(t.Context(), hub.attachment(streamRecord(), 0), newFiniteReplayBridge(fixture, nil, appRuntime.Sandbox{}), func(f StreamFrame) error {
		if f.Kind == "state" {
			if !fixture.closed {
				t.Fatal("replay held control admission while delivering a page")
			}
			for _, cursor := range []uint64{2, 3} {
				hub.observe(StreamFrame{Kind: "output", Output: &Event{Sequence: cursor, Stream: "stdout", Data: "eg=="}}, "incarnation")
			}
			hub.observe(StreamFrame{Kind: "terminal", State: &StreamState{Status: StateSucceeded, OutputComplete: true}}, "incarnation")
			hub.disconnect(errors.New("owner completed"))
		}
		if f.Output != nil {
			cursors = append(cursors, f.Output.Sequence)
		}
		if f.Kind == "terminal" {
			high = f.State.HighWater
		}
		return nil
	})
	if err != nil || !reflect.DeepEqual(cursors, []uint64{1, 2, 3}) || high != 2 || fixture.requests != 1 || !fixture.closed {
		t.Fatalf("cursors=%v high=%d requests=%d closed=%v err=%v", cursors, high, fixture.requests, fixture.closed, err)
	}
}
func TestFanoutDropsOnlySlowAttachment(t *testing.T) {
	hub := newExecutionFanout()
	slow := &executionReader{frames: make(chan StreamFrame, 1), done: make(chan struct{})}
	fast := &executionReader{frames: make(chan StreamFrame, 1), done: make(chan struct{})}
	hub.readers[slow] = struct{}{}
	hub.readers[fast] = struct{}{}
	for range 3 {
		hub.observe(StreamFrame{Kind: "keepalive"}, "incarnation")
		<-fast.frames
		hub.mu.Lock()
		fast.bytes -= 1024
		hub.mu.Unlock()
	}
	select {
	case <-slow.done:
	default:
		t.Fatal("slow reader retained")
	}
	select {
	case <-fast.done:
		t.Fatal("healthy reader dropped")
	default:
	}
}

func (b *quietPushBridge) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return b, nil
}
func TestHealthyExecutionMonitorSkipsInsuranceInspection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bridge := &quietPushBridge{keepalive: true}
		bridge.page = func(int, uint64) agentSubscriptionMessage { return streamPage(StateRunning, 1, 0) }
		record := streamRecord()
		service, sessions := checkpointService(t, bridge, checkpointRecords(record), 2)
		service.startAgentMonitor(sessions.record, record)
		hub := service.fanout(record.ID)
		<-hub.ready
		synctest.Wait()
		for range 3 {
			if err := service.Reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(65 * time.Second)
		service.mu.Lock()
		active := service.active[record.ID]
		service.mu.Unlock()
		active.cancel()
		<-active.done
		if bridge.requests != 1 {
			t.Fatalf("healthy monitor was polled: requests=%d", bridge.requests)
		}
	})
}

func TestCompletedExecutionReplaysAfterLiveOwnerRetires(t *testing.T) {
	bridge := &quietPushBridge{keepalive: true}
	bridge.page = func(int, uint64) agentSubscriptionMessage { return streamPage(StateSucceeded, 1, 0) }
	record := streamRecord()
	record.Status = StateSucceeded
	record.OutputComplete = true
	service, _ := checkpointService(t, bridge, checkpointRecords(record), 2)
	hub := newExecutionFanout()
	hub.disconnect(errors.New("owner retired"))
	done := make(chan struct{})
	close(done)
	service.active[record.ID] = &activeExecution{cancel: func() {}, done: done, fanout: hub}
	terminal := false
	if err := service.Stream(t.Context(), record.OwnerID, record.ID, 0, func(frame StreamFrame) error {
		if frame.Kind == "terminal" {
			terminal = true
		}
		return nil
	}); err != nil || !terminal {
		t.Fatal("completed journal could not be replayed", terminal, err)
	}
}

type quietFanoutRuntime struct {
	executionRuntime
	subscriptions, reads atomic.Int32
}

func (r *quietFanoutRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge := &quietFanoutBridge{runtime: r}
	bridge.keepalive = true
	bridge.page = func(int, uint64) agentSubscriptionMessage { return streamPage(StateRunning, 1, 0) }
	return bridge, nil
}

type quietFanoutBridge struct {
	quietPushBridge
	runtime *quietFanoutRuntime
}

func (b *quietFanoutBridge) Send(ctx context.Context, value any) error {
	switch value.(map[string]any)["type"] {
	case "execution.subscribe":
		b.runtime.subscriptions.Add(1)
	case "execution.read":
		b.runtime.reads.Add(1)
	}
	return b.quietPushBridge.Send(ctx, value)
}

type quietOutputBudget struct{ calls atomic.Int32 }

func (b *quietOutputBudget) Ensure(context.Context, string, string) error { b.calls.Add(1); return nil }
func TestQuietExecutionFanoutHasOneSubscriberAndNoQuotaPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runtime := &quietFanoutRuntime{}
		record := streamRecord()
		service, sessions := checkpointService(t, runtime, checkpointRecords(record), 2)
		budget := &quietOutputBudget{}
		service.SetOutputBudget(budget)
		service.startAgentMonitor(sessions.record, record)
		<-service.fanout(record.ID).ready
		ctx, cancel := context.WithCancel(t.Context())
		caught := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- service.Stream(ctx, record.OwnerID, record.ID, 0, func(frame StreamFrame) error {
				if frame.Kind == "caught_up" {
					close(caught)
				}
				return nil
			})
		}()
		<-caught
		time.Sleep(65 * time.Second)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		service.mu.Lock()
		active := service.active[record.ID]
		service.mu.Unlock()
		active.cancel()
		<-active.done
		if runtime.subscriptions.Load() != 1 || runtime.reads.Load() != 1 || budget.calls.Load() != 0 {
			t.Fatalf("quiet budgets: subscriptions=%d reads=%d quota_inspects=%d", runtime.subscriptions.Load(), runtime.reads.Load(), budget.calls.Load())
		}
	})
}

type finitePageRuntime struct {
	executionRuntime
	next  *streamFixture
	opens int
}

func (r *finitePageRuntime) OpenAgent(ctx context.Context, _ appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if !appRuntime.IsControlContext(ctx) {
		return nil, errors.New("replay page did not use finite control admission")
	}
	r.opens++
	return r.next, nil
}
func TestFiniteReplayReopensEachPageAndReleasesBeforeDelivery(t *testing.T) {
	first := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
		return streamPage(StateSucceeded, 1, 2, agentOutputChunk{Cursor: 1, Stream: "stdout", Data: "eA=="})
	}}
	second := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
		return streamPage(StateSucceeded, 1, 2, agentOutputChunk{Cursor: 2, Stream: "stdout", Data: "eQ=="})
	}}
	runtime := &finitePageRuntime{next: second}
	bridge := newFiniteReplayBridge(first, runtime, appRuntime.Sandbox{})
	defer bridge.Close()
	after := uint64(0)
	var output []uint64
	terminal := false
	err := readAgentStream(t.Context(), bridge, streamRecord(), &after, func(f StreamFrame) error {
		if !first.closed {
			t.Fatal("first page retained control during callback")
		}
		if runtime.opens > 0 && !second.closed {
			t.Fatal("next page retained control during callback")
		}
		if f.Output != nil {
			output = append(output, f.Output.Sequence)
		}
		terminal = terminal || f.Kind == "terminal"
		return nil
	})
	if err != nil || runtime.opens != 1 || !terminal || !reflect.DeepEqual(output, []uint64{1, 2}) {
		t.Fatal(output, terminal, runtime.opens, err)
	}
}

type invalidFanoutRuntime struct{ quietFanoutRuntime }

func (r *invalidFanoutRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	bridge := &invalidFanoutBridge{}
	bridge.keepalive = true
	bridge.page = func(int, uint64) agentSubscriptionMessage { return streamPage(StateRunning, 1, 0) }
	return bridge, nil
}

type invalidFanoutBridge struct{ quietPushBridge }

func (b *invalidFanoutBridge) Receive(ctx context.Context, value any) error {
	if len(b.queue) == 0 {
		return json.Unmarshal([]byte(`{"type":"execution.output","execution_id":"foreign","cursor":1,"stream":"stdout","data":"eA=="}`), value)
	}
	return b.quietPushBridge.Receive(ctx, value)
}
func TestFanoutPreservesPermanentSourceFailureForNewAttachments(t *testing.T) {
	runtime := &invalidFanoutRuntime{}
	record := streamRecord()
	service, sessions := checkpointService(t, runtime, checkpointRecords(record), 2)
	hub := newExecutionFanout()
	done := make(chan struct{})
	close(done)
	service.active[record.ID] = &activeExecution{fanout: hub, cancel: func() {}, done: done}
	after := uint64(0)
	_, sourceErr := service.monitorAgentConnection(t.Context(), sessions.record, record, &after)
	var failure *StreamError
	if !errors.As(sourceErr, &failure) || failure.Retryable || failure.Code != "runtime_identity_changed" {
		t.Fatal("fixture did not produce permanent source failure", sourceErr)
	}
	err := service.Stream(t.Context(), record.OwnerID, record.ID, 0, func(StreamFrame) error { return nil })
	failure = nil
	if !errors.As(err, &failure) || failure.Retryable || failure.Code != "runtime_identity_changed" {
		t.Fatal("fanout changed permanent source failure into retry", err)
	}
}

// keepaliveBridge delivers raw runtime messages, then waits.
type keepaliveBridge struct{ messages []string }

func (b *keepaliveBridge) Identity() appRuntime.AgentIdentity { return appRuntime.AgentIdentity{} }
func (b *keepaliveBridge) Send(context.Context, any) error    { return nil }
func (b *keepaliveBridge) Close() error                       { return nil }
func (b *keepaliveBridge) Receive(ctx context.Context, value any) error {
	if len(b.messages) == 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	raw := b.messages[0]
	b.messages = b.messages[1:]
	return json.Unmarshal([]byte(raw), value)
}

// A newer runtime adds the sandbox oom_kill count to its keepalive; an older
// one sends none. Neither changes the public keepalive.
func TestKeepaliveCarriesTheSandboxOOMKillCountInternally(t *testing.T) {
	record := streamRecord()
	bridge := &keepaliveBridge{messages: []string{
		`{"type":"execution.keepalive","execution_id":"` + record.ID + `","runtime_incarnation":"` + record.RuntimeIncarnation + `","sandbox_oom_kills":3}`,
		`{"type":"execution.keepalive","execution_id":"` + record.ID + `","runtime_incarnation":"` + record.RuntimeIncarnation + `"}`,
	}}
	var counts []*uint64
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	after := uint64(0)
	_, _ = waitAgentStream(ctx, bridge, record, &after, func(f StreamFrame) error {
		if f.Keepalive != nil {
			counts = append(counts, f.Keepalive.SandboxOOMKills)
		}
		return nil
	})
	if len(counts) != 2 || counts[0] == nil || *counts[0] != 3 || counts[1] != nil {
		t.Fatalf("counts = %v", counts)
	}
	public, _ := json.Marshal(StreamKeepalive{ID: record.ID, RuntimeIncarnation: record.RuntimeIncarnation, SandboxOOMKills: counts[0]})
	if string(public) != `{"id":"`+record.ID+`","runtime_incarnation":"`+record.RuntimeIncarnation+`"}` {
		t.Fatalf("public keepalive = %s", public)
	}
}
