package conversation

import (
	"testing"
)

// Replay the observations in their recorded order through the runner.
// h.snapshot reads Service.Get, the state used for GET /conversations/{id}.
func TestMobileContextAfterRecordedCompactions(t *testing.T) {
	for _, tc := range []struct {
		name        string
		used, limit int64
		completions int
	}{
		{"codex-compact", 6038, 258400, 1},
		{"codex-step3-compact-order", 6040, 258400, 3},
		{"codex-step3-compact-during-turn", 6042, 258400, 1},
		{"codex-step3-compact-twice", 6040, 258400, 1},
		{"claude-step3-compact-next-idle", 12, 200000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent, parser := "codex", parseCodex
			rows := loadProtocol(t, tc.name)
			var observations []observation
			if tc.name == "claude-step3-compact-next-idle" {
				agent, parser = "claude", parseClaude
				// Claude's transcript is stdout. Replay its separate runtime
				// metadata channel too. The assistant's request in row 6 has
				// 12 input tokens and the result in row 7 confirms the window.
				message := rows[5].fields["message"].(map[string]any)
				usage := message["usage"].(map[string]any)
				modelUsage := rows[6].fields["modelUsage"].(map[string]any)[message["model"].(string)].(map[string]any)
				if usage["input_tokens"] != float64(tc.used) || modelUsage["contextWindow"] != float64(tc.limit) {
					t.Fatal("recording changed")
				}
				observations = parseClaudeMetadata([]byte(`{"type":"context","context":{"model":"claude-sonnet-4-5","used":12,"window":200000,"threshold":200000,"percentage_base":"threshold","limit":200000,"percentage":0}}`))
				rows = rows[7:]
			}
			h := newSoloHarness(t, agent)
			completed := 0
			for _, o := range append(observations, observeAll(rows, parser, 0)...) {
				if o.kind != obsContext && o.kind != obsCompact {
					continue
				}
				// The recording belongs to the harness participant, whose native
				// thread ID is different from the one in the capture.
				o.source = ""
				h.onRunner(func(r *runner) { r.observe(Primary, o) })
				if o.kind != obsCompact || o.compact.Phase != compactCompleted {
					continue
				}
				completed++
				view := h.snapshot().Snapshot().Participants[0].Context
				if view == nil || view.Used != tc.used || view.Limit == nil || *view.Limit != tc.limit {
					t.Fatalf("GET at completion %d: %+v", completed, view)
				}
			}
			if completed != tc.completions || len(h.eventsOf(EventAgentCompact)) != tc.completions {
				t.Fatalf("completed %d, want %d", completed, tc.completions)
			}
		})
	}
}
