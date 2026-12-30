package conversation

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// An event the history limit removed is never stored again: a saved outbox
// that still lists it after a restart (its trim was not written) drops it,
// and later events keep their own sequences above the floor.
func TestEvictedEventIsNotPublishedAgainAfterARestart(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	id := h.executionOf(Primary)
	// Writes that trim the outbox fail: the stored state keeps listing the
	// events after they were stored.
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool { return len(p.Outbox) == 0 }
	})
	h.executions.push(id, "stdout", `{"type":"assistant","message":{"content":[{"type":"text","text":"evicted soon"}]}}`+"\n")
	var removed uint64
	h.eventually("stored, still in the saved outbox", func() bool {
		for _, e := range h.eventsOf(EventAgentText) {
			if e.Data["text"] == "evicted soon" {
				for _, listed := range h.stored().Outbox {
					if listed.Seq == e.Seq {
						removed = e.Seq
						return true
					}
				}
			}
		}
		return false
	})
	h.restartAfter(func() {
		h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
		h.repo.evict(h.pair.ID, removed)
	})
	h.tick(housekeepingPeriod) // the saved outbox is published again
	h.tick(housekeepingPeriod) // and trimmed
	// Events stored after the ticks (the participants attaching again after
	// the restart) wait in the outbox for the next housekeeping: run it
	// while waiting rather than rely on the automatic tick, whose period
	// equals the wait.
	h.eventually("outbox trimmed", func() bool {
		h.onRunner(func(r *runner) { r.housekeeping() })
		return len(h.stored().Outbox) == 0
	})
	h.repo.mu.Lock()
	for _, e := range h.repo.events[h.pair.ID] { // what is stored, not what a read serves
		if e.Seq <= removed {
			h.repo.mu.Unlock()
			t.Fatalf("event %d below the floor stored again: %+v", e.Seq, e)
		}
	}
	h.repo.mu.Unlock()
	h.executions.push(h.executionOf(Primary), "stdout", `{"type":"assistant","message":{"content":[{"type":"text","text":"after"}]}}`+"\n")
	h.eventually("a later event", func() bool {
		for _, e := range h.eventsOf(EventAgentText) {
			if e.Data["text"] == "after" {
				if e.Seq <= removed {
					t.Fatalf("a later event reused sequence %d", e.Seq)
				}
				return true
			}
		}
		return false
	})
}

// After the history limit removed a settled conversation's message set, a
// read of it has a final answer: no message, no operation, and a repeated
// key is a send to an ended conversation; also when the removal began
// between the read of the state and the read of a payload.
func TestRemovedMessageSetHasAFinalAnswer(t *testing.T) {
	h := newSoloHarness(t, "claude")
	// Before any turn: a noop cancel (a Claude turn is not canceled alone).
	o, err := h.cancel("cancel-1", Primary, "")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := h.send("send-1", Primary, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("settled", func() bool { return h.stored().Settled() && h.runner() == nil })
	if _, err := h.service.Message(context.Background(), "owner", h.pair.ID, sent.ID); err != nil {
		t.Fatalf("before the removal: %v", err)
	}
	// The removal begins after the state is read: the payload is gone.
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.onPayloadRead = func(id string) {
			m.onPayloadRead = nil
			m.removeMessagesLocked(id)
		}
	})
	if _, err := h.service.Message(context.Background(), "owner", h.pair.ID, sent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read during the removal = %v, want ErrNotFound", err)
	}
	if _, err := h.service.Message(context.Background(), "owner", h.pair.ID, sent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read after the removal = %v, want ErrNotFound", err)
	}
	if _, err := h.send("send-1", Primary, "hello"); !errors.Is(err, ErrStopped) {
		t.Fatalf("repeated send key = %v, want ErrStopped", err)
	}
	if _, err := h.cancel("cancel-1", Primary, ""); !errors.Is(err, ErrStopped) {
		t.Fatalf("repeated cancel key %s = %v, want ErrStopped", o.ID, err)
	}
}

// keeperRequests counts the retention passes the service asks for.
type keeperRequests struct {
	mu              sync.Mutex
	stored, settled int
}

func (k *keeperRequests) RequestRetention(settled bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if settled {
		k.settled++
	} else {
		k.stored++
	}
}

func (k *keeperRequests) counts() (stored, settled int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.stored, k.settled
}

// The keeper is asked for a pass once events are stored, and once a
// conversation settles (its message set may go).
func TestHistoryKeeperIsAskedAfterStoredEventsAndASettledConversation(t *testing.T) {
	keeper := &keeperRequests{}
	h := newBareHarness(t)
	h.service.SetHistoryKeeper(keeper)
	p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	h.eventually("events stored", func() bool { stored, _ := keeper.counts(); return stored > 0 && len(h.events()) > 0 })
	if _, settled := keeper.counts(); settled != 0 {
		t.Fatalf("an open conversation asked for a settled pass")
	}
	if _, err := h.service.Stop(context.Background(), "owner", p.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("settled pass asked", func() bool { _, settled := keeper.counts(); return settled == 1 })
}
