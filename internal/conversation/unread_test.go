package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func (m *memoryRepository) ReadThrough(_ context.Context, id string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reads[id], nil
}

func (m *memoryRepository) AdvanceRead(_ context.Context, _, id string, through uint64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readWrites++
	moved := through > m.reads[id]
	m.reads[id] = max(m.reads[id], through)
	if m.failReads > 0 {
		m.failReads--
		return false, errors.New("acknowledgement lost")
	}
	return moved, nil
}

func TestOnlyMessagesOfThePrimaryCountAsUnread(t *testing.T) {
	text := func(role Role, value any) Event {
		return Event{Type: EventAgentText, Role: role, Data: map[string]any{"text": value}}
	}
	for name, tc := range map[string]struct {
		event Event
		want  bool
	}{
		"text":             {text(Primary, "done"), true},
		"file":             {Event{Type: EventAgentFileExport, Role: Primary}, true},
		"text of the peer": {text(Peer, "done"), false},
		"file of the peer": {Event{Type: EventAgentFileExport, Role: Peer}, false},
		"spaces":           {text(Primary, " \n\t\u00a0\u2003\u3000"), false},
		"no text":          {Event{Type: EventAgentText, Role: Primary}, false},
		"tool":             {Event{Type: EventAgentTool, Role: Primary, Data: map[string]any{"text": "ls"}}, false},
		"user input":       {Event{Type: EventUserInput, Role: Primary, Data: map[string]any{"text": "go on"}}, false},
	} {
		if got := tc.event.CountsAsUnread(); got != tc.want {
			t.Errorf("%s counts = %t, want %t", name, got, tc.want)
		}
	}
}

// publishing gives a settled conversation whose runner publishes events the
// test makes, and counts the list signals.
func publishing(t *testing.T) (*harness, *atomic.Int64) {
	h := newHarness(t, "claude", "codex")
	signals := new(atomic.Int64)
	h.onRunner(func(r *runner) {
		r.housekeeping()
		h.service.SetConversationActivityNotifier(func(owner, sandbox string) {
			if owner != h.pair.OwnerID || sandbox != h.pair.SessionID {
				t.Errorf("signal for %s/%s", owner, sandbox)
			}
			signals.Add(1)
		})
	})
	return h, signals
}

// batchOf appends events of the primary to the runner's outbox.
func (r *runner) batchOf(events ...Event) {
	for _, event := range events {
		r.conv.EventSeq++
		event.ConversationID, event.Seq, event.At = r.conv.ID, r.conv.EventSeq, time.Now().UTC()
		event.Role = Primary
		r.unsent = append(r.unsent, event)
		r.sizeOutbox(eventSize(event))
	}
}

func primaryText(text string) Event {
	return Event{Type: EventAgentText, Data: map[string]any{"text": text}}
}

func TestAPublishedBatchSignalsTheListOnce(t *testing.T) {
	h, signals := publishing(t)
	expect := func(what string, want int64) {
		t.Helper()
		if got := signals.Swap(0); got != want {
			t.Fatalf("%s: %d list signals, want %d", what, got, want)
		}
	}
	h.onRunner(func(r *runner) {
		r.batchOf(primaryText("one"), Event{Type: EventAgentTool}, primaryText("two"), Event{Type: EventAgentFileExport})
		r.publish()
		expect("two texts and a file", 1)
		r.batchOf(Event{Type: EventAgentTool}, primaryText("  \n"))
		r.publish()
		expect("nothing that counts", 0)

		// The first text is stored, the second waits for the next try.
		h.repo.mu.Lock()
		h.repo.failEvent = func(e Event) bool { return e.Data["text"] == "late" }
		h.repo.mu.Unlock()
		r.batchOf(primaryText("early"), primaryText("late"))
		r.publish()
		expect("a part of the batch", 1)
		r.publish()
		expect("nothing stored", 0)
		h.repo.mu.Lock()
		h.repo.failEvent = nil
		h.repo.mu.Unlock()
		r.publish()
		expect("the rest of the batch", 1)
	})
}

// Another owner's event at the second sequence fences the runner. The text
// stored before it counts, so the list is told of it; no other signal goes out.
func TestAConflictSignalsTheTextStoredBefore(t *testing.T) {
	h, signals := publishing(t)
	r := h.runner()
	var fenced bool
	_ = r.call(context.Background(), func() error {
		var lists atomic.Int64
		h.service.SetConversationChangeNotifier(func(_, _ string) { lists.Add(1) })
		r.batchOf(primaryText("ours"), primaryText("lost"))
		h.repo.mu.Lock()
		h.repo.events[h.pair.ID] = append(h.repo.events[h.pair.ID], Event{ConversationID: h.pair.ID, Seq: r.conv.EventSeq, Type: EventUserInput, Role: Peer,
			At: time.Now().UTC(), Data: map[string]any{"text": "theirs"}})
		h.repo.mu.Unlock()
		r.publish()
		fenced = r.fenced
		if got := lists.Load(); got != 0 {
			t.Errorf("%d conversation list signals from a conflict", got)
		}
		return nil
	})
	if !fenced || signals.Load() != 1 {
		t.Fatalf("fenced = %t, list signals = %d, want 1", fenced, signals.Load())
	}
}

// A lost acknowledgement or a replayed outbox stores nothing twice: the
// count reads stored events, one per sequence.
func TestARepeatedPublicationStoresNoSecondMessage(t *testing.T) {
	h, _ := publishing(t)
	h.onRunner(func(r *runner) {
		r.batchOf(primaryText("once"))
		replay := slices.Clone(r.unsent)
		h.repo.mu.Lock()
		h.repo.lostEventAcks = 1
		h.repo.mu.Unlock()
		r.publish()
		r.unsent = replay
		r.sizeOutbox(eventSize(replay[0]))
		r.publish()
	})
	texts := 0
	for _, event := range h.eventsNow() {
		if event.CountsAsUnread() {
			texts++
		}
	}
	if texts != 1 {
		t.Fatalf("%d stored texts, want 1", texts)
	}
}

func TestMarkReadMovesOnlyForwardThroughPublishedEvents(t *testing.T) {
	h, activity := publishing(t)
	signals := new(atomic.Int64)
	h.service.SetReadNotifier(func(owner, sandbox string) {
		if owner != h.pair.OwnerID || sandbox != h.pair.SessionID {
			t.Errorf("read signal for %s/%s", owner, sandbox)
		}
		signals.Add(1)
	})
	mark := func(owner, id string, through uint64) error {
		return h.service.MarkRead(t.Context(), owner, id, through)
	}
	end, err := h.repo.ConversationEventsEnd(t.Context(), h.pair.ID)
	if err != nil || end < 3 {
		t.Fatalf("published through %d, %v", end, err)
	}
	expect := func(what string, err, wantErr error, saved uint64, writes int, signaled int64) {
		t.Helper()
		h.repo.mu.Lock()
		defer h.repo.mu.Unlock()
		if !errors.Is(err, wantErr) || h.repo.reads[h.pair.ID] != saved || h.repo.readWrites != writes || signals.Load() != signaled {
			t.Fatalf("%s: %v, saved %d, %d writes, %d signals; want %v, %d, %d, %d", what, err, h.repo.reads[h.pair.ID], h.repo.readWrites, signals.Load(),
				wantErr, saved, writes, signaled)
		}
	}
	expect("nothing read", mark("owner", h.pair.ID, 0), nil, 0, 0, 0)
	expect("forward", mark("owner", h.pair.ID, end-1), nil, end-1, 1, 1)
	expect("the same place", mark("owner", h.pair.ID, end-1), nil, end-1, 1, 1)
	expect("back", mark("owner", h.pair.ID, 1), nil, end-1, 1, 1)
	expect("above the journal", mark("owner", h.pair.ID, end+1), ErrReadPosition, end-1, 1, 1)
	expect("above any sequence", mark("owner", h.pair.ID, math.MaxUint64), ErrReadPosition, end-1, 1, 1)
	expect("another owner", mark("other", h.pair.ID, end), ErrNotFound, end-1, 1, 1)
	expect("no conversation", mark("owner", "absent", end), ErrNotFound, end-1, 1, 1)

	// An event in the outbox has a sequence, but nobody has seen it.
	h.onRunner(func(r *runner) {
		h.repo.mu.Lock()
		h.repo.failEvent = func(Event) bool { return true }
		h.repo.mu.Unlock()
		r.batchOf(primaryText("waiting"))
		r.publish()
	})
	expect("an unpublished event", mark("owner", h.pair.ID, end+1), ErrReadPosition, end-1, 1, 1)

	// The answer of the write is lost: it may be stored, so the list rereads.
	h.repo.mu.Lock()
	h.repo.failReads = 1
	h.repo.mu.Unlock()
	if err := mark("owner", h.pair.ID, end); err == nil || errors.Is(err, ErrReadPosition) || errors.Is(err, ErrNotFound) {
		t.Fatalf("lost answer = %v", err)
	}
	expect("the repeat after a lost answer", mark("owner", h.pair.ID, end), nil, end, 2, 2)
	if got := activity.Load(); got != 0 {
		t.Fatalf("reading made %d activity signals, which wait for the tick", got)
	}
}

func TestAClosedConversationIsReadToItsEnd(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped and published", func() bool {
		stored := h.stored()
		return stored.Status.Terminal() && len(stored.Outbox) == 0 && h.runner() == nil
	})
	before, _ := json.Marshal(h.stored())
	end, err := h.repo.ConversationEventsEnd(t.Context(), h.pair.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.service.MarkRead(t.Context(), "owner", h.pair.ID, end); err != nil {
		t.Fatal(err)
	}
	if through, _ := h.repo.ReadThrough(t.Context(), h.pair.ID); through != end {
		t.Fatalf("read through %d, want %d", through, end)
	}
	// Reading leaves the conversation, its activity time included, as it was.
	if after, _ := json.Marshal(h.stored()); string(before) != string(after) {
		t.Fatalf("reading changed the conversation:\n%s\n%s", before, after)
	}
}
