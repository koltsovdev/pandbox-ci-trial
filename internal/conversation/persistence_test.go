package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// inputsWith counts the stdin writes of execution id that contain text.
func (h *harness) inputsWith(id, text string) int {
	count := 0
	for _, input := range h.executions.process(id).inputs {
		if strings.Contains(string(input), text) {
			count++
		}
	}
	return count
}

// One output chunk is applied with one save. A chunk holding the
// Codex initialize answer and a later row, whose save fails, writes nothing
// to the process and stores no cursor past it; once the save succeeds, the
// handshake goes on exactly once.
func TestChunkWhoseSaveFailedLeavesNothingOutsideTheRunner(t *testing.T) {
	h := newBareHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
	p, err := h.service.Create(context.Background(), h.createRequest("claude", "codex"))
	if err != nil {
		t.Fatal(err)
	}
	h.pair = p
	h.startParticipants()
	h.waitAgents(AgentReady, AgentStarting)
	peerID := h.executionOf(Peer)
	h.eventually("initialize sent", func() bool { return h.inputsWith(peerID, `"initialize"`) == 1 })
	stored := h.stored()
	cursor := stored.Participant(Peer).Cursor
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	h.executions.push(peerID, "stdout", `{"id":1,"result":{"userAgent":"fake"}}`+"\n"+
		`{"method":"item/completed","params":{"item":{"id":"m0","type":"agentMessage","text":"during the handshake"}}}`+"\n")
	h.eventually("chunk applied", func() bool {
		applied := false
		h.onRunner(func(r *runner) { applied = r.conv.Participant(Peer).Cursor > cursor })
		return applied
	})
	if h.inputsWith(peerID, `"initialized"`) != 0 || h.inputsWith(peerID, `"thread/start"`) != 0 {
		t.Fatalf("the handshake went on before its chunk was saved: %q", h.executions.process(peerID).inputs)
	}
	if stored := h.stored(); stored.Participant(Peer).Cursor != cursor || len(h.eventsOf(EventAgentText)) != 0 {
		t.Fatalf("stored cursor %d (was %d) and text events %v after a failed save", stored.Participant(Peer).Cursor, cursor, h.eventsOf(EventAgentText))
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.waitAgents(AgentReady, AgentReady)
	if h.inputsWith(peerID, `"initialized"`) != 1 || h.inputsWith(peerID, `"thread/start"`) != 1 || len(h.eventsOf(EventAgentText)) != 1 {
		t.Fatalf("after the save: inputs %q\n%s", h.executions.process(peerID).inputs, h.describeEvents())
	}
}

// A write whose acknowledgement was lost is resolved by reading the state
// back. The same revision written by another owner is not ours: the runner
// stops and writes nothing more.
func TestUnconfirmedWriteIsToldFromAnotherOwnersWrite(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	foreign := false
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(p Conversation) bool {
			if foreign {
				return false
			}
			// Another Manager writes this revision first; ours is not applied.
			foreign = true
			other := m.pairs[p.ID].Clone()
			other.Revision, other.SaveID = p.Revision, "another-owner"
			m.pairs[p.ID] = other
			return true
		}
	})
	if _, err := h.send(freshKey(), Peer, "hello"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("input whose write was not applied = %v, want ErrUnconfirmed", err)
	}
	r := h.runner()
	if r != nil {
		r.call(context.Background(), func() error { r.housekeeping(); return nil })
	}
	h.eventually("fenced", func() bool { return h.runner() == nil })
	if stored := h.stored(); stored.SaveID != "another-owner" {
		t.Fatalf("stored save %q: the other owner's state was written over", stored.SaveID)
	}
}

// The same lost acknowledgement of a write that was applied is ours: the
// runner goes on from it.
func TestLostAcknowledgementOfAnAppliedWriteIsOurs(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostAcks = 1 })
	// Unknown to the caller; the write was applied, so it is delivered.
	if _, err := h.send(freshKey(), Peer, "hello"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("input whose acknowledgement was lost = %v, want ErrUnconfirmed", err)
	}
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("delivered", func() bool { return len(h.eventsOf(EventMessageDelivered)) == 1 })
	h.requireDenseEvents()
	if h.runner() == nil {
		t.Fatal("the runner stopped after its own write")
	}
}

// Another event stored at a sequence of this runner means another owner
// numbers this conversation's events: the runner stops instead of retrying
// or skipping it.
func TestEventAtTheSameSequenceFromAnotherOwnerFencesTheRunner(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	next := h.stored().EventSeq + 1
	h.repo.mu.Lock()
	h.repo.events[h.pair.ID] = append(h.repo.events[h.pair.ID], Event{ConversationID: h.pair.ID, Seq: next, Type: EventUserInput,
		Role: Peer, At: h.clock.Now().UTC(), Data: map[string]any{"message_id": "another-owner", "to": string(Peer), "text": "theirs"}})
	h.repo.mu.Unlock()
	if _, err := h.send(freshKey(), Peer, "ours"); !errors.Is(err, ErrConflict) {
		t.Fatalf("input = %v, want ErrConflict", err)
	}
	h.eventually("fenced", func() bool { return h.runner() == nil })
	if events := h.eventsOf(EventUserInput); len(events) != 1 || events[0].Data["text"] != "theirs" {
		t.Fatalf("user.input events:\n%s", h.describeEvents())
	}
}

// Rows that straddle output chunks are applied once across a Manager
// restart: the stored cursor names the byte after the last whole row of a
// chunk, so the replay resumes inside it.
func TestRowsAcrossChunksAreAppliedOnceAcrossARestart(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	text := func(n int) string {
		return `{"type":"assistant","message":{"content":[{"type":"text","text":"row ` + string(rune('0'+n)) + `"}]}}`
	}
	first, second := text(1), text(2)
	h.executions.push(primaryID, "stdout", first+"\n"+second[:20])
	h.eventually("first row", func() bool { return len(h.eventsOf(EventAgentText)) == 1 })
	h.executions.push(primaryID, "stdout", second[20:]+"\n"+text(3)[:10])
	h.eventually("second row", func() bool { return len(h.eventsOf(EventAgentText)) == 2 })
	if stored := h.stored(); stored.Participant(Primary).CursorSkip == 0 {
		t.Fatalf("stored cursor %d+0: a cursor inside the chunk is expected", stored.Participant(Primary).Cursor)
	}
	h.restart()
	h.executions.push(primaryID, "stdout", text(3)[10:]+"\n")
	h.eventually("third row", func() bool { return len(h.eventsOf(EventAgentText)) >= 3 })
	h.requireDenseEvents()
	var texts []string
	for _, event := range h.eventsOf(EventAgentText) {
		texts = append(texts, event.Data["text"].(string))
	}
	if strings.Join(texts, ",") != "row 1,row 2,row 3" {
		t.Fatalf("texts after the restart: %q", texts)
	}
}

// The unsent events live in the conversation document, so they
// are bounded. At the bound the output readers wait (the runtime keeps the
// output, peer requests included) and new input is refused with a
// retryable error. Once the events are stored, the held output is read in
// order.
func TestOutboxBoundHoldsOutputAndRefusesInput(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	h.onRunner(func(r *runner) { r.service.outboxLimit = 4000 })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	row := func(n int) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d %s"}]}}`+"\n", n, strings.Repeat("x", 400))
	}
	backlogged := func() bool {
		full := false
		h.onRunner(func(r *runner) { full = r.backlogged.Load() })
		return full
	}
	pushed := 0
	for !backlogged() {
		if pushed > 40 {
			t.Fatal("the outbox never reached its bound")
		}
		pushed++
		h.executions.push(primaryID, "stdout", row(pushed))
		h.eventually("row applied", func() bool {
			applied := 0
			h.onRunner(func(r *runner) { applied = len(r.unsent) })
			return applied > 0 && backlogged() || h.memoryTexts() == pushed
		})
	}
	held := h.memoryTexts()
	for n := 1; n <= 3; n++ {
		h.executions.push(primaryID, "stdout", row(pushed+n))
	}
	if _, err := h.send(freshKey(), Peer, "while full"); !errors.Is(err, ErrBacklog) {
		t.Fatalf("input at the bound = %v, want ErrBacklog", err)
	}
	// A peer request behind the held output waits with it, in order.
	h.executions.sendToPeer(primaryID, "req-full", "while full")
	if got := h.memoryTexts(); got != held || len(h.executions.process(primaryID).replies) != 0 {
		t.Fatalf("%d texts applied at the bound, %d before, replies %+v: output must wait", got, held, h.executions.process(primaryID).replies)
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.onRunner(func(r *runner) { r.housekeeping() })
	primaryTexts := func() []Event {
		var texts []Event
		for _, event := range h.eventsOf(EventAgentText) {
			if event.Role == Primary {
				texts = append(texts, event)
			}
		}
		return texts
	}
	h.eventually("held output read", func() bool { return len(primaryTexts()) == pushed+3 })
	h.eventually("peer request answered", func() bool {
		replies := h.executions.process(primaryID).replies
		return len(replies) == 1 && replies[0].OK
	})
	h.requireDenseEvents()
	for index, event := range primaryTexts() {
		if !strings.HasPrefix(event.Data["text"].(string), fmt.Sprintf("row %d ", index+1)) {
			t.Fatalf("text %d = %.20q: out of order", index+1, event.Data["text"])
		}
	}
}

// A stop is recorded at the outbox bound too: its intent is saved and the
// processes are canceled. Stopped needs their output read to its end, which
// waits for the events to be stored (terminal evidence).
func TestStopAtTheOutboxBound(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	h.onRunner(func(r *runner) { r.service.outboxLimit = 1 })
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	if _, err := h.send(freshKey(), Peer, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.send(freshKey(), Peer, "second"); !errors.Is(err, ErrBacklog) {
		t.Fatalf("second input = %v, want ErrBacklog", err)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stop saved, processes canceled", func() bool {
		return h.stored().StopStatus == StatusStopped && h.ended(h.executionOf(Primary)) && h.ended(h.executionOf(Peer))
	})
	if h.stored().Status.Terminal() {
		t.Fatal("stopped before the processes' output was read")
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.eventually("stopped and released", func() bool {
		return h.stored().Status == StatusStopped && len(h.stored().Outbox) == 0 && h.runner() == nil
	})
	h.requireDenseEvents()
}

// memoryTexts counts the text events the runner recorded, stored or not.
func (h *harness) memoryTexts() int {
	count := 0
	h.onRunner(func(r *runner) {
		count = len(h.eventsOf(EventAgentText))
		for _, event := range r.unsent {
			if event.Type == EventAgentText {
				count++
			}
		}
	})
	return count
}

// Metadata events behind an unfinished stdout row are applied
// once across a Manager restart. The cursor waits before that row, so the
// replay reaches them again; their own progress is stored with them.
func TestMetadataBehindAnUnfinishedRowIsAppliedOnceAcrossARestart(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	row := `{"type":"assistant","message":{"content":[{"type":"text","text":"after the metadata"}]}}`
	context := func(used int) string {
		return fmt.Sprintf(`{"type":"context","context":{"model":"claude-model","used":%d,"threshold":160000,"percentage_base":"threshold","limit":160000,"percentage":1}}`, used)
	}
	h.executions.push(primaryID, "stdout", row[:20])
	h.executions.push(primaryID, "claude", context(1000))
	h.executions.push(primaryID, "claude", context(2000))
	h.eventually("both contexts", func() bool { return len(h.eventsOf(EventAgentContext)) == 2 })
	h.restart()
	h.executions.push(primaryID, "stdout", row[20:]+"\n")
	h.eventually("row applied", func() bool { return len(h.eventsOf(EventAgentText)) == 1 })
	h.requireDenseEvents()
	if contexts := h.eventsOf(EventAgentContext); len(contexts) != 2 {
		t.Fatalf("context events after the restart:\n%s", h.describeEvents())
	}
	if stored := h.stored().View(Primary).Context; stored == nil || stored.Used != 2000 {
		t.Fatalf("stored context %+v", stored)
	}
}

// One provider row whose events could not be stored with the
// state (a document holds 16 MiB) is not applied: it is marked as a gap and
// the conversation stays saveable and stoppable. The rows around it are
// applied.
func TestRowTooLargeForTheDocumentIsAGapNotAStuckConversation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, "claude", "codex")
		primaryID := h.executionOf(Primary)
		blocks := strings.TrimSuffix(strings.Repeat(`{"type":"text","text":"x"},`, 100_000), ",")
		huge := `{"type":"assistant","message":{"content":[` + blocks + `]}}` + "\n"
		before := `{"type":"assistant","message":{"content":[{"type":"text","text":"before"}]}}` + "\n"
		after := `{"type":"assistant","message":{"content":[{"type":"text","text":"after"}]}}` + "\n"
		all := before + huge + after
		for len(all) > 0 { // in runtime-sized chunks
			n := min(len(all), 128<<10)
			h.executions.push(primaryID, "stdout", all[:n])
			all = all[n:]
		}
		h.eventually("rows around it applied", func() bool { return len(h.eventsOf(EventAgentText)) == 2 })
		gaps := h.eventsOf(EventAgentOutputGap)
		if texts := h.eventsOf(EventAgentText); texts[0].Data["text"] != "before" || texts[1].Data["text"] != "after" || len(gaps) != 1 || gaps[0].Data["reason"] != "row_too_large" {
			t.Fatalf("events:\n%s", h.describeEvents())
		}
		if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
			t.Fatal(err)
		}
		h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
		h.requireDenseEvents()
	})
}

// Once fenced, the runner sends nothing more: no input, process start or
// cancel, also for a command that was running when the fence was found.
func TestFencedRunnerHasNoFurtherEffects(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID, peerID := h.executionOf(Primary), h.executionOf(Peer)
	next := h.stored().EventSeq + 1
	h.repo.mu.Lock()
	h.repo.events[h.pair.ID] = append(h.repo.events[h.pair.ID], Event{ConversationID: h.pair.ID, Seq: next, Type: EventUserInput,
		Role: Peer, At: h.clock.Now().UTC(), Data: map[string]any{"message_id": "another-owner", "to": string(Peer), "text": "theirs"}})
	h.repo.mu.Unlock()
	inputs := len(h.executions.process(peerID).inputs)
	executions := len(h.executions.order)
	// The input's state is stored, its event conflicts: the fence is found
	// inside this command, before its input would be written.
	if _, err := h.send(freshKey(), Peer, "ours"); err == nil {
		t.Fatal("input of a fenced runner must fail")
	}
	h.eventually("fenced", func() bool { return h.runner() == nil })
	h.executions.sendToPeer(primaryID, "req-after-fence", "late")
	time.Sleep(50 * time.Millisecond)
	if got := len(h.executions.process(peerID).inputs); got != inputs {
		t.Fatalf("%d inputs written after the fence", got-inputs)
	}
	if len(h.executions.order) != executions || len(h.executions.cancels) != 0 || len(h.executions.process(primaryID).replies) != 0 {
		t.Fatalf("after the fence: executions %d→%d, cancels %v, replies %+v", executions, len(h.executions.order), h.executions.cancels, h.executions.process(primaryID).replies)
	}
}

// Readers see only stored state. A chunk whose save failed opened
// a turn and recorded events in memory; neither the snapshot nor the stream
// (its caught_up names the snapshot's state_seq) may show them. After a
// Manager restart the stored state is what continues, and the sequences a
// reader saw stay valid.
func TestReadersNeverSeeStateAFailedSaveLeftInMemory(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	session := h.snapshot().View(Primary).ConversationID
	stored := h.stored()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = func(Conversation) bool { return true } })
	h.executions.push(primaryID, "stdout", `{"type":"system","subtype":"init","uuid":"turn-S","user_message_uuids":["m"],"session_id":"`+session+`"}`+"\n"+
		`{"type":"assistant","message":{"content":[{"type":"text","text":"speculative"}]}}`+"\n")
	h.eventually("applied in memory", func() bool {
		applied := false
		h.onRunner(func(r *runner) {
			applied = r.conv.Participant(Primary).TurnID == "turn-S" && r.conv.EventSeq > stored.EventSeq
		})
		return applied
	})
	check := func(where string, c Conversation) {
		t.Helper()
		snapshot := c.Snapshot()
		if snapshot.StateSeq != stored.EventSeq || snapshot.EventSeq > stored.EventSeq || c.View(Primary).TurnID != "" {
			t.Fatalf("%s: state_seq %d event_seq %d turn %q; stored event_seq %d without a turn", where, snapshot.StateSeq, snapshot.EventSeq, c.View(Primary).TurnID, stored.EventSeq)
		}
	}
	check("get", h.snapshot())
	_, _, streamed, err := h.service.Events(context.Background(), "owner", h.pair.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	check("stream", streamed)
	h.service.Close()
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.restart()
	// The replay applies the chunk again, now stored, after what readers saw.
	h.eventually("replayed", func() bool { return len(h.eventsOf(EventAgentText)) == 1 })
	h.requireDenseEvents()
	if text := h.eventsOf(EventAgentText)[0]; text.Seq <= stored.EventSeq || text.TurnID != "turn-S" {
		t.Fatalf("replayed text %+v after stored event_seq %d", text, stored.EventSeq)
	}
}

// Every variable field a provider row brings is bounded before it is
// applied. Protocol identity is never rewritten: an init row naming 100 000
// messages, or a turn ID beyond its bound, is not applied and is published
// as a gap, while event inserts fail too; the conversation stays saveable
// and the next ordinary row opens its turn.
func TestRowsBeyondTheProtocolBoundsAreGapsNotRewrites(t *testing.T) {
	t.Parallel()
	// Each refused row is about 4 MB of stdout to parse and measure: the
	// bubble clock bounds the waits, so a loaded runner cannot expire them
	// while the runner is still reading.
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, "claude", "codex")
		primaryID := h.executionOf(Primary)
		session := h.snapshot().View(Primary).ConversationID
		ids := make([]string, 100_000)
		for index := range ids {
			ids[index] = fmt.Sprintf("%08x-0000-4000-8000-%012x", index, index)
		}
		init := func(turn string, messages int) string {
			encoded, _ := json.Marshal(map[string]any{"type": "system", "subtype": "init", "uuid": turn, "user_message_uuids": ids[:messages], "session_id": session})
			return string(encoded) + "\n"
		}
		h.executions.push(primaryID, "stdout", init("turn-1", len(ids)))
		h.eventually("first row refused", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
		h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
		h.executions.push(primaryID, "stdout", init("turn-2", len(ids))+init(strings.Repeat("t", idLimit+1), 1))
		// Two refused rows of one chunk: one gap names both.
		h.eventually("both rows refused while events wait", func() bool {
			gaps := 0
			for _, event := range h.stored().Outbox {
				if event.Type == EventAgentOutputGap {
					gaps++
				}
			}
			return gaps == 1
		})
		h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
		h.executions.push(primaryID, "stdout", init("turn-4", 2))
		h.eventually("ordinary turn", func() bool { return h.snapshot().View(Primary).TurnID == "turn-4" })
		for _, gap := range h.eventsOf(EventAgentOutputGap) {
			if gap.Data["reason"] != "row_too_large" {
				t.Fatalf("gap %+v", gap)
			}
		}
		if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
			t.Fatal(err)
		}
		h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
		h.requireDenseEvents()
		for _, turn := range h.eventsOf(EventAgentTurn) {
			if id := turn.TurnID; id != "turn-4" {
				t.Fatalf("a turn of a refused row was opened: %q", id)
			}
		}
	})
}

// Rows refused near the hard bound do not feed on themselves: one gap
// names every refused row of a chunk, rows without observations are not
// rows to refuse, and the document stays below 16 MiB with the stop still
// possible.
func TestRefusedRowsNearTheHardBoundMakeOneGapPerChunk(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	primaryID := h.executionOf(Primary)
	// The document holds about three such rows above what it holds now,
	// the stop reserve aside.
	h.onRunner(func(r *runner) {
		r.service.outboxLimit, r.service.stopReserve = 4000, 0
		r.service.documentLimit = r.candidateSize() + 2*startRecordLimit + 3*10_000
	})
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	text := func(n int) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d %s"}]}}`, n, strings.Repeat("x", 3000))
	}
	// Up to the document bound in one chunk: the rows past it are refused,
	// then thousands of empty and unknown rows follow.
	var chunk strings.Builder
	for n := range 8 {
		chunk.WriteString(text(n) + "\n")
	}
	chunk.WriteString(strings.Repeat("\n", 50_000) + strings.Repeat(`{"type":"unknown"}`+"\n", 5_000))
	h.executions.push(primaryID, "stdout", chunk.String())
	h.eventually("chunk applied", func() bool {
		applied := false
		h.onRunner(func(r *runner) { applied = r.conv.Participant(Primary).Cursor > 0 && len(r.unsent) > 0 })
		return applied
	})
	gaps := 0
	h.onRunner(func(r *runner) {
		for _, event := range r.unsent {
			if event.Type == EventAgentOutputGap {
				gaps++
			}
		}
	})
	if gaps != 1 {
		t.Fatalf("%d gaps for one chunk", gaps)
	}
	if raw, err := bson.Marshal(h.stored()); err != nil || len(raw) > 16<<20 {
		t.Fatalf("stored document %d bytes, %v", len(raw), err)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	// The fault goes inside the runner call: while inserts
	// fail the runner stays; once they succeed, background housekeeping may
	// store the rest and end it before a separate call reaches it.
	h.onRunner(func(r *runner) {
		h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = nil })
		r.housekeeping()
	})
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	h.requireDenseEvents()
}

// eventsEstimate's fan-out bounds what one row may lead to: a start that
// fails drops every message waiting for its participant (a full inbox,
// partner messages included) and tells the partner. Its events stay
// within the estimate of the one RPC answer that may cause it.
func TestFanOutOfAFailedStartFitsTheRowEstimate(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failEvent = func(Event) bool { return true } })
	var grown, dropped int
	h.onRunner(func(r *runner) {
		for n := range inboxMessages {
			from := Role("")
			if n%2 == 0 {
				from = Peer
			}
			r.conv.MessageSeq++
			r.conv.Inbox = append(r.conv.Inbox, InboxEntry{ID: fmt.Sprintf("%036d", n), To: Primary, From: from, Seq: r.conv.MessageSeq,
				State: MessageAccepted, Revision: 1, Delivery: DeliverySteer, AcceptedAt: r.now()})
		}
		before := r.outboxBytes
		r.batch(func() {
			r.endCodexStart(Primary, startFailure{reason: "thread_failed", phase: "thread_start", request: 2})
		})
		grown = r.outboxBytes - before
		for _, e := range r.unsent {
			if e.Type == EventMessageDropped {
				dropped++
			}
		}
	})
	answer := []observation{{kind: obsRPC, rpc: &rpcMessage{}}}
	if estimate := eventsEstimate("codex", answer); dropped != inboxMessages || grown > estimate {
		t.Fatalf("a full inbox dropped (%d) with its end: %d bytes of events, the row estimate %d", dropped, grown, estimate)
	}
}
