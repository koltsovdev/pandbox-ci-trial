package tools

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestClaudeProbeHomeCleanupReachesTheWorkerLog(t *testing.T) {
	artifact := Artifact{BuildKey: strings.Repeat("a", 64), Generation: 3, Claimant: "worker-1", Image: "sha256:" + strings.Repeat("b", 64), Platform: "linux/amd64", Version: "2.1.337"}
	for _, tc := range []struct {
		name                 string
		check                string
		level, cleanup, code string
		outcome              string
		stopped              float64
	}{
		{"failed", `"probe_home_cleanup":"failed","probe_home_cleanup_code":"ENOTEMPTY","probe_home_stopped_processes":2`, "WARN", "failed", "ENOTEMPTY", "failed", 2},
		{"removed", `"probe_home_cleanup":"removed","probe_home_stopped_processes":1`, "INFO", "removed", "", "completed", 1},
		{"unreported", `"probe_home_cleanup":""`, "INFO", "unreported", "", "unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			output := `[{"id":"process-profile","component":"Process profile","status":"verified"},` +
				`{"id":"installed:claude","component":"claude","version":"2.1.337","command":"claude","backend":"npm","status":"verified",` + tc.check + `}]`
			logClaudeProbeHomeCleanup(t.Context(), artifact, []byte(output))
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(lines) != 1 {
				t.Fatalf("want one cleanup record, got %q", logs.String())
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
				t.Fatal(err)
			}
			if record["level"] != tc.level || record["event"] != "claude_probe_home_cleanup" || record["outcome"] != tc.outcome ||
				record["probe_home_cleanup"] != tc.cleanup || record["probe_home_stopped_processes"] != tc.stopped ||
				record["artifact_key"] != artifact.BuildKey || record["claude_version"] != "2.1.337" {
				t.Fatalf("unexpected record %v", record)
			}
			if code, present := record["reason_code"]; (tc.code == "" && present) || (tc.code != "" && code != tc.code) {
				t.Fatalf("unexpected reason_code in %v", record)
			}
		})
	}
}

func TestClaudeProbeHomeCleanupIgnoresOtherChecks(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	// A failed Claude check reports its own cause; there is no accepted verdict to annotate.
	logClaudeProbeHomeCleanup(t.Context(), Artifact{}, []byte(`[{"id":"installed:claude","status":"failed","probe_home_cleanup":"failed"},{"id":"installed:codex","status":"verified"}]`))
	logClaudeProbeHomeCleanup(t.Context(), Artifact{}, []byte(`not json`))
	if logs.Len() != 0 {
		t.Fatalf("unexpected records %q", logs.String())
	}
}
