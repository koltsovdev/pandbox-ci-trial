package conversation

import (
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// processEvents are the start records of role's generation.
func (h *harness) processEvents(role Role, generation int) []Event {
	var found []Event
	for _, e := range h.eventsOf(EventAgentProcess) {
		if e.Role == role && e.Generation == generation {
			found = append(found, e)
		}
	}
	return found
}

// The start record keeps no process key: not in the event, not in the
// outbox that holds it while events cannot be stored, not in the pending
// record of a start not confirmed yet. It names the variable instead.
func TestStartRecordKeepsNoProcessKey(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	for _, role := range []Role{Primary, Peer} {
		previous := h.executionOf(role)
		h.executions.end(previous, 1)
		h.eventually("restarted", func() bool {
			v := h.snapshot().View(role)
			return v.ExecutionID != previous && v.ExecutionID != "" && v.State != AgentRestarting
		})
	}
	stored := h.stored()
	found := 0
	for _, role := range []Role{Primary, Peer} {
		key := stored.View(role).ProcessKey
		if len(key) != 2*processKeyBytes {
			t.Fatalf("%s key %q", role, key)
		}
		for _, event := range stored.Outbox {
			if event.Type != EventAgentProcess {
				continue
			}
			raw, err := bson.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), key) {
				t.Fatalf("start record holds a process key: %s", raw)
			}
			if event.Role == role && event.Generation == stored.View(role).Generation {
				found++
				if !strings.Contains(string(raw), "PANDBOX_PEER_KEY") {
					t.Fatalf("start record does not name the key variable: %s", raw)
				}
			}
		}
		// A pending record of the same generation, before confirmation.
		a := stored.View(role)
		pending, err := bson.Marshal(pendingStart(&a, stored.Participant(role.Other()), "probe", false, processTools{}))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(pending), key) || !strings.Contains(string(pending), "PANDBOX_PEER_KEY") {
			t.Fatalf("pending start record: %s", pending)
		}
		if len(pending) > startRecordLimit {
			t.Fatalf("pending start record %d bytes, bound %d", len(pending), startRecordLimit)
		}
	}
	if found != 2 {
		t.Fatalf("%d start records of the new generations in the outbox, want 2", found)
	}
}

// A start is recorded once the runtime confirms it ran: not while its
// execution waits for dispatch, then once, also across Manager restarts,
// whether the confirmation came before the restart or after it.
func TestStartIsRecordedOnceTheRuntimeConfirmsIt(t *testing.T) {
	for _, admitBeforeRestart := range []bool{true, false} {
		name := "admitted after the restart"
		if admitBeforeRestart {
			name = "admitted before the restart"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, "claude", "codex")
			if n := len(h.processEvents(Primary, 1)); n != 1 {
				t.Fatalf("%d start records of the first generation", n)
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = true })
			h.executions.end(h.executionOf(Primary), 1)
			h.eventually("awaiting acceptance", func() bool {
				stored := h.storedParticipant(Primary)
				return stored.Wait != nil && stored.ExecutionID != "" && stored.Generation == 2
			})
			pending := h.storedParticipant(Primary)
			if pending.PendingStart == nil || pending.PendingStart.Generation != 2 || len(h.processEvents(Primary, 2)) != 0 {
				t.Fatalf("before confirmation: pending %+v, %d records", pending.PendingStart, len(h.processEvents(Primary, 2)))
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.dispatchLost = false })
			if admitBeforeRestart {
				h.executions.admit(pending.ExecutionID)
			}
			h.restart()
			if !admitBeforeRestart {
				// The new Manager recovers first, while the execution is
				// still dispatching (a runner command runs only after
				// recovery); the runtime then admits it, and housekeeping,
				// the path that looks again, observes the acceptance.
				h.onRunner(func(*runner) {})
				if n := len(h.processEvents(Primary, 2)); n != 0 {
					t.Fatalf("%d start records while the execution was still dispatching", n)
				}
				h.executions.admit(pending.ExecutionID)
				h.housekeep(1)
			}
			h.eventually("start recorded", func() bool { return len(h.processEvents(Primary, 2)) == 1 })
			h.restart()
			h.housekeep(2)
			records := h.processEvents(Primary, 2)
			if len(records) != 1 || records[0].ExecutionID != pending.ExecutionID {
				t.Fatalf("start records = %+v", records)
			}
			stored := h.storedParticipant(Primary)
			if stored.PendingStart != nil {
				t.Fatalf("after the record: pending %+v", stored.PendingStart)
			}
			if wire := records[0].Wire(); len(wire.Data) != 1 || wire.Data["reason"] == nil {
				t.Fatalf("short view = %+v", wire.Data)
			}
		})
	}
}
