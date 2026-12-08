package conversation

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/execution"
)

func codexReasoningRow(thread, turn, item, summary string) string {
	return fmt.Sprintf(`{"method":"item/completed","params":{"threadId":%q,"turnId":%q,"item":{"type":"reasoning","id":%q,"summary":%s,"content":["hidden content"]}}}`+"\n",
		thread, turn, item, summary)
}

func TestCodexReasoningDecodesOnlyCompletedVisibleSummary(t *testing.T) {
	row := codexReasoningRow("thread", "turn", "rs_1", `["first", "   ", "second\nline"]`)
	got := parseCodex([]byte(row))
	if len(got) != 1 || got[0].kind != obsReasoning || got[0].source != "thread" || got[0].turnID != "turn" ||
		got[0].itemID != "rs_1" || got[0].text != "first\n\nsecond\nline" {
		t.Fatalf("decoded reasoning = %+v", got)
	}
	for _, row := range []string{
		strings.Replace(row, "item/completed", "item/started", 1),
		strings.Replace(row, "item/completed", "item/reasoning/summaryTextDelta", 1),
		codexReasoningRow("thread", "turn", "rs_1", `["", "  "]`),
		codexReasoningRow("thread", "turn", "rs_1", `["first", 12]`),
		codexReasoningRow("thread", "turn", "", `["visible"]`),
		codexReasoningRow("thread", "", "rs_1", `["visible"]`),
	} {
		if got := parseCodex([]byte(row)); len(got) != 0 {
			t.Fatalf("unexpected reasoning for %s: %+v", row, got)
		}
	}
}

func TestClaudeReasoningKeepsRowUUIDAndBlockIndices(t *testing.T) {
	const blocks = `[{"type":"thinking","thinking":"first","signature":"private"},
		{"type":"redacted_thinking","data":"opaque","thinking":"hidden"},
		{"type":"thinking","thinking":"second"},{"type":"thinking","thinking":"\t"}]`
	assistant := func(rowType, uuid, parent, blocks string) []observation {
		return parseClaude([]byte(fmt.Sprintf(`{"type":%q,"uuid":%q,"parent_tool_use_id":%s,"session_id":"session","message":{"id":"same-message","role":"assistant","content":%s}}`, rowType, uuid, parent, blocks)))
	}
	got := assistant("assistant", "row", "null", blocks)
	if len(got) != 2 || got[0].kind != obsReasoning || got[0].source != "session" || got[0].itemID != "row:0" ||
		got[0].text != "first" || got[1].kind != obsReasoning || got[1].itemID != "row:2" || got[1].text != "second" {
		t.Fatalf("decoded blocks = %+v", got)
	}
	got = assistant("assistant", "next", "null", `[{"type":"thinking","thinking":"new block"},{"type":"text","text":"reply"}]`)
	if len(got) != 2 || got[0].itemID != "next:0" || got[1].kind != obsText {
		t.Fatalf("next row of same message = %+v", got)
	}
	for _, got := range [][]observation{
		assistant("assistant", "", "null", blocks),
		assistant("assistant", "child", `"parent-tool"`, blocks),
		assistant("stream_event", "delta", "null", blocks),
	} {
		if slices.ContainsFunc(got, func(o observation) bool { return o.kind == obsReasoning }) {
			t.Fatalf("unexpected reasoning: %+v", got)
		}
	}
}

func TestReasoningSurvivesJournalReplayAndRepeatedItem(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	turn := h.runningTurn(freshKey(), "reason")
	a := h.storedParticipant(Primary)
	row := codexReasoningRow(a.ConversationID, turn, "rs_1", `["visible reasoning"]`)

	var refused atomic.Bool
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.failReplace = func(c Conversation) bool {
			if len(c.Participant(Primary).ReasoningItems) != 0 {
				refused.Store(true)
				return true
			}
			return false
		}
	})
	h.executions.push(id, "stdout", row)
	h.eventually("failed save of reasoning and cursor", refused.Load)
	if got := h.storedParticipant(Primary); len(h.eventsOf(EventAgentReasoning)) != 0 || len(got.ReasoningItems) != 0 {
		t.Fatalf("failed save exposed the item or key: %+v", got.ReasoningItems)
	}
	h.restartAfter(func() {
		h.fault(func(m *memoryRepository, _ *fakeExecutions) {
			m.failReplace = func(c Conversation) bool {
				if len(c.Participant(Primary).ReasoningItems) != 0 {
					m.lostAcks = 1
					m.failReplace = nil
				}
				return false
			}
		})
	})
	h.eventually("journal replay publishes the block", func() bool { return len(h.eventsOf(EventAgentReasoning)) == 1 })
	event := h.eventsOf(EventAgentReasoning)[0]
	if event.TurnID != turn || event.Role != Primary || event.ExecutionID != id || event.Generation != a.Generation ||
		event.Data["item_id"] != "rs_1" || event.Data["text"] != "visible reasoning" || event.Data["author_selection"] == nil {
		t.Fatalf("stored event = %+v", event)
	}

	// Retain the key after another adoption, including when the CLI emits
	// a separate completed notification with the same native item ID.
	h.restart()
	h.executions.push(id, "stdout", row+codexReasoningRow(a.ConversationID, turn, "rs_2", `["next reasoning"]`)+
		`{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"answer after reasoning"}}}`+"\n")
	h.eventually("answer after replay", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentText), func(e Event) bool { return e.Data["text"] == "answer after reasoning" })
	})
	events := h.eventsOf(EventAgentReasoning)
	replies := h.eventsOf(EventAgentText)
	if len(events) != 2 || events[0].Seq != event.Seq || events[1].Data["item_id"] != "rs_2" || events[1].Seq >= replies[len(replies)-1].Seq {
		t.Fatalf("events out of order or repeated:\n%s", h.describeEvents())
	}
	h.requireDenseEvents()
}

func TestReasoningRequiresCurrentExecutionAndTurnOfEachParticipant(t *testing.T) {
	h := newHarness(t, "codex", "claude")
	id := h.holdTurns(Primary)
	h.holdTurns(Peer)
	turn := h.runningTurn(freshKey(), "primary reasoning")
	if _, err := h.send(freshKey(), Peer, "peer reasoning"); err != nil {
		t.Fatal(err)
	}
	h.waitAgents(AgentWorking, AgentWorking)
	primary, peer := h.storedParticipant(Primary), h.storedParticipant(Peer)
	const sameID = "test-row:0"
	row := codexReasoningRow(primary.ConversationID, turn, sameID, `["primary"]`)
	h.onRunner(func(r *runner) {
		frame := execution.Event{Sequence: primary.Cursor + 1, Stream: "stdout", Data: base64Encode([]byte(row))}
		r.output(Primary, primary.Generation-1, id, frame, nil)
		r.output(Primary, primary.Generation, "previous-execution", frame, nil)
	})
	h.executions.push(id, "stdout",
		codexReasoningRow("child-thread", turn, sameID, `["foreign"]`)+
			codexReasoningRow(primary.ConversationID, "ended-turn", sameID, `["foreign"]`)+row)
	h.executions.push(peer.ExecutionID, "stdout", fmt.Sprintf(`{"type":"assistant","uuid":"test-row","session_id":%q,"message":{"role":"assistant","content":[{"type":"thinking","thinking":"peer"}]}}`+"\n", peer.ConversationID))
	h.eventually("reasoning for both roles", func() bool { return len(h.eventsOf(EventAgentReasoning)) >= 2 })
	events := h.eventsOf(EventAgentReasoning)
	if len(events) != 2 {
		t.Fatalf("unexpected events: %+v", events)
	}
	for _, event := range events {
		want := map[Role]Participant{Primary: primary, Peer: peer}[event.Role]
		if event.ExecutionID != want.ExecutionID || event.TurnID != want.TurnID || event.Generation != want.Generation ||
			event.Data["item_id"] != sameID || event.Data["text"] != string(event.Role) {
			t.Fatalf("invalid reasoning authorship: %+v", event)
		}
	}
}

func TestReasoningStorageLimitAndStreamAcrossChunks(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.runningTurn(freshKey(), "reason")
	session := h.storedParticipant(Primary).ConversationID
	exact := strings.Repeat("é", eventLargeTextLimit/2)
	prefix := strings.Repeat("a", eventLargeTextLimit-1)
	row, err := json.Marshal(map[string]any{"type": "assistant", "session_id": session, "uuid": "row", "message": map[string]any{
		"role": "assistant", "content": []map[string]string{
			{"type": "thinking", "thinking": exact}, {"type": "thinking", "thinking": prefix + "🧪 suffix"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h.emit(func(f *fakeExecutions) {
		line := string(row) + "\n"
		for len(line) > 0 {
			end := min(len(line), fakeRuntimeOutputChunk)
			f.pushLocked(f.processes[id], "stdout", line[:end])
			line = line[end:]
		}
	})
	h.eventually("both blocks of the multi-chunk row persisted", func() bool { return len(h.eventsOf(EventAgentReasoning)) == 2 })
	events := h.eventsOf(EventAgentReasoning)
	for index, want := range []string{exact, prefix} {
		actual, _ := events[index].Data["text"].(string)
		if actual != want || !utf8.ValidString(actual) || events[index].Wire().Data["text"] != want ||
			(events[index].Data["truncated_for_storage"] == true) != (index == 1) {
			t.Fatalf("block %d: stored %d bytes, cut=%v; want %d bytes", index, len(actual), events[index].Data["truncated_for_storage"], len(want))
		}
	}
}

func TestReasoningBlocksTogetherCountAgainstChunkBudget(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.runningTurn(freshKey(), "reason")
	h.eventually("fixture tool result stored before reducing the budget", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentTool), func(e Event) bool {
			return e.Data["tool_id"] == "tu1" && e.Data["phase"] == "completed"
		})
	})
	session := h.storedParticipant(Primary).ConversationID
	h.onRunner(func(r *runner) {
		r.service.documentLimit = r.candidateSize() + r.service.stopReserve + 2*startRecordLimit + 80<<10
	})
	block := fmt.Sprintf(`{"type":"thinking","thinking":%q}`, strings.Repeat("a", 50<<10))
	h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"assistant","session_id":%q,"uuid":"row","message":{"content":[%s,%s]}}`+"\n", session, block, block))
	h.eventually("reasoning row size reported as a gap", func() bool {
		gaps := h.eventsOf(EventAgentOutputGap)
		return len(gaps) == 1 && gaps[0].Data["reason"] == "row_too_large"
	})
	if events := h.eventsOf(EventAgentReasoning); len(events) != 0 {
		t.Fatalf("oversized row stored %d reasoning events", len(events))
	}
}
