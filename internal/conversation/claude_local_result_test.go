package conversation

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

func TestClaudeLocalCommandResultSurvivesOutputReplay(t *testing.T) {
	for _, tc := range []struct {
		name, result, saved, subtype, status string
		truncated                            bool
	}{
		{
			name: "completed refusal", result: "Not enough messages to compact.",
			saved: "Not enough messages to compact.", subtype: "success", status: "completed",
		},
		{
			name: "storage ceiling", result: strings.Repeat("a", eventLargeTextLimit-1) + "🧪 more",
			saved: strings.Repeat("a", eventLargeTextLimit-1), subtype: "success", status: "completed", truncated: true,
		},
		{
			name: "local failure", result: strings.Repeat("é", 2_000),
			saved: strings.Repeat("é", 2_000), subtype: "error_during_execution", status: "interrupted",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			id := h.holdTurns(Primary)
			message := freshKey()
			turn := h.runningTurn(message, "/compact")
			active := h.storedParticipant(Primary)
			row := fmt.Sprintf(`{"type":"result","subtype":%q,"session_id":%q,"uuid":"local-result","local_command":"compact","result":%q,"user_message_uuids":[%q]}`+"\n",
				tc.subtype, active.ConversationID, tc.result, active.TurnMessages[0])
			var refused atomic.Bool
			h.fault(func(m *memoryRepository, _ *fakeExecutions) {
				m.failReplace = func(c Conversation) bool {
					if slices.ContainsFunc(c.Outbox, func(e Event) bool { return e.Data["local_command_result"] != nil }) {
						refused.Store(true)
						return true
					}
					return false
				}
			})
			h.emit(func(f *fakeExecutions) {
				for start := 0; start < len(row); start += fakeRuntimeOutputChunk {
					f.pushLocked(f.processes[id], "stdout", row[start:min(len(row), start+fakeRuntimeOutputChunk)])
				}
			})
			h.eventually("command result save failed", refused.Load)
			if len(h.completedTurns()) != 0 {
				t.Fatal("command result escaped the failed save")
			}
			h.restartAfter(func() {
				h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
			})
			h.eventually("command result replayed", func() bool { return len(h.completedTurns()) == 1 })
			event := h.completedTurns()[0]
			text, _ := event.Data["local_command_result"].(string)
			if event.TurnID != turn || event.Data["status"] != tc.status || event.Data["local_command"] != "compact" ||
				text != tc.saved || !utf8.ValidString(text) || event.Data["failure"] != nil ||
				(event.Data["truncated_for_storage"] == true) != tc.truncated {
				t.Fatalf("turn %s %v stored %d result bytes, trimmed=%v", event.TurnID, event.Data["status"], len(text), event.Data["truncated_for_storage"])
			}
			wire := event.Wire()
			if wire.Data["local_command"] != nil || wire.Data["local_command_result"] != nil || wire.Data["truncated_for_storage"] != nil {
				t.Fatal("local result entered the short view")
			}
			if tc.status != "completed" {
				want := boundedFailure(tc.result)
				if wire.Data["failure"] != want || h.storedParticipant(Primary).LastTurn.Failure != want {
					t.Fatal("local failure lost its existing diagnostic")
				}
			} else if wire.Data["failure"] != nil {
				t.Fatal("a completed local command became a failed turn")
			}

			// A second completed frame must not create a second turn result.
			h.restart()
			h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"system","subtype":"init","session_id":%q,"uuid":"next-turn","user_message_uuids":["next-input"]}`+"\n", active.ConversationID))
			h.executions.push(id, "stdout", row)
			barrier, _ := json.Marshal(map[string]any{"type": "assistant", "session_id": active.ConversationID,
				"message": map[string]string{"content": "after command replay"}})
			h.executions.push(id, "stdout", string(barrier)+"\n")
			h.eventually("read beyond replay", func() bool {
				return slices.ContainsFunc(h.eventsOf(EventAgentText), func(e Event) bool { return e.Data["text"] == "after command replay" })
			})
			if a := h.storedParticipant(Primary); len(h.completedTurns()) != 1 || a.TurnID != "next-turn" || a.State != AgentWorking {
				t.Fatal("local command replay finished a different turn")
			}
		})
	}
}

func TestClaudeLocalCommandResultCountsAgainstChunkBudget(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	h.runningTurn(freshKey(), "/compact")
	h.eventually("fixture tool result stored before reducing the budget", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentTool), func(e Event) bool {
			return e.Data["tool_id"] == "tu1" && e.Data["phase"] == "completed"
		})
	})
	a := h.storedParticipant(Primary)
	h.onRunner(func(r *runner) {
		r.service.documentLimit = r.candidateSize() + r.service.stopReserve + 2*startRecordLimit + 100<<10
	})
	h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"result","subtype":"success","session_id":%q,"local_command":"compact","result":%q,"user_message_uuids":[%q]}`+"\n",
		a.ConversationID, strings.Repeat("x", 70<<10), a.TurnMessages[0]))
	h.eventually("local command row size reported as a gap", func() bool {
		gaps := h.eventsOf(EventAgentOutputGap)
		return len(gaps) == 1 && gaps[0].Data["reason"] == "row_too_large"
	})
	if len(h.completedTurns()) != 0 {
		t.Fatal("oversized local command output was stored")
	}
}

func TestClaudeLocalResultAfterGapConcludesTheOpenTurnAsUnknown(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.holdTurns(Primary)
	turn := h.runningTurn(freshKey(), "Earlier input")
	a := h.storedParticipant(Primary)
	h.executions.push(id, "stdout", `{"type":"result","subtype":"success"`+"\n")
	h.eventually("open turn marked after malformed output", func() bool {
		return h.storedParticipant(Primary).TurnGap
	})
	h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"result","subtype":"success","session_id":%q,"local_command":"compact","result":"Later command result","user_message_uuids":["queued-compact"]}`+"\n",
		a.ConversationID))
	barrier, _ := json.Marshal(map[string]any{"type": "assistant", "session_id": a.ConversationID,
		"message": map[string]string{"content": "after the local result"}})
	h.executions.push(id, "stdout", string(barrier)+"\n")
	h.eventually("read beyond local result", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentText), func(e Event) bool { return e.Data["text"] == "after the local result" })
	})
	current := h.storedParticipant(Primary)
	ended := h.completedTurns()
	if current.State != AgentReady || current.TurnID != "" || current.TurnGap || len(ended) != 1 {
		t.Fatalf("local result did not settle the earlier gapped turn: state=%s turn=%q gap=%t completed=%d",
			current.State, current.TurnID, current.TurnGap, len(ended))
	}
	end := ended[0]
	if end.TurnID != turn || end.Data["status"] != "unknown" || end.Data["reason"] != "end_not_observed" ||
		end.Data["output_gap"] != true || end.Data["local_command"] != nil || end.Data["local_command_result"] != nil {
		t.Fatalf("unrelated local result changed the stored turn end: %+v", end)
	}
}
