package conversation

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/execution"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestCodexPlanDecodesNativeSnapshots(t *testing.T) {
	rows := loadProtocol(t, "codex-plan")
	got := observeAll(rows, parseCodex, 0)
	want := [][]PlanItem{
		{{Text: "Check inputs", Status: PlanInProgress}, {Text: "Report outcome", Status: PlanPending}},
		{{Text: "Check inputs", Status: PlanCompleted}, {Text: "Report outcome", Status: PlanInProgress}},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d snapshots", len(got))
	}
	for i, o := range got {
		if o.kind != obsPlan || o.source == "" || o.source != got[0].source || o.turnID == "" ||
			o.turnID != got[0].turnID || !slices.Equal(o.plan, want[i]) {
			t.Fatalf("snapshot %d = %+v", i, o)
		}
	}

	empty := codexPlanRow("thread", "turn", "[]")
	if updates := parseCodex([]byte(empty)); len(updates) != 1 || updates[0].plan == nil || len(updates[0].plan) != 0 {
		t.Fatalf("empty plan did not produce an explicit clear: %+v", updates)
	}
	for _, row := range []string{
		// The item and its text deltas are different Codex notification types.
		`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"plan","id":"p","text":"# Plan"}}}`,
		`{"method":"item/plan/delta","params":{"threadId":"thread","turnId":"turn","delta":"# Plan"}}`,
		`{"method":"turn/plan/updated","params":{"threadId":"thread","turnId":"turn","explanation":"notes only"}}`,
		codexPlanRow("thread", "turn", "null"),
		codexPlanRow("thread", "turn", "{}"),
		codexPlanRow("", "turn", "[]"),
		codexPlanRow("thread", "", "[]"),
		codexPlanRow("thread", "turn", `[{"step":"first","status":"pending"},{"step":"invalid","status":"unknown"}]`),
		codexPlanRow("thread", "turn", `[{"step":"  ","status":"completed"}]`),
	} {
		if updates := parseCodex([]byte(row)); len(updates) != 0 {
			t.Fatalf("invalid or non-native input became an update: %s", row)
		}
	}
	if got := parseClaude([]byte(empty)); len(got) != 0 {
		t.Fatalf("Claude yielded plan observations: %+v", got)
	}
}

func TestCodexPlanRequiresCurrentParticipantExecutionAndTurn(t *testing.T) {
	h := newHarness(t, "codex", "codex")
	h.holdTurns(Primary)
	h.holdTurns(Peer)
	h.runningTurn(freshKey(), "primary work")
	if _, err := h.send(freshKey(), Peer, "peer work"); err != nil {
		t.Fatal(err)
	}
	h.waitAgents(AgentWorking, AgentWorking)
	const items = `[{"step":"one","status":"inProgress"},{"step":"two","status":"pending"}]`
	primary := h.storedParticipant(Primary)
	peer := h.storedParticipant(Peer)
	row := codexPlanRow(primary.ConversationID, primary.TurnID, items)
	h.onRunner(func(r *runner) {
		frame := execution.Event{Sequence: primary.Cursor + 1, Stream: "stdout", Data: base64Encode([]byte(row))}
		r.output(Primary, primary.Generation-1, primary.ExecutionID, frame, nil)
		r.output(Primary, primary.Generation, "old-execution", frame, nil)
	})
	h.executions.push(primary.ExecutionID, "stdout",
		codexPlanRow("child-thread", primary.TurnID, items)+
			codexPlanRow(primary.ConversationID, "old-turn", items)+row)
	h.executions.push(peer.ExecutionID, "stdout", codexPlanRow(peer.ConversationID, peer.TurnID, items))
	h.eventually("both native plans are stored", func() bool { return len(h.eventsOf(EventAgentTodo)) >= 2 })
	h.codexEnd(primary.ExecutionID)
	h.eventually("primary turn closed", func() bool { return h.storedParticipant(Primary).State == AgentReady })
	h.executions.push(primary.ExecutionID, "stdout", row+
		`{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"after the closed turn"}}}`+"\n")
	h.eventually("read beyond the late plan", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentText), func(e Event) bool { return e.Data["text"] == "after the closed turn" })
	})
	events := h.eventsOf(EventAgentTodo)
	if len(events) != 2 {
		t.Fatalf("wrongly attributed plan survived:\n%s", h.describeEvents())
	}
	for _, event := range events {
		want := map[Role]Participant{Primary: primary, Peer: peer}[event.Role]
		args := h.executions.process(want.ExecutionID).record.Argv
		if !slices.Contains(args, "tools.update_plan.enabled=true") || !slices.Contains(args, "features.goals=false") {
			t.Fatalf("Codex %s launch did not enable Plan with goals disabled: %v", event.Role, args)
		}
		steps, ok := event.PlanItems()
		if !ok || event.Agent != "codex" || event.ExecutionID != want.ExecutionID || event.TurnID != want.TurnID ||
			event.Generation != want.Generation || !slices.Equal(steps, []PlanItem{{"one", PlanInProgress}, {"two", PlanPending}}) {
			t.Fatalf("bad plan attribution or payload: %+v", event)
		}
	}
	h.requireDenseEvents()
}

func TestCodexPlanUsesTheEventBudgetWithoutPartialReplacement(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.holdTurns(Primary)
	turn := h.runningTurn(freshKey(), "work")
	participant := h.storedParticipant(Primary)
	cursor := h.executions.process(id).seq
	h.eventually("fixture output fully read", func() bool { return h.storedParticipant(Primary).Cursor >= cursor })
	h.onRunner(func(r *runner) {
		r.service.documentLimit = r.candidateSize() + r.service.stopReserve + 2*startRecordLimit + 40<<10
	})
	large := "[{\"step\":" + fmt.Sprintf("%q", strings.Repeat("x", 60<<10)) + ",\"status\":\"pending\"}]"
	h.executions.push(id, "stdout", codexPlanRow(participant.ConversationID, turn, large))
	h.eventually("oversized plan reported as a whole-row gap", func() bool {
		return slices.ContainsFunc(h.eventsOf(EventAgentOutputGap), func(e Event) bool { return e.Data["reason"] == "row_too_large" })
	})
	if rows := h.eventsOf(EventAgentTodo); len(rows) != 0 {
		t.Fatalf("oversized plan was stored: %d snapshots", len(rows))
	}
	h.executions.push(id, "stdout", codexPlanRow(participant.ConversationID, turn, "[]"))
	h.eventually("next complete snapshot is stored", func() bool { return len(h.eventsOf(EventAgentTodo)) == 1 })
	steps, ok := h.eventsOf(EventAgentTodo)[0].PlanItems()
	if !ok || len(steps) != 0 {
		t.Fatalf("clear was lost: %+v", steps)
	}

	// The canonical JSON bound accounts for escapes even before BSON sizing.
	observation := observation{kind: obsPlan, plan: []PlanItem{{Text: strings.Repeat("\x00", planPayloadLimit/6+1), Status: PlanPending}}}
	if _, ok := normalized(observation); ok {
		t.Fatal("accepted a plan whose serialized steps exceed the SSE budget")
	}
}

func TestPlanWireRoundTripsBSONIncludingEmptyArray(t *testing.T) {
	for _, list := range [][]PlanItem{{{Text: "one", Status: PlanPending}, {Text: "two", Status: PlanInProgress}}, {}} {
		before := Event{Type: EventAgentTodo, Data: map[string]any{"items": list}, Full: true}
		raw, err := bson.Marshal(before)
		if err != nil {
			t.Fatal(err)
		}
		var stored Event
		if err := bson.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(stored.Wire())
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Data struct {
				Items []PlanItem
			}
		}
		if err := json.Unmarshal(payload, &wire); err != nil || wire.Data.Items == nil || !slices.Equal(wire.Data.Items, list) {
			t.Fatalf("stored plan changed on the wire: %s (%v)", payload, err)
		}
		if !sameEvent(stored, before) {
			t.Fatal("stored snapshot differed from outbox snapshot")
		}
	}
}

func codexPlanRow(thread, turn, items string) string {
	return fmt.Sprintf(`{"method":"turn/plan/updated","params":{"threadId":%q,"turnId":%q,"explanation":"optional","plan":%s}}`+"\n",
		thread, turn, items)
}
