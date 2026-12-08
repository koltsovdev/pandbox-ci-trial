package conversation

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/execution"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestClaudeOutputFitsWithoutAReserveForCodexAuthors(t *testing.T) {
	h := newSoloHarness(t, "claude")
	const text = "Claude output at its previous bound"
	row := fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`+"\n", text)
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		// Enough for this text under the previous bound, with less than
		// one Codex author object left in the remaining estimate.
		const eventEnvelope = 2 << 10
		r.service.documentLimit = r.candidateSize() + r.service.stopReserve + 2*startRecordLimit +
			eventEnvelope + stringElement("text", text) + fixedStateGrowth + 64
		r.output(Primary, a.Generation, a.ExecutionID, execution.Event{Sequence: a.Cursor + 1, Stream: "stdout", Data: base64Encode([]byte(row))}, nil)
	})
	if events := h.eventsOf(EventAgentText); len(events) != 1 || events[0].Data["text"] != text {
		t.Fatalf("the Claude row should still fit: %s", h.describeEvents())
	}
	if gaps := h.eventsOf(EventAgentOutputGap); len(gaps) != 0 {
		t.Fatalf("retained output was reported as a gap: %+v", gaps)
	}
}

// The row bound starts from the document the next save would write, not
// from the last stored one: after failed saves a new chunk counts what the
// earlier chunks applied, refuses what no longer fits, and a stop is still
// saved while no event can be stored.
func TestRowBoundCountsWhatFailedSavesLeft(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	h.onRunner(func(r *runner) {
		r.service.documentLimit = r.candidateSize() + r.service.stopReserve + 2*startRecordLimit + 70_000
	})
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failEvent = func(Event) bool { return true }
		m.failReplace = func(Conversation) bool { return true }
	})
	row := func(n int) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d %s"}]}}`+"\n", n, strings.Repeat("x", 20_000))
	}
	cursor := func() (seq uint64) {
		h.onRunner(func(r *runner) { seq = r.conv.Participant(Primary).Cursor })
		return seq
	}
	counts := func() (texts, gaps int) {
		h.onRunner(func(r *runner) {
			for _, event := range r.unsent {
				switch event.Type {
				case EventAgentText:
					texts++
				case EventAgentOutputGap:
					gaps++
				}
			}
		})
		return texts, gaps
	}
	// Two rows fit the bound; their saves fail.
	h.executions.push(primaryID, "stdout", row(1)+row(2))
	h.eventually("first chunk applied", func() bool { return cursor() > 0 })
	if texts, gaps := counts(); texts != 2 || gaps != 0 {
		t.Fatalf("first chunk: %d texts, %d gaps", texts, gaps)
	}
	first := cursor()
	// The next chunk starts from the unsaved document: one more row fits.
	h.executions.push(primaryID, "stdout", row(3)+row(4))
	h.eventually("second chunk applied", func() bool { return cursor() > first })
	if texts, gaps := counts(); texts != 3 || gaps != 1 {
		t.Fatalf("second chunk: %d texts, %d gaps, want 3 and 1", texts, gaps)
	}
	// The state can be saved again, events still cannot: the stop is saved
	// within the document bound.
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stop saved", func() bool { return h.stored().StopStatus == StatusStopped })
	limit := 0
	h.onRunner(func(r *runner) { limit = r.service.documentLimit })
	if raw, err := bson.Marshal(h.stored()); err != nil || len(raw) > limit {
		t.Fatalf("stored document %d bytes (bound %d), %v", len(raw), limit, err)
	}
}

// A finished stdout line beyond the source bound is not parsed: it leaves a
// visible gap.
func TestFinishedLineBeyondTheSourceBoundIsAGap(t *testing.T) {
	if lineLimit != 10<<20 {
		t.Fatalf("line bound %d", lineLimit)
	}
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	long := `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", lineLimit) + `"}]}}`
	h.executions.push(primaryID, "stdout", long+"\n"+`{"type":"assistant","message":{"content":[{"type":"text","text":"after"}]}}`+"\n")
	h.eventually("after applied", func() bool {
		for _, e := range h.eventsOf(EventAgentText) {
			if e.Data["text"] == "after" {
				return true
			}
		}
		return false
	})
	gaps := h.eventsOf(EventAgentOutputGap)
	if len(gaps) != 1 || gaps[0].Data["reason"] != "line_too_long" {
		t.Fatalf("gaps = %+v", gaps)
	}
	for _, e := range h.eventsOf(EventAgentText) {
		if len(e.Data["text"].(string)) > 1000 {
			t.Fatal("the long line was parsed")
		}
	}
}

// An event that cannot be encoded is not free: it counts as a whole
// document.
func TestUnencodableEventCountsAsAWholeDocument(t *testing.T) {
	if got := eventSize(Event{Type: EventAgentText, Data: map[string]any{"text": make(chan int)}}); got != documentLimit {
		t.Fatalf("size = %d, want %d", got, documentLimit)
	}
	if got := eventSize(Event{Type: EventAgentText, Data: map[string]any{"text": "x"}}); got <= 0 || got >= documentLimit {
		t.Fatalf("size of an encodable event = %d", got)
	}
}
