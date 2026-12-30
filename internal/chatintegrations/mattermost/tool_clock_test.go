package mattermost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestMattermostToolTickCadence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		attempts := make(chan time.Duration, 4)
		go runToolTicks(ctx, func() { attempts <- time.Since(start) })
		synctest.Wait()
		time.Sleep(999 * time.Millisecond)
		synctest.Wait()
		if len(attempts) != 0 {
			t.Fatal("short tool ticked")
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		if len(attempts) != 1 || <-attempts != time.Second {
			t.Fatal("first tick did not come after one second")
		}
		time.Sleep(4999 * time.Millisecond)
		synctest.Wait()
		if len(attempts) != 0 {
			t.Fatal("a second tick came early")
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		if len(attempts) != 1 || <-attempts != 6*time.Second {
			t.Fatal("next tick did not wait five seconds")
		}
		cancel()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(attempts) != 0 {
			t.Fatal("the stopped clock kept ticking")
		}
	})
}

func TestMattermostToolClockCompletesAfterAnInFlightTick(t *testing.T) {
	tickRequested := make(chan struct{}, 1)
	terminalRequested := make(chan struct{}, 1)
	finishTick := make(chan struct{})
	writes := make(chan toolFixtureWrite, 6)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		var p post
		if json.NewDecoder(req.Body).Decode(&p) != nil {
			out.WriteHeader(http.StatusBadRequest)
			return
		}
		p.ID = p.PendingPostID
		if req.Method == http.MethodPut {
			if !strings.Contains(patchToolFooter(p), "in progress") {
				terminalRequested <- struct{}{}
			} else {
				tickRequested <- struct{}{}
				select {
				case <-finishTick:
				case <-req.Context().Done():
					return
				}
			}
		}
		writes <- toolFixtureWrite{post: p, method: req.Method, path: req.URL.Path}
		_ = json.NewEncoder(out).Encode(p)
	}))
	t.Cleanup(server.Close)
	w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
	sender := testEventSender(w, "channel")
	sender.toolClockCtx = t.Context()
	sender.recovery = &outputRecovery{}
	sender.placement.SetAnchor(conversation.Primary, "primary-anchor")
	current := noticePair()
	current.Status = conversation.StatusActive
	started := time.Now()
	event := conversation.Event{Seq: 2, Type: conversation.EventAgentTool, Role: conversation.Primary, Generation: 1, ExecutionID: "exec", TurnID: "turn",
		Data: map[string]any{"phase": "started", "tool_id": "tool", "name": "Read", "started_at": bson.NewDateTimeFromTime(started)}}
	if result := sender.SendEvent(t.Context(), current, event); result.Outcome != delivery.Delivered {
		t.Fatal(result)
	}
	original := inboundReceive(t, writes)
	tool := sender.toolPosts[sender.toolPostKeys(conversation.Primary)[0]]
	sender.recovery.blocked.Store(&blockedOutput{seq: event.Seq + 1})
	sender.paintToolClock(tool, started.Add(120*time.Second))
	if len(tickRequested) != 0 {
		t.Fatal("clock sent a decoration while output was blocked")
	}
	sender.recovery.blocked.Store(nil)
	tickDone := make(chan struct{}, 1)
	go func() {
		sender.paintToolClock(tool, started.Add(125*time.Second))
		tickDone <- struct{}{}
	}()
	_ = inboundReceive(t, tickRequested)
	completed := event
	completed.Seq++
	completed.Data = map[string]any{"phase": "completed", "tool_id": "tool", "duration_ms": 1200}
	finish := make(chan delivery.Result, 1)
	go func() { finish <- sender.SendEvent(t.Context(), current, completed) }()
	deadline := time.After(time.Second)
	for tool.clock.ticking.Load() {
		select {
		case <-deadline:
			t.Fatal("completion did not stop future ticks before waiting for the card")
		case <-time.After(time.Millisecond):
		}
	}
	select {
	case <-terminalRequested:
		t.Fatal("completion overtook the in-flight tick")
	case <-time.After(50 * time.Millisecond):
	}
	close(finishTick)
	_ = inboundReceive(t, tickDone)
	if result := inboundReceive(t, finish); result.Outcome != delivery.Delivered {
		t.Fatal(result)
	}
	checkToolCardUpdate(t, inboundReceive(t, writes), original, cardInfo, "in progress · 2:05")
	checkToolCardUpdate(t, inboundReceive(t, writes), original, cardSuccess, "1.2s")
	sender.paintToolClock(tool, started.Add(130*time.Second))
	sender.toolClocks.Wait()
	if len(writes) != 0 {
		t.Fatal("clock overwrote the completed card")
	}
}

func TestMattermostToolSnapshotStopsTicksAndKeepsCompletion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
	}{
		{name: "finished before replay"},
		{name: "finished during delivery", active: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := make(chan toolFixtureWrite, 4)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
				var p post
				if json.NewDecoder(req.Body).Decode(&p) != nil {
					out.WriteHeader(http.StatusBadRequest)
					return
				}
				p.ID = p.PendingPostID
				writes <- toolFixtureWrite{post: p, method: req.Method, path: req.URL.Path}
				_ = json.NewEncoder(out).Encode(p)
			}))
			t.Cleanup(server.Close)
			w := &worker{ctx: t.Context(), client: newClient(server.URL, "bot"), service: New(Dependencies{})}
			sender := testEventSender(w, "channel")
			clockCtx, stopClocks := context.WithCancel(t.Context())
			sender.toolClockCtx = clockCtx
			defer func() {
				stopClocks()
				sender.toolClocks.Wait()
			}()
			sender.placement.SetAnchor(conversation.Primary, "primary-anchor")
			current := noticePair()
			current.Status = conversation.StatusActive
			current.EventSeq = 2
			primary := &current.Participants[0]
			primary.Generation = 1
			primary.ExecutionID = "exec"
			if tc.active {
				primary.ActiveTools = []conversation.ActiveTool{{ID: "tool", TurnID: "turn"}}
			}
			event := conversation.Event{
				Seq: 1, Type: conversation.EventAgentTool, Role: conversation.Primary,
				Generation: 1, ExecutionID: "exec", TurnID: "turn",
				Data: map[string]any{"phase": "started", "tool_id": "tool", "name": "Read"},
			}
			if result := sender.SendEvent(t.Context(), current, event); result.Outcome != delivery.Delivered {
				t.Fatal(result)
			}
			original := inboundReceive(t, writes)
			if original.method != http.MethodPost || original.ID == "" || patchToolFooter(original.post) != "in progress" {
				t.Fatalf("wrong start card: %+v", original)
			}
			keys := sender.toolPostKeys(conversation.Primary)
			if len(keys) != 1 {
				t.Fatalf("expected one tool binding, got %d", len(keys))
			}
			tool := sender.toolPosts[keys[0]]
			if ticking := tool.clock.ticking.Load(); ticking != tc.active {
				t.Fatalf("clock running = %t, active in snapshot = %t", ticking, tc.active)
			}
			if tc.active {
				primary.ActiveTools = nil
				current.EventSeq++
				snapshotUpdate := conversation.Event{Seq: 2, Type: conversation.EventAgentContext}
				if result := sender.SendEvent(t.Context(), current, snapshotUpdate); result.Outcome != delivery.Ignored {
					t.Fatal(result)
				}
				if tool.clock.ticking.Load() || sender.toolPosts[keys[0]] != tool {
					t.Fatal("the newer snapshot did not stop the clock and retain the original binding")
				}
			}
			event.Seq = 3
			event.Data = map[string]any{"phase": "completed", "tool_id": "tool"}
			if result := sender.SendEvent(t.Context(), current, event); result.Outcome != delivery.Delivered {
				t.Fatal(result)
			}
			checkToolCardUpdate(t, inboundReceive(t, writes), original, cardSuccess, "duration unknown")
			if len(writes) != 0 || len(sender.toolPosts) != 0 {
				t.Fatal("completion wrote again or retained the finished binding")
			}
		})
	}
}

func patchToolFooter(p post) string {
	if attachments, ok := p.Props["attachments"].([]any); ok && len(attachments) == 1 {
		if card, ok := attachments[0].(map[string]any); ok {
			footer, _ := card["footer"].(string)
			return footer
		}
	}
	return ""
}
