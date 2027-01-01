package conversation

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/anchorplacement/placementtest"
)

func TestHistoryUsesSharedAnchorBoundaries(t *testing.T) {
	fixture := placementtest.LoadBoundaries[Event](t, "../../testdata/anchor-boundaries.json")
	after := uint64(0)
	positions := historyPlacements(HistoryWindow{Events: fixture.Events}, HistoryQuery{After: &after})
	for _, tool := range fixture.ToolAnchors {
		if got := positions[tool.Seq].Placement.AnchorSeq; got != tool.AnchorSeq {
			t.Errorf("tool %d used anchor %d, want %d", tool.Seq, got, tool.AnchorSeq)
		}
	}
}

func TestHistoryPlacementMatchesSharedThinkingChains(t *testing.T) {
	input, err := os.ReadFile("../../testdata/thinking-chains.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name   string
			Events []Event
			Chains [][]uint64
		}
	}
	if err := json.Unmarshal(input, &fixture); err != nil || len(fixture.Cases) == 0 {
		t.Fatalf("shared Thinking fixture: %v", err)
	}
	for _, test := range fixture.Cases {
		t.Run(test.Name, func(t *testing.T) {
			after := uint64(0)
			positions := historyPlacements(HistoryWindow{Events: test.Events}, HistoryQuery{After: &after})
			groups := make(map[uint64]int)
			var chains [][]uint64
			for _, event := range test.Events {
				if event.Type != EventAgentReasoning {
					continue
				}
				root := positions[event.Seq].Placement.AnchorSeq
				if root == event.Seq {
					groups[root] = len(chains)
					chains = append(chains, []uint64{root})
				} else if index, ok := groups[root]; ok {
					chains[index] = append(chains[index], event.Seq)
				} else {
					t.Fatalf("Thinking event %d has unknown root %d", event.Seq, root)
				}
			}
			if !slices.EqualFunc(chains, test.Chains, slices.Equal[[]uint64]) {
				t.Fatalf("chains = %v, want %v", chains, test.Chains)
			}
		})
	}
}

func placementEvent(seq uint64, role Role, kind string, data map[string]any) Event {
	return Event{ConversationID: "history", Seq: seq, Type: kind, Role: role,
		TurnID: "turn", ExecutionID: "execution", Generation: 1, Data: data}
}

func TestHistoryPlacementUsesBoundedContextAndTheOriginalToolAnchor(t *testing.T) {
	pair := newMemoryRepository()
	pair.pairs["history"] = Conversation{ID: "history", OwnerID: "owner"}
	pair.events["history"] = []Event{
		placementEvent(1, Primary, EventAgentTurn, map[string]any{"phase": "started"}),
		placementEvent(2, Primary, EventAgentReasoning, map[string]any{"text": "original"}),
		placementEvent(3, Primary, EventAgentTool, map[string]any{"phase": "started", "tool_id": "shell"}),
		placementEvent(4, Primary, EventAgentReasoning, map[string]any{"text": "after tools"}),
		placementEvent(5, Primary, EventAgentReasoning, map[string]any{"text": "more"}),
		placementEvent(6, Primary, EventAgentTool, map[string]any{"phase": "completed", "tool_id": "shell"}),
		placementEvent(7, Primary, EventAgentTurn, map[string]any{"phase": "completed", "status": "completed"}),
		placementEvent(8, Peer, EventAgentText, map[string]any{"text": "substantive reply"}),
		placementEvent(9, Peer, EventAgentText, map[string]any{"text": "reply continues"}),
		placementEvent(10, Peer, EventAgentTurn, map[string]any{"phase": "completed", "status": "failed"}),
	}

	after := uint64(5)
	service := &Service{repository: pair}
	page, err := service.History(t.Context(), "owner", "history", HistoryQuery{After: &after})
	if err != nil {
		t.Fatal(err)
	}
	want := []anchorplacement.HistoryPlacement{
		{AnchorSeq: 2, AnchorKind: anchorplacement.ThinkingAnchor, Part: anchorplacement.ToolResult, ToolStartSeq: 3},
		{AnchorSeq: 4, AnchorKind: anchorplacement.ThinkingAnchor, Part: anchorplacement.Outcome},
		{AnchorSeq: 8, AnchorKind: anchorplacement.WorkingAnchor, Part: anchorplacement.TextPart},
		{AnchorSeq: 8, AnchorKind: anchorplacement.WorkingAnchor, Part: anchorplacement.TextPart},
		{AnchorSeq: 10, AnchorKind: anchorplacement.Standalone, Part: anchorplacement.Root},
	}
	assertHistoryPlacement(t, page, want)
	wantRefs := []anchorplacement.Reference[Role]{
		{Seq: 2, Kind: anchorplacement.ThinkingAnchor, Role: Primary},
		{Seq: 4, Kind: anchorplacement.ThinkingAnchor, Role: Primary},
	}
	if !slices.Equal(page.Anchors, wantRefs) || page.NextAfter != 10 {
		t.Fatalf("references = %+v, next = %d", page.Anchors, page.NextAfter)
	}
}

func TestHistoryPlacementDoesNotGuessAcrossAContextCut(t *testing.T) {
	pair := newMemoryRepository()
	pair.pairs["history"] = Conversation{ID: "history", OwnerID: "owner"}
	events := []Event{
		placementEvent(1, Primary, EventAgentReasoning, map[string]any{"text": "unavailable anchor"}),
		placementEvent(2, Primary, EventAgentTool, map[string]any{"phase": "started", "tool_id": "old"}),
	}
	for seq := uint64(3); seq <= historyContextLimit+5; seq++ {
		events = append(events, placementEvent(seq, Primary, EventAgentReasoning, map[string]any{"text": "thinking"}))
	}
	after := uint64(len(events) - 1)
	tail := uint64(len(events))
	events = append(events,
		placementEvent(tail+1, Primary, EventAgentTool, map[string]any{"phase": "completed", "tool_id": "old"}),
		placementEvent(tail+2, Primary, EventAgentReasoning, map[string]any{"text": "new run after the tool"}),
		placementEvent(tail+3, Primary, EventAgentReasoning, map[string]any{"text": "continued"}),
	)
	pair.events["history"] = events
	service := &Service{repository: pair}
	page, err := service.History(t.Context(), "owner", "history", HistoryQuery{After: &after})
	if err != nil {
		t.Fatal(err)
	}
	assertHistoryPlacement(t, page, []anchorplacement.HistoryPlacement{
		{Part: anchorplacement.Continuation, Inherited: anchorplacement.ThinkingEdge, InheritedBefore: after, ChildPart: anchorplacement.ThinkingPart},
		{Part: anchorplacement.Continuation, ChildPart: anchorplacement.ToolResult},
		{AnchorSeq: tail + 2, AnchorKind: anchorplacement.ThinkingAnchor, Part: anchorplacement.Root},
		{AnchorSeq: tail + 2, AnchorKind: anchorplacement.ThinkingAnchor, Part: anchorplacement.ThinkingPart},
	})
	if o := page.Observation; o.ContinuationSeq != tail+1 || o.ContinuationKind != string(anchorplacement.ToolResult) || o.FirstSeq != tail || o.LastSeq != tail+3 {
		t.Fatalf("forward page continuation: %+v", o)
	}
	if len(page.Anchors) != 0 {
		t.Fatalf("context cut produced references: %+v", page.Anchors)
	}
}

func TestHistoryLongTurnExportsBoundedPageEdges(t *testing.T) {
	repository := newMemoryRepository()
	repository.pairs["history"] = Conversation{ID: "history", OwnerID: "owner"}
	events := []Event{
		placementEvent(1, Primary, EventAgentTurn, map[string]any{"phase": "started"}),
		placementEvent(2, Primary, EventAgentText, map[string]any{"text": "turn anchor"}),
	}
	for i := range 79 {
		id := fmt.Sprintf("call-%d", i)
		seq := uint64(len(events) + 1)
		events = append(events,
			placementEvent(seq, Primary, EventAgentTool, map[string]any{"tool_id": id, "phase": "started"}),
			placementEvent(seq+1, Primary, EventAgentTool, map[string]any{"tool_id": id, "phase": "completed"}),
		)
	}
	repository.events["history"] = events
	service := &Service{repository: repository}
	read := func(query HistoryQuery) HistoryPage {
		t.Helper()
		page, err := service.History(t.Context(), "owner", "history", query)
		if err != nil || len(page.Events) != HistoryPageLimit || len(page.AnchorEdges) == 0 {
			t.Fatalf("bad page: %d events, %d edges, %v", len(page.Events), len(page.AnchorEdges), err)
		}
		return page
	}
	latest := read(HistoryQuery{})
	for i, data := range latest.Events {
		var event placedHistoryEvent
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatal(err)
		}
		part := anchorplacement.ToolStart
		if i%2 == 1 {
			part = anchorplacement.ToolResult
		}
		pos := event.Placement
		if pos.AnchorSeq != 0 || pos.Part != anchorplacement.Continuation || pos.ChildPart != part ||
			pos.Inherited != anchorplacement.TurnEdge || pos.InheritedBefore != latest.NextBefore-1 {
			t.Fatalf("event %d did not inherit from its page boundary: %+v", event.Seq, pos)
		}
	}
	older := read(HistoryQuery{Before: &latest.NextBefore})
	if edge := older.AnchorEdges[0]; edge.Role != Primary || edge.Kind != anchorplacement.TurnEdge ||
		edge.AnchorSeq != 2 || edge.AnchorKind != anchorplacement.TextAnchor || edge.Scope == nil || *edge.Scope != events[1].AnchorEvent().Turn {
		t.Fatalf("preceding page has no exact outgoing anchor: %+v", edge)
	}
}

func TestHistoryInheritedEdgeFollowsTheOldestEventAfterByteTrimming(t *testing.T) {
	large := placementEvent(200, Primary, EventAgentTool, map[string]any{
		"tool_id": "large", "phase": "started", "input": strings.Repeat("<", historyPageBytes/4),
	})
	previous := placementEvent(199, Primary, EventAgentTool, map[string]any{"tool_id": "previous", "phase": "started"})
	page, err := historyPage(HistoryWindow{Events: []Event{large, previous}, PublishedThrough: 200, Floor: 198}, HistoryQuery{})
	if err != nil || len(page.Events) != 1 || page.NextBefore != 200 || !page.HasMore {
		t.Fatalf("byte-trimmed page: events=%d next=%d more=%v error=%v", len(page.Events), page.NextBefore, page.HasMore, err)
	}
	assertHistoryPlacement(t, page, []anchorplacement.HistoryPlacement{{
		Part: anchorplacement.Continuation, Inherited: anchorplacement.TurnEdge, InheritedBefore: 199,
		ChildPart: anchorplacement.ToolStart, ToolStartSeq: 200,
	}})
}

func TestHistoryPlacementMatchesWebReference(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/agent-feed-reference.json")
	if err != nil {
		t.Fatal(err)
	}
	type entry struct {
		Event
		ConversationID string                           `json:"conversation_id"`
		Placement      anchorplacement.HistoryPlacement `json:"placement"`
	}
	var fixture struct{ Pair, Solo []entry }
	if err := json.Unmarshal(raw, &fixture); err != nil || len(fixture.Pair) == 0 || len(fixture.Solo) == 0 {
		t.Fatalf("web reference: %v", err)
	}
	for name, story := range map[string][]entry{"pair": fixture.Pair, "solo": fixture.Solo} {
		events := make([]Event, 0, len(story))
		for _, line := range story {
			event := line.Event
			event.ConversationID = line.ConversationID
			events = append(events, event)
		}
		after := uint64(0)
		positions := historyPlacements(HistoryWindow{Events: events}, HistoryQuery{After: &after})
		for _, line := range story {
			if got := positions[line.Seq].Placement; got != line.Placement {
				want, _ := json.Marshal(got)
				t.Errorf("%s/%d use %s", name, line.Seq, want)
			}
		}
	}
}

func assertHistoryPlacement(t *testing.T, page HistoryPage, want []anchorplacement.HistoryPlacement) {
	t.Helper()
	if len(page.Events) != len(want) {
		t.Fatalf("got %d events, want %d", len(page.Events), len(want))
	}
	for i, raw := range page.Events {
		var event placedHistoryEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		// The invocation reference is checked across windows below. These
		// cases check which root and start sequence the window can prove.
		event.Placement.ToolInvocationRef = ""
		if event.Placement != want[i] {
			t.Fatalf("seq %d: got %+v, want %+v", event.Seq, event.Placement, want[i])
		}
	}
}

func TestHistoryToolInvocationReferenceSurvivesTheLookbehindCut(t *testing.T) {
	repository := newMemoryRepository()
	repository.pairs["history"] = Conversation{ID: "history", OwnerID: "owner"}
	start := placementEvent(2, Primary, EventAgentTool, map[string]any{"phase": "started", "tool_id": "reused"})
	events := []Event{placementEvent(1, Primary, EventAgentText, map[string]any{"text": "anchor"}), start}
	for range historyContextLimit + 1 {
		seq := uint64(len(events) + 1)
		events = append(events, placementEvent(seq, Primary, EventAgentContext, nil))
	}
	checkpoint := uint64(len(events))
	result := placementEvent(checkpoint+1, Primary, EventAgentTool, map[string]any{"phase": "completed", "tool_id": "reused"})
	other := result
	other.Seq++
	other.ExecutionID, other.Generation = "other-execution", 2
	repository.events["history"] = append(events, result, other)
	service := &Service{repository: repository}
	read := func(after uint64, index int) HistoryPage {
		t.Helper()
		page, err := service.History(t.Context(), "owner", "history", HistoryQuery{After: &after})
		if err != nil || len(page.Events) <= index {
			t.Fatalf("history after %d: %v", after, err)
		}
		return page
	}
	placementAt := func(page HistoryPage, index int) anchorplacement.HistoryPlacement {
		t.Helper()
		var wire placedHistoryEvent
		if err := json.Unmarshal(page.Events[index], &wire); err != nil {
			t.Fatal(err)
		}
		return wire.Placement
	}
	first := placementAt(read(0, 1), 1)
	tail := read(checkpoint, 1)
	last, foreign := placementAt(tail, 0), placementAt(tail, 1)
	if first.ToolStartSeq != start.Seq || len(first.ToolInvocationRef) != 64 ||
		last.Part != anchorplacement.Continuation || last.ToolStartSeq != 0 || last.ToolInvocationRef != first.ToolInvocationRef ||
		foreign.ToolInvocationRef == "" || foreign.ToolInvocationRef == first.ToolInvocationRef {
		t.Fatalf("start=%+v result=%+v other=%+v", first, last, foreign)
	}
}

func TestHistoryPlacementKeepsNewerTurnAfterAnOldCompletionAndExit(t *testing.T) {
	events := []Event{
		placementEvent(1, Primary, EventAgentReasoning, map[string]any{"text": "old anchor"}),
		placementEvent(2, Primary, EventAgentTool, map[string]any{"phase": "started", "tool_id": "old"}),
		placementEvent(3, Primary, EventAgentTurn, map[string]any{"phase": "started"}),
		placementEvent(4, Primary, EventAgentText, map[string]any{"text": "new reply"}),
		placementEvent(5, Primary, EventAgentTool, map[string]any{"phase": "completed", "tool_id": "old"}),
		placementEvent(6, Primary, EventAgentStatus, map[string]any{"state": "exited"}),
		placementEvent(7, Primary, EventAgentTool, map[string]any{"phase": "started", "tool_id": "new"}),
		placementEvent(8, Primary, EventAgentTurn, map[string]any{"phase": "completed", "status": "completed"}),
		placementEvent(9, Primary, EventAgentTurn, map[string]any{"phase": "completed", "status": "completed"}),
	}
	for _, i := range []int{2, 3, 6, 8} {
		events[i].TurnID, events[i].ExecutionID, events[i].Generation = "next-turn", "next-execution", 2
	}
	after := uint64(4)
	page, err := historyPage(HistoryWindow{
		Context: []Event{events[3], events[2], events[1], events[0]},
		Events:  events[4:], PublishedThrough: 9,
	}, HistoryQuery{After: &after})
	if err != nil {
		t.Fatal(err)
	}
	assertHistoryPlacement(t, page, []anchorplacement.HistoryPlacement{
		{AnchorSeq: 1, AnchorKind: anchorplacement.ThinkingAnchor, Part: anchorplacement.ToolResult, ToolStartSeq: 2},
		{AnchorSeq: 6, AnchorKind: anchorplacement.Standalone, Part: anchorplacement.Root},
		{AnchorSeq: 4, AnchorKind: anchorplacement.TextAnchor, Part: anchorplacement.ToolStart, ToolStartSeq: 7},
		{AnchorSeq: 8, AnchorKind: anchorplacement.Standalone, Part: anchorplacement.Root},
		{AnchorSeq: 4, AnchorKind: anchorplacement.TextAnchor, Part: anchorplacement.Outcome},
	})
}

func TestHistoryPlacementKeepsThePeerMessageAsARoot(t *testing.T) {
	events := []Event{
		placementEvent(1, Peer, EventAgentReasoning, map[string]any{"text": "older Thinking"}),
		placementEvent(2, Peer, EventMessage, map[string]any{"from": "peer", "to": "primary", "text": "substantive message"}),
		placementEvent(3, Peer, EventAgentText, map[string]any{"text": "peer reply"}),
		placementEvent(4, Peer, EventAgentTool, map[string]any{"phase": "started", "tool_id": "peer tool"}),
	}
	page, err := historyPage(HistoryWindow{
		Events: []Event{events[3], events[2], events[1], events[0]}, PublishedThrough: 4,
	}, HistoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	assertHistoryPlacement(t, page, []anchorplacement.HistoryPlacement{
		{AnchorSeq: 1, AnchorKind: anchorplacement.ThinkingAnchor, Part: anchorplacement.Root},
		{AnchorSeq: 2, AnchorKind: anchorplacement.TextAnchor, Part: anchorplacement.TextPart},
		{AnchorSeq: 2, AnchorKind: anchorplacement.TextAnchor, Part: anchorplacement.TextPart},
		{AnchorSeq: 2, AnchorKind: anchorplacement.TextAnchor, Part: anchorplacement.ToolStart, ToolStartSeq: 4},
	})
}
