package conversation

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// updateShortGolden rewrites testdata/shortview.golden.json. The golden file
// was written by the release before full events were stored: the stream's
// view of every recorded row must stay byte for byte what that release served.
var updateShortGolden = flag.Bool("update-short-golden", false, "rewrite testdata/shortview.golden.json")

// shortViewRows are the stdout rows pushed to a pair: the recorded
// black-box rows, then rows whose fields exceed every bound of the short view
// (multi-byte text at the cut points included).
func shortViewRows(t *testing.T) map[Role][]string {
	t.Helper()
	rows := map[Role][]string{}
	for _, name := range []string{"blackbox-claude-write", "blackbox-claude-edit", "blackbox-claude-subagent", "blackbox-claude-subagent-fg"} {
		for _, row := range loadProtocol(t, name) {
			if row.out() && (row.str("type") == "assistant" || row.str("type") == "user") {
				rows[Primary] = append(rows[Primary], string(row.raw))
			}
		}
	}
	for _, name := range []string{"blackbox-codex-file", "blackbox-codex-agent", "blackbox-codex-dyn", "blackbox-codex-dynerr", "blackbox-codex-shell"} {
		for _, row := range loadProtocol(t, name) {
			method := row.str("method")
			if row.out() && (method == "item/started" || method == "item/completed") {
				rows[Peer] = append(rows[Peer], string(row.raw))
			}
		}
	}
	long := func(unit string, n int) string { return strings.Repeat(unit, n) }
	marshal := func(v any) string {
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	claudeRow := func(kind string, content []any) string {
		return marshal(map[string]any{"type": kind, "session_id": "SESSION", "parent_tool_use_id": nil, "uuid": "u-" + kind,
			"timestamp": "2026-11-12T21:20:23.330Z", "message": map[string]any{"role": kind, "content": content}})
	}
	rows[Primary] = append(rows[Primary],
		claudeRow("assistant", []any{map[string]any{"type": "text", "text": "a" + long("ü", 30_001)}}),
		claudeRow("assistant", []any{map[string]any{"type": "tool_use", "id": "toolu_long", "name": "Bash",
			"input": map[string]any{"command": "x" + long("é", 600), "description": "long"}}}),
		claudeRow("user", []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_long", "content": "y" + long("ж", 2_500)}}),
		claudeRow("assistant", []any{map[string]any{"type": "tool_use", "id": "toolu_obj", "name": "Probe" + long("n", 300),
			"input": map[string]any{"other": long("€", 500)}}}),
		claudeRow("user", []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_obj", "is_error": true,
			"content": []any{map[string]any{"type": "text", "text": long("t", 3_000)}, map[string]any{"type": "text", "text": long("ß", 1_000)}}}}),
	)
	codexItem := func(method string, item map[string]any) string {
		return marshal(map[string]any{"method": method, "params": map[string]any{"threadId": "THREAD", "turnId": "turn-long", "item": item}})
	}
	rows[Peer] = append(rows[Peer],
		codexItem("item/completed", map[string]any{"type": "agentMessage", "id": "m-long", "text": long("я", 31_000)}),
		codexItem("item/started", map[string]any{"type": "commandExecution", "id": "c-long", "command": "z" + long("ö", 700), "status": "inProgress"}),
		codexItem("item/completed", map[string]any{"type": "commandExecution", "id": "c-long", "command": "z" + long("ö", 700), "status": "completed",
			"aggregatedOutput": long("o", 3_999) + long("ü", 50), "exitCode": 0}),
		codexItem("item/completed", map[string]any{"type": "mcpToolCall", "id": "mcp-long", "server": "s", "tool": "t", "status": "completed",
			"arguments": map[string]any{"q": long("q", 1_200)}, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": long("r", 4_100)}}}}),
	)
	return rows
}

// shortViewWire returns the stream's view of the tool and text events the
// rows produced, without the fields that depend on the harness run.
func shortViewWire(t *testing.T) []byte {
	t.Helper()
	h := newHarness(t, "claude", "codex")
	conversations := map[Role]string{Primary: h.snapshot().View(Primary).ConversationID, Peer: h.snapshot().View(Peer).ConversationID}
	for _, role := range []Role{Primary, Peer} {
		id := h.executionOf(role)
		for _, line := range shortViewRows(t)[role] {
			line = strings.NewReplacer("SESSION", conversations[role], "THREAD", conversations[role]).Replace(line)
			var fields map[string]any
			if err := json.Unmarshal([]byte(line), &fields); err != nil {
				t.Fatal(err)
			}
			if role == Primary {
				fields["session_id"] = conversations[role]
			} else if params, ok := fields["params"].(map[string]any); ok {
				params["threadId"] = conversations[role]
			}
			rewritten, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			h.executions.push(id, "stdout", string(rewritten)+"\n")
		}
	}
	// The last row of each participant is applied after all its others.
	h.eventually("rows applied", func() bool {
		done := 0
		for _, e := range h.eventsOf(EventAgentTool) {
			if e.Data["phase"] == "completed" && (e.Data["tool_id"] == "toolu_obj" || e.Data["tool_id"] == "mcp-long") {
				done++
			}
		}
		return done == 2
	})
	var out []map[string]any
	for _, e := range h.events() {
		if e.Type != EventAgentText && e.Type != EventAgentTool {
			continue
		}
		encoded, err := json.Marshal(e.Wire())
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(encoded, &wire); err != nil {
			t.Fatal(err)
		}
		// Compare the previous release's fields and cuts. Author selection
		// is additive and checked separately after a BSON round trip.
		delete(wire["data"].(map[string]any), "author_selection")
		for _, volatile := range []string{"seq", "at", "conversation_id", "execution_id", "turn_id", "generation"} {
			delete(wire, volatile)
		}
		out = append(out, wire)
	}
	// The participants' rows are applied concurrently: each one's events
	// keep their order, the primary's first.
	slices.SortStableFunc(out, func(a, b map[string]any) int { return strings.Compare(a["agent"].(string), b["agent"].(string)) })
	encoded, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return append(encoded, '\n')
}

// TestShortViewMatchesThePreviousRelease: the stream serves every existing
// event type of these rows with the same legacy fields, values and cuts as
// the release that stored only short events.
func TestShortViewMatchesThePreviousRelease(t *testing.T) {
	got := shortViewWire(t)
	path := filepath.Join("testdata", "shortview.golden.json")
	if *updateShortGolden {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("short view differs from the previous release:\n%s", firstDifference(want, got))
	}
}

func firstDifference(want, got []byte) string {
	wantLines, gotLines := strings.Split(string(want), "\n"), strings.Split(string(got), "\n")
	for i := 0; i < len(wantLines) || i < len(gotLines); i++ {
		var w, g string
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if w != g {
			return "line " + strconv.Itoa(i+1) + "\nwant: " + clip(w) + "\ngot:  " + clip(g)
		}
	}
	return "equal"
}

func clip(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}
