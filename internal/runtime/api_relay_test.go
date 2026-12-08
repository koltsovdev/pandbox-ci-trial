package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type relayTestBridge struct {
	incoming chan RelayEnvelope
	outgoing chan RelayEnvelope
	closed   chan struct{}
	once     sync.Once
}

func (b *relayTestBridge) Identity() AgentIdentity {
	return AgentIdentity{SessionID: "sandbox", Incarnation: "runtime"}
}
func (b *relayTestBridge) Close() error { b.once.Do(func() { close(b.closed) }); return nil }
func (b *relayTestBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var message RelayEnvelope
	_ = json.Unmarshal(raw, &message)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closed:
		return errors.New("closed")
	case b.outgoing <- message:
		return nil
	}
}
func (b *relayTestBridge) Receive(ctx context.Context, value any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.closed:
		return errors.New("closed")
	case message := <-b.incoming:
		raw, _ := json.Marshal(message)
		return json.Unmarshal(raw, value)
	}
}
func startRelay(t *testing.T, handler RelayHandler) (*relayTestBridge, RelayEnvelope, <-chan error) {
	t.Helper()
	b := &relayTestBridge{incoming: make(chan RelayEnvelope, 8), outgoing: make(chan RelayEnvelope, 8), closed: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- ServeAPIRelay(t.Context(), b, handler, func(string, string, string, int) {}) }()
	t.Cleanup(func() { b.Close() })
	subscription := <-b.outgoing
	subscription.Type = "api.ready"
	b.incoming <- subscription
	return b, subscription, done
}
func TestAPIRelayCorrelatesCancelsAndDoesNotReplay(t *testing.T) {
	accepted := make(chan RelayEnvelope, 2)
	canceled := make(chan bool, 2)
	b, identity, done := startRelay(t, func(ctx context.Context, envelope RelayEnvelope) json.RawMessage {
		if string(envelope.Request) == `{"operation":"get"}` {
			return json.RawMessage(`{"status":200}`)
		}
		accepted <- envelope
		<-ctx.Done()
		canceled <- true
		return json.RawMessage(`{"outcome":"outcome_unknown"}`)
	})
	request := identity
	request.Type = "api.request"
	request.RequestID = "first"
	request.Sequence = 1
	request.Deadline = time.Now().Add(RelayDeadline).UnixMilli()
	request.Request = json.RawMessage(`{"operation":"post"}`)
	b.incoming <- request
	<-accepted
	cancel := request
	cancel.Type = "api.cancel"
	b.incoming <- cancel
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("cancel did not propagate")
	}
	// The Sandbox already failed the canceled call; only the next reply is sent.
	completed := request
	completed.RequestID, completed.Sequence, completed.Request = "get", 2, json.RawMessage(`{"operation":"get"}`)
	b.incoming <- completed
	response := <-b.outgoing
	if response.RequestID != "get" || response.Generation != identity.Generation || response.Type != "api.response" {
		t.Fatal("lost correlation", response.RequestID, response.Type)
	}
	request.RequestID = "second"
	request.Sequence = 3
	b.incoming <- request
	<-accepted
	b.Close()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("disconnect retained pending")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("relay did not close")
	}
	if len(accepted) != 0 {
		t.Fatal("business request replayed")
	}
}
func TestAPIRelayRejectsOldGenerationAndReusedSequence(t *testing.T) {
	// The budget's refusal is TestAPIRelayHoldsTheChargeUntilItsHandlerEnded.
	for _, kind := range []string{"generation", "sequence"} {
		t.Run(kind, func(t *testing.T) {
			accepted := make(chan bool, 3)
			b, identity, done := startRelay(t, func(ctx context.Context, _ RelayEnvelope) json.RawMessage {
				accepted <- true
				<-ctx.Done()
				return json.RawMessage(`{}`)
			})
			request := identity
			request.Type = "api.request"
			request.RequestID = "one"
			request.Sequence = 1
			request.Deadline = time.Now().Add(RelayDeadline).UnixMilli()
			request.Request = json.RawMessage(`{}`)
			b.incoming <- request
			<-accepted
			switch kind {
			case "generation":
				request.Generation = "old"
			case "sequence":
				request.RequestID = "replay"
			}
			b.incoming <- request
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("invalid request accepted")
				}
			case <-time.After(time.Second):
				t.Fatal("relay failed to reject invalid frame")
			}
		})
	}
}

// The byte budget admits about 20 small
// requests at once and refuses the next one before dispatch. A canceled or
// expired request keeps its charge until its handler ended: with the budget
// full and that handler held by a barrier, the next attempt is refused until
// the handler returns. A canceled request's reply is never sent.
func TestAPIRelayHoldsTheChargeUntilItsHandlerEnded(t *testing.T) {
	for _, ending := range []string{"cancel", "deadline"} {
		t.Run(ending, func(t *testing.T) {
			// r00's handler is held by its own barrier, the others until the end.
			held, rest := make(chan struct{}), make(chan struct{})
			var releaseRest sync.Once
			t.Cleanup(func() { releaseRest.Do(func() { close(rest) }) })
			accepted := make(chan string, 64)
			ended := make(chan string, 64)
			b, identity, done := startRelay(t, func(ctx context.Context, envelope RelayEnvelope) json.RawMessage {
				accepted <- envelope.RequestID
				<-ctx.Done()
				if envelope.RequestID == "r00" {
					<-held
				} else {
					<-rest
				}
				ended <- envelope.RequestID
				return json.RawMessage(`{"outcome":"outcome_unknown"}`)
			})
			sequence := int64(0)
			send := func(id string, deadline time.Time) {
				sequence++
				request := identity
				request.Type, request.RequestID, request.Sequence = "api.request", id, sequence
				request.Deadline = deadline.UnixMilli()
				request.Request = json.RawMessage(`{"method":"GET","target":"/status","headers":{},"body":""}`)
				b.incoming <- request
			}
			expect := func(id string, admitted bool) {
				t.Helper()
				select {
				case got := <-accepted:
					if !admitted || got != id {
						t.Fatalf("%s admitted (want %s admitted: %v)", got, id, admitted)
					}
				case message := <-b.outgoing:
					if admitted || message.RequestID != id || message.Type != "api.rejected" || message.Reason != "relay_overloaded" || message.Outcome != "not_dispatched" {
						t.Fatalf("%s: %s %s %s (want admitted: %v)", id, message.Type, message.Reason, message.Outcome, admitted)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("%s neither admitted nor refused", id)
				}
			}
			probe := identity
			probe.Type, probe.RequestID, probe.Sequence = "api.request", "r00", 10
			probe.Deadline = time.Now().UnixMilli()
			probe.Request = json.RawMessage(`{"method":"GET","target":"/status","headers":{},"body":""}`)
			frame, _ := json.Marshal(probe)
			fit := RelayBudgetBytes / relayCharge(len(frame))
			if fit < 20 {
				t.Fatalf("%d small requests fit the budget", fit)
			}
			first := time.Now().Add(RelayDeadline)
			if ending == "deadline" {
				first = time.Now().Add(300 * time.Millisecond)
			}
			send("r00", first)
			expect("r00", true)
			for i := 1; i < fit; i++ {
				send(fmt.Sprintf("r%02d", i), time.Now().Add(RelayDeadline))
				expect(fmt.Sprintf("r%02d", i), true)
			}
			send("full", time.Now().Add(RelayDeadline))
			expect("full", false)
			if ending == "cancel" {
				cancel := identity
				cancel.Type, cancel.RequestID = "api.cancel", "r00"
				b.incoming <- cancel
			} else {
				time.Sleep(400 * time.Millisecond)
			}
			// The handler saw its end, but is held: its charge is still held.
			send("held", time.Now().Add(RelayDeadline))
			expect("held", false)
			close(held)
			if got := <-ended; got != "r00" {
				t.Fatalf("%s ended first", got)
			}
			if ending == "deadline" {
				if reply := <-b.outgoing; reply.RequestID != "r00" || reply.Type != "api.response" {
					t.Fatalf("expired request's reply = %+v", reply)
				}
			}
			var admittedNext bool
			for attempt := 0; attempt < 50 && !admittedNext; attempt++ {
				id := fmt.Sprintf("next%02d", attempt)
				send(id, time.Now().Add(RelayDeadline))
				select {
				case got := <-accepted:
					admittedNext = got == id
				case message := <-b.outgoing:
					if message.RequestID == "r00" {
						t.Fatal("canceled request reply was sent on the shared channel")
					}
					time.Sleep(10 * time.Millisecond)
				case <-time.After(2 * time.Second):
					t.Fatal("no answer")
				}
			}
			if !admittedNext {
				t.Fatal("the released charge never admitted the next request")
			}
			b.Close()
			releaseRest.Do(func() { close(rest) })
			<-done
		})
	}
}

// replyGateBridge holds the reply to one request until released.
type replyGateBridge struct {
	*relayTestBridge
	id      string
	sending chan struct{}
	release chan struct{}
}

func (b *replyGateBridge) Send(ctx context.Context, value any) error {
	if message, ok := value.(RelayEnvelope); ok && message.Type == "api.response" && message.RequestID == b.id {
		close(b.sending)
		<-b.release
	}
	return b.relayTestBridge.Send(ctx, value)
}

// A request's charge is held while its reply is being sent: with the budget
// full and the reply held, the next request is refused.
func TestAPIRelayHoldsTheChargeUntilTheReplyIsSent(t *testing.T) {
	inner := &relayTestBridge{incoming: make(chan RelayEnvelope, 64), outgoing: make(chan RelayEnvelope, 64), closed: make(chan struct{})}
	b := &replyGateBridge{relayTestBridge: inner, id: "r00", sending: make(chan struct{}), release: make(chan struct{})}
	rest := make(chan struct{})
	accepted := make(chan string, 64)
	done := make(chan error, 1)
	go func() {
		done <- ServeAPIRelay(t.Context(), b, func(ctx context.Context, envelope RelayEnvelope) json.RawMessage {
			accepted <- envelope.RequestID
			if envelope.RequestID != "r00" {
				select {
				case <-ctx.Done():
				case <-rest:
				}
			}
			return json.RawMessage(`{"status":200}`)
		}, func(string, string, string, int) {})
	}()
	identity := <-inner.outgoing
	identity.Type = "api.ready"
	inner.incoming <- identity
	sequence := int64(0)
	send := func(id string) {
		sequence++
		request := identity
		request.Type, request.RequestID, request.Sequence = "api.request", id, sequence
		request.Deadline = time.Now().Add(RelayDeadline).UnixMilli()
		request.Request = json.RawMessage(`{"method":"GET","target":"/status","headers":{},"body":""}`)
		inner.incoming <- request
	}
	probe := identity
	probe.Type, probe.RequestID, probe.Sequence = "api.request", "r00", 10
	probe.Deadline = time.Now().UnixMilli()
	probe.Request = json.RawMessage(`{"method":"GET","target":"/status","headers":{},"body":""}`)
	frame, _ := json.Marshal(probe)
	fit := RelayBudgetBytes / relayCharge(len(frame))
	for i := 0; i < fit; i++ {
		send(fmt.Sprintf("r%02d", i))
		<-accepted
	}
	<-b.sending // r00's handler ended; its reply is held
	send("held")
	select {
	case message := <-inner.outgoing:
		if message.RequestID != "held" || message.Type != "api.rejected" || message.Reason != "relay_overloaded" {
			t.Fatalf("while the reply is held: %+v", message)
		}
	case got := <-accepted:
		close(b.release)
		close(rest)
		t.Fatalf("%s admitted while the reply was held", got)
	case <-time.After(2 * time.Second):
		t.Fatal("no answer")
	}
	close(b.release)
	if message := <-inner.outgoing; message.RequestID != "r00" || message.Type != "api.response" {
		t.Fatalf("reply = %+v", message)
	}
	admitted := false
	for attempt := 0; attempt < 50 && !admitted; attempt++ {
		id := fmt.Sprintf("next%02d", attempt)
		send(id)
		select {
		case got := <-accepted:
			admitted = got == id
		case <-inner.outgoing:
			time.Sleep(10 * time.Millisecond)
		case <-time.After(2 * time.Second):
			t.Fatal("no answer")
		}
	}
	if !admitted {
		t.Fatal("the charge was not released after the reply")
	}
	close(rest)
	b.Close()
	<-done
}

// The budget and the response quota are the same constants in the Sandbox's
// relay (runtime-agent/src/api-relay.mjs).
func TestAPIRelayBudgetMatchesTheSandbox(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "runtime-agent", "src", "api-relay.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{"API_RELAY_BUDGET_BYTES": RelayBudgetBytes, "API_RESPONSE_QUOTA_BYTES": RelayResponseQuotaBytes} {
		match := regexp.MustCompile(`export const ` + name + ` = ([0-9]+);`).FindSubmatch(source)
		if match == nil {
			t.Fatalf("%s is not a literal in api-relay.mjs", name)
		}
		if got, _ := strconv.Atoi(string(match[1])); got != want {
			t.Fatalf("%s = %d in the Sandbox, %d in the Manager", name, got, want)
		}
	}
}

// A request that expires in transit is answered alone; its neighbor keeps
// running and the generation stays open.
func TestAPIRelayExpiredRequestDoesNotCloseItsNeighborGeneration(t *testing.T) {
	accepted := make(chan string, 2)
	finished := make(chan error, 2)
	b, identity, done := startRelay(t, func(ctx context.Context, envelope RelayEnvelope) json.RawMessage {
		accepted <- envelope.RequestID
		<-ctx.Done()
		finished <- context.Cause(ctx)
		return json.RawMessage(`{}`)
	})
	request := identity
	request.Type, request.RequestID, request.Sequence = "api.request", "neighbor", 1
	request.Deadline = time.Now().Add(20 * time.Second).UnixMilli()
	request.Request = json.RawMessage(`{}`)
	b.incoming <- request
	<-accepted
	request.RequestID, request.Sequence, request.Deadline = "late", 2, time.Now().UnixMilli()
	b.incoming <- request
	select {
	case rejected := <-b.outgoing:
		if rejected.Type != "api.rejected" || rejected.RequestID != "late" || rejected.Reason != "request_timeout" || rejected.Outcome != "not_dispatched" {
			t.Fatalf("expired request answer = %+v", rejected)
		}
	case err := <-done:
		t.Fatal("expired request closed the relay generation:", err)
	case <-time.After(time.Second):
		t.Fatal("expired request was not answered")
	}
	select {
	case err := <-finished:
		t.Fatal("neighbor was canceled by the expired request:", err)
	case err := <-done:
		t.Fatal("relay generation closed:", err)
	default:
	}
	request.RequestID, request.Sequence, request.Deadline = "next", 3, time.Now().Add(RelayDeadline).UnixMilli()
	b.incoming <- request
	if got := <-accepted; got != "next" {
		t.Fatal("generation stopped admitting requests", got)
	}
}

func TestAPIRelayWorstCaseBodiesAndDocumentationFitCurrentFrames(t *testing.T) {
	request := map[string]any{"api_connection_id": "api-" + strings.Repeat("1", 32), "method": "POST", "target": "/search?query=" + strings.Repeat("x", 8000), "headers": map[string][]string{"X-Custom": {strings.Repeat("<", 16<<10)}}, "body": make([]byte, 512<<10)}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	envelope := RelayEnvelope{Type: "api.request", RequestID: "request", SandboxID: "sandbox", Incarnation: "runtime", Generation: "generation", Request: encoded}
	var frame bytes.Buffer
	if err = runtimewire.WriteFrame(&frame, envelope); err != nil {
		t.Fatal("body/header budget no longer fits frame", err)
	}
	if 2*frame.Len() > 2<<20 {
		t.Fatal("two active request frames exceed logical queue budget")
	}
	dto := EnvironmentContext{Version: 1, Revision: 1}
	for i := range 8 {
		dto.APIConnections = append(dto.APIConnections, ContextAPIConnection{ID: fmt.Sprintf("api-%032x", i), Name: strings.Repeat("n", 80), BaseURL: "https://api.example/" + strings.Repeat("x", 2000), Documentation: bytes.Repeat([]byte("<"), 32<<10), Revision: 1})
	}
	frame.Reset()
	if err = runtimewire.WriteFrame(&frame, map[string]any{"type": "environment.context", "context": dto}); err != nil {
		t.Fatal("full documentation budget no longer fits projection frame", err)
	}
}
