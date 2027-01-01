package conversation

import (
	"testing"
)

// MobileFeedToolForTest exposes a real, still attached runner to the
// external test package, which can import the feed without a cycle.
func MobileFeedToolForTest(t *testing.T) (*Service, Event) {
	t.Helper()
	h := newSoloHarness(t, "codex")
	h.executions.push(h.executionOf(Primary), "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-x","item":{"id":"c7","type":"commandExecution","command":"git diff","status":"inProgress"}}}`+"\n")
	h.eventually("open tool", func() bool { return len(h.snapshot().Snapshot().Participants[0].ActiveTools) == 1 })
	events := h.eventsOf(EventAgentTool)
	if len(events) != 1 {
		t.Fatalf("got %d tool events", len(events))
	}
	return h.service, events[0]
}

func TestMobileFeedState(t *testing.T) {
	s, e := MobileFeedToolForTest(t)
	read := func() *Conversation { return s.MobileFeedState(t.Context(), "owner", e.ConversationID) }
	if s.MobileFeedState(t.Context(), "other", e.ConversationID) != nil {
		t.Fatal("foreign owner")
	}
	check := func() *Participant {
		t.Helper()
		state := read()
		if state == nil || len(state.Participants) != 1 || state.EventSeq != e.Seq {
			t.Fatalf("missing current reader at %d", e.Seq)
		}
		a := state.Participant(Primary)
		if a == nil || a.Stream == nil || a.Stream.State != StreamAttached || a.Generation != e.Generation || a.ExecutionID != e.ExecutionID || len(a.ActiveTools) != 1 || a.ActiveTools[0].ID != "c7" || a.ActiveTools[0].TurnID != e.TurnID {
			t.Fatalf("unexpected reader: %+v", a)
		}
		return a
	}
	a := check()
	a.Stream.State = StreamReconnecting
	a.ActiveTools[0].ID = "changed"
	check()

	// Run one command on a private copy of the harness state. In the
	// normal loop fencing immediately removes the runner from the service.
	saved, err := s.Get(t.Context(), "owner", e.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		change      func(*runner)
		unavailable bool
	}{
		{"generation", func(r *runner) { r.live[0].generation++ }, false},
		{"execution", func(r *runner) { r.conv.Participant(Primary).ExecutionID = "later" }, false},
		{"ended", func(r *runner) { r.conv.Participant(Primary).ProcessEnded = true }, false},
		{"fenced", func(r *runner) { r.fenced = true }, true},
		{"closing", func(r *runner) { r.conv.StopStatus = StatusStopped }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &Service{ctx: t.Context(), runners: map[string]*runner{}}
			r := newRunner(service, saved.Clone())
			defer r.cancel()
			r.live[0] = newLiveAgent(e.Generation)
			service.runners[saved.ID] = r
			tc.change(r)
			go func() {
				select {
				case fn := <-r.commands:
					fn()
				case <-r.ctx.Done():
				}
			}()
			got := service.MobileFeedState(t.Context(), "owner", saved.ID)
			if tc.unavailable {
				if got != nil {
					t.Fatal("runner still visible")
				}
			} else if got == nil || got.EventSeq != saved.EventSeq || len(got.Participants) != 0 {
				t.Fatal("stale reader or missing state")
			}
		})
	}
}
