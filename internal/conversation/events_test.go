package conversation

import (
	"context"
	"errors"
	"testing"
	"time"
)

// requireDenseEvents checks that the stored events are 1..EventSeq without a
// gap and that the stored pair claims no event that is missing. A live runner
// first retries its pending writes; the store is read while it waits.
func (h *harness) requireDenseEvents() []Event {
	h.t.Helper()
	var events []Event
	var stored Conversation
	read := func() {
		events = h.eventsNow()
		stored, _ = h.repo.ConversationByID(context.Background(), h.pair.ID)
	}
	if r := h.runner(); r == nil || r.call(context.Background(), func() error { r.housekeeping(); read(); return nil }) != nil {
		read()
	}
	for index, event := range events {
		if event.Seq != uint64(index+1) {
			h.t.Fatalf("event %d has seq %d; events:\n%s", index+1, event.Seq, h.describeEvents())
		}
	}
	// Events the stored state counts but the store lacks are in its outbox,
	// in order; an outbox event already stored is that same event.
	last := uint64(len(events))
	for _, event := range stored.Outbox {
		switch {
		case event.Seq >= 1 && event.Seq <= uint64(len(events)):
			if !sameEvent(events[event.Seq-1], event) {
				h.t.Fatalf("outbox event %d differs from the stored one:\n%+v\n%+v", event.Seq, event, events[event.Seq-1])
			}
		case event.Seq == last+1:
			last++
		default:
			h.t.Fatalf("outbox event %d does not follow seq %d", event.Seq, last)
		}
	}
	if stored.EventSeq != last {
		h.t.Fatalf("stored event_seq %d, stored events %d, outbox through %d:\n%s", stored.EventSeq, len(events), last, h.describeEvents())
	}
	return events
}

func TestFailedEventInsertIsRetriedBeforeTheStateMovesOn(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault func(m *memoryRepository)
	}{
		{"not stored", func(m *memoryRepository) {
			failed := false
			m.failEvent = func(e Event) bool {
				if e.Type == EventUserInput && !failed {
					failed = true
					return true
				}
				return false
			}
		}},
		{"stored, acknowledgement lost", func(m *memoryRepository) { m.lostEventAcks = 1 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "claude", "codex")
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { c.fault(m) })
			sent, err := h.send(freshKey(), Primary, "hello")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			// The failed insert is retried by housekeeping: run it now rather
			// than wait for the automatic tick, whose period (5 s) equals the
			// wait below.
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.requireDenseEvents()
			if inputs := h.eventsOf(EventUserInput); len(inputs) != 1 || inputs[0].Data["message_id"] != id {
				t.Fatalf("user.input events:\n%s", h.describeEvents())
			}
		})
	}
}

// The state is stored before its events. A stopped status whose
// event the store refused is stored with that event in its outbox; the
// runner stays until the event is stored, and nothing past the stored
// events is published meanwhile.
func TestTerminalEventIsStoredBeforeTheRunnerEnds(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failEvent = func(e Event) bool {
			return e.Type == EventConversationStatus && e.Data["status"] == string(StatusStopped)
		}
	})
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	stored := h.stored()
	if h.runner() == nil || len(stored.Outbox) != 1 || stored.Outbox[0].Data["status"] != string(StatusStopped) {
		t.Fatalf("stored status %s with outbox %+v, runner %v: the stopped state is stored with its unstored event", stored.Status, stored.Outbox, h.runner() != nil)
	}
	if got := h.snapshot(); got.EventSeq != stored.EventSeq {
		t.Fatalf("snapshot event_seq %d, stored %d", got.EventSeq, stored.EventSeq)
	}
	h.requireDenseEvents()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("stored and released", func() bool {
		stored := h.stored()
		return stored.Status == StatusStopped && len(stored.Outbox) == 0 && h.runner() == nil
	})
	events := h.requireDenseEvents()
	if last := events[len(events)-1]; last.Type != EventConversationStatus || last.Data["status"] != string(StatusStopped) {
		t.Fatalf("last event = %+v", last)
	}
}

// After a restart the stored outbox of an ended conversation is what is
// left to do: recovery stores its events and the conversation stays ended.
func TestRecoveryStoresTheOutboxOfAnEndedConversation(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failEvent = func(e Event) bool {
			return e.Type == EventConversationStatus && e.Data["status"] == string(StatusStopped)
		}
	})
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.restart()
	h.eventually("outbox stored", func() bool { return len(h.stored().Outbox) == 0 && h.runner() == nil })
	events := h.requireDenseEvents()
	if last := events[len(events)-1]; last.Type != EventConversationStatus || last.Data["status"] != string(StatusStopped) || h.stored().Status != StatusStopped {
		t.Fatalf("after recovery:\n%s", h.describeEvents())
	}
}

// A state write that failed stored none of its events: after a restart the
// conversation continues from the stored state, with dense sequences.
func TestFailedStateWriteStoresNoEvent(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	before := len(h.events())
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	// Its outcome is unknown to the caller: it is not answered as accepted.
	if _, err := h.send(freshKey(), Peer, "lost"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("input whose state write failed = %v, want ErrUnconfirmed", err)
	}
	if got := len(h.events()); got != before {
		t.Fatalf("%d events stored while the state write failed, want %d:\n%s", got, before, h.describeEvents())
	}
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	if _, err := h.send(freshKey(), Peer, "after"); err != nil {
		t.Fatal(err)
	}
	h.eventually("input stored", func() bool { return len(h.eventsOf(EventUserInput)) == 1 })
	h.requireDenseEvents()
	if inputs := h.eventsOf(EventUserInput); inputs[0].Data["text"] != "after" {
		t.Fatalf("user.input events:\n%s", h.describeEvents())
	}
}

// A document of an earlier release stored its events before its state, so
// events may follow its EventSeq: the first save of the adopted runner
// numbers its events after them.
func TestRecoveryNumbersEventsAfterThoseAPreviousManagerStored(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.service.Close()
	h.repo.mu.Lock()
	legacy := h.repo.pairs[h.pair.ID].Clone()
	legacy.EventsOrder, legacy.Outbox = "", nil
	h.repo.pairs[h.pair.ID] = legacy
	h.repo.events[legacy.ID] = append(h.repo.events[legacy.ID], Event{ConversationID: legacy.ID, Seq: legacy.EventSeq + 1, Type: EventUserInput,
		Role: Peer, At: time.Now().UTC(), Data: map[string]any{"message_id": "stored-before-state", "to": string(Peer), "text": "before"}})
	h.repo.mu.Unlock()
	h.restart()
	if _, err := h.send(freshKey(), Peer, "after"); err != nil {
		t.Fatal(err)
	}
	h.eventually("both inputs stored", func() bool { return len(h.eventsOf(EventUserInput)) == 2 })
	h.requireDenseEvents()
	if inputs := h.eventsOf(EventUserInput); inputs[0].Data["text"] != "before" || inputs[1].Data["text"] != "after" {
		t.Fatalf("user.input events:\n%s", h.describeEvents())
	}
	if h.stored().EventsOrder != eventsStateFirst {
		t.Fatal("the adopted document must be written state first")
	}
}

func TestRecoveryPublishesReservedFileExportAfterLostInsertAck(t *testing.T) {
	h := newSoloHarness(t, "claude")
	if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("ended room", func() bool { return h.stored().Status.Terminal() && len(h.stored().Outbox) == 0 })
	h.service.Close()
	ref := FileExportRef{Provider: "mattermost", LinkGeneration: "link", SessionID: "sandbox", RelativePath: "report", SHA256: "digest"}
	h.repo.mu.Lock()
	stored := h.repo.pairs[h.pair.ID]
	stored.EventSeq++
	stored.Outbox = []Event{{ConversationID: stored.ID, Seq: stored.EventSeq, Type: EventAgentFileExport, At: time.Now().UTC(), FileExport: &ref}}
	h.repo.pairs[stored.ID] = stored
	h.repo.lostEventAcks = 1
	h.repo.mu.Unlock()
	h.restart()
	h.eventually("recovered export published", func() bool {
		return len(h.eventsOf(EventAgentFileExport)) == 1 && len(h.stored().Outbox) == 0
	})
	event := h.eventsOf(EventAgentFileExport)[0]
	if event.Seq != stored.EventSeq || event.FileExport == nil || *event.FileExport != ref {
		t.Fatalf("recovered file export = %+v", event)
	}
}

func TestWatchEventsNotifiesObserverWithoutReadingHistory(t *testing.T) {
	h := newSoloHarness(t, "claude")
	ctx := t.Context()
	if wake, err := h.service.WatchEvents(ctx, "different-owner", h.pair.ID); wake != nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("another owner subscribed: wake=%v, error=%v", wake, err)
	}
	abandoned, err := h.service.WatchEvents(ctx, "owner", h.pair.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.service.ReleaseWaiter(h.pair.ID, abandoned)
	wake, err := h.service.WatchEvents(ctx, "owner", h.pair.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer h.service.ReleaseWaiter(h.pair.ID, wake)
	if _, err := h.service.Get(ctx, "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.send(freshKey(), Primary, "wake observers"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("publication did not wake the observer")
	}
	select {
	case <-abandoned:
		t.Fatal("released observer was still registered")
	default:
	}
}
