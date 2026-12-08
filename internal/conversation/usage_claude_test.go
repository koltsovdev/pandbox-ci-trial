package conversation

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// claudeCosts applies the results of rows (Claude stream-json) to one
// participant, process by process, and returns each result's cost as V1
// counts it: nil when unknown (listed incomplete).
func claudeCosts(t *testing.T, rows [][]byte) []*float64 {
	t.Helper()
	r := &runner{conv: Conversation{Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Claude}, Totals: &UsageTotals{}, Generation: 1}}}}
	a := &r.conv.Participants[0]
	var costs []*float64
	for _, raw := range rows {
		var row struct {
			Process *float64 `json:"process"`
		}
		_ = json.Unmarshal(raw, &row)
		if row.Process != nil {
			a.Generation = int(*row.Process) + 1
		}
		for _, o := range parseClaude(raw) {
			if o.kind != obsTurnCompleted {
				continue
			}
			usage, incomplete := r.turnUsage(a, o.turn, true, false)
			var cost *float64
			if usage != nil && usage.CostUSD != nil {
				cost = usage.CostUSD
			}
			for _, m := range incomplete {
				if m == metricCost && cost != nil {
					t.Fatalf("cost %v listed incomplete", *cost)
				}
			}
			costs = append(costs, cost)
		}
	}
	return costs
}

func costText(costs []*float64) string {
	text := ""
	for _, cost := range costs {
		if cost == nil {
			text += " unknown"
		} else {
			text += fmt.Sprintf(" %.6f", *cost)
		}
	}
	return text
}

// Coordinator, question 6: Claude reports {} as the cost of a result
// (model_usage_since_last_result) for a compaction that did nothing or was
// refused, and its running cost (total_cost_usd) does not grow then; a
// compaction that ran reports its model's cost. So {} is a measured 0 only
// when the running cost did not grow since the previous result of the
// process. On the recorded wire (claude-step3-compact-*).
func TestClaudeEmptyCostReportOnTheRecordedWire(t *testing.T) {
	for name, want := range map[string]string{
		// A compaction that ran carries its cost (rows 19, 31, 33).
		"claude-step3-compact-next-idle":              " 0.000111 0.000222",
		"claude-step3-compact-behind-user-turn":       " 0.000111 0.000222 0.000222",
		"claude-step3-compact-behind-turn-of-its-own": " 0.000222 0.000222 0.000222",
		// "Not enough messages to compact" (rows 9, 39), a failed summary
		// (row 17), an interrupted compaction (row 19): {} and no growth.
		"claude-step3-compact-short-history": " 0.000000 0.000111 0.000222 0.000000",
		"claude-step3-compact-summary-fails": " 0.000111 0.000000",
		"claude-step3-compact-interrupted":   " 0.000111 0.000000",
	} {
		t.Run(name, func(t *testing.T) {
			var rows [][]byte
			for _, row := range loadProtocol(t, name) {
				if row.out() {
					rows = append(rows, row.raw)
				}
			}
			if got := costText(claudeCosts(t, rows)); got != want {
				t.Fatalf("costs =%s, want%s", got, want)
			}
		})
	}
}

// Everything else stays unknown: {} whose running cost grew or went back, or without a
// running cost; a missing or null report; a model without its cost; the
// first {} of a process whose running cost an earlier one carried.
func TestClaudeCostThatIsNotReportedStaysUnknown(t *testing.T) {
	result := func(process int, modelUsage string, total string) []byte {
		row := fmt.Sprintf(`{"process":%d,"type":"result","subtype":"success","is_error":false,"usage":{"input_tokens":1,"output_tokens":1}`, process)
		if modelUsage != "" {
			row += `,"model_usage_since_last_result":` + modelUsage
		}
		if total != "" {
			row += `,"total_cost_usd":` + total
		}
		return []byte(row + "}")
	}
	paid := `{"claude-sonnet-4-5":{"costUSD":0.5}}`
	for _, c := range []struct {
		name string
		rows [][]byte
		want string
	}{
		{"grew", [][]byte{result(0, paid, "0.5"), result(0, "{}", "0.7")}, " 0.500000 unknown"},
		{"no running cost", [][]byte{result(0, paid, "0.5"), result(0, "{}", "")}, " 0.500000 unknown"},
		{"no running cost before", [][]byte{result(0, paid, ""), result(0, "{}", "0.5")}, " 0.500000 unknown"},
		{"missing", [][]byte{result(0, paid, "0.5"), result(0, "", "0.5")}, " 0.500000 unknown"},
		{"null", [][]byte{result(0, paid, "0.5"), result(0, "null", "0.5")}, " 0.500000 unknown"},
		{"model without its cost", [][]byte{result(0, paid, "0.5"), result(0, `{"claude-sonnet-4-5":{}}`, "0.5")}, " 0.500000 unknown"},
		{"went back", [][]byte{result(0, paid, "0.5"), result(0, "{}", "0.2")}, " 0.500000 unknown"},
		{"carried into a resumed process", [][]byte{result(0, paid, "0.5"), result(1, "{}", "0.5")}, " 0.500000 unknown"},
		{"flat after a measured 0", [][]byte{result(0, paid, "0.5"), result(0, "{}", "0.5"), result(0, "{}", "0.5")}, " 0.500000 0.000000 0.000000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := costText(claudeCosts(t, c.rows)); got != c.want {
				t.Fatalf("costs =%s, want%s", got, c.want)
			}
		})
	}
}

// The measured 0 is in the turn's end, its last turn and the totals, which
// stay exact.
func TestClaudeEmptyCostReportIsAMeasuredZeroOfTheTurn(t *testing.T) {
	h := usageHarness(t, agents.Claude, nil)
	id := h.startPrimary()
	h.userTurn("one") // total_cost_usd 0.01
	h.holdTurns(Primary)
	if _, err := h.send(freshKey(), Primary, "/compact"); err != nil {
		t.Fatal(err)
	}
	h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
	h.executions.mu.Lock()
	p := h.executions.processes[id]
	var end map[string]any
	_ = json.Unmarshal([]byte(p.claudeEnd), &end)
	end["model_usage_since_last_result"], end["total_cost_usd"], end["result"] = map[string]any{}, 0.01, "Not enough messages to compact."
	encoded, _ := json.Marshal(end)
	p.claudeEnd = string(encoded) + "\n"
	h.executions.mu.Unlock()
	h.releaseClaudeTurn(id)
	h.eventually("turn ended", func() bool { return len(h.completedTurns()) == 2 })
	want := map[string]any{metricInput: int64(24), metricCached: int64(300), metricCacheCreation: int64(12), metricOutput: int64(10), metricCost: 0.0}
	turn := h.completedTurns()[1]
	sameUsage(t, "turn end", turn.Data["usage"], want)
	if turn.Data["usage_incomplete"] != nil {
		t.Fatalf("end = %v", turn.Data)
	}
	snapshot := h.primarySnapshot()
	sameUsage(t, "last turn", snapshot.LastTurn.Usage.data(), want)
	totals := claudeSum(2)
	cost := 0.01
	totals.CostUSD = &cost
	sameTotals(t, snapshot.UsageTotals, totals, []string{})
}
