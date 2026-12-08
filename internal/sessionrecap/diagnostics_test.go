package sessionrecap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type recapDiagnosticsRepo struct {
	recapRepo
	bindErr, guardErr, saveErr error
	guardSkipped, reject       bool
	rejectedTab                *terminal.Record
}

func (r *recapDiagnosticsRepo) ListTerminals(ctx context.Context, id string) ([]terminal.Record, error) {
	if r.bindErr != nil {
		return nil, r.bindErr
	}
	if r.rejectedTab != nil {
		return []terminal.Record{r.terminal, *r.rejectedTab}, nil
	}
	return r.recapRepo.ListTerminals(ctx, id)
}

func (r *recapDiagnosticsRepo) SaveSessionRecap(ctx context.Context, s session.Record, tab *terminal.Record, value *recap.Record) (bool, error) {
	if r.reject || r.saveErr != nil || (tab != nil && r.rejectedTab != nil && tab.ID == r.rejectedTab.ID) {
		return false, r.saveErr
	}
	return r.recapRepo.SaveSessionRecap(ctx, s, tab, value)
}

func TestRecapReportsPartiallySavedTargets(t *testing.T) {
	now := time.Now()
	tab := terminal.Record{ID: "tab", State: terminal.StateRunning, LaunchKind: "codex", Agent: &terminal.AgentMetadata{Kind: "codex", Binding: fixtureThread}}
	rejected := tab
	rejected.ID = "rebound-tab"
	r := &recapDiagnosticsRepo{recapRepo: recapRepo{
		sandbox:  session.Record{ID: "sandbox", OwnerID: "owner", RuntimeReachable: true, Status: session.StateReady},
		terminal: tab,
	}, rejectedTab: &rejected}
	var output bytes.Buffer
	w := &Worker{Repository: r, Logger: slog.New(slog.NewJSONHandler(&output, nil)), Now: func() time.Time { return now }}
	w.readHistory = func(context.Context, session.Record, []string) ([]recap.Source, error) {
		return []recap.Source{{ThreadID: fixtureThread, Completed: 1, History: "PRIVATE_HISTORY", LastEvent: now, Revision: "r1"}}, nil
	}
	w.generateSummary = func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
		return "PRIVATE_SUMMARY", nil
	}
	w.Scan(t.Context(), r.sandbox.OwnerID)
	events := recapLogRecords(t, &output)
	assertRecapStages(t, events, "bind:bound", "read:history_read", "generate:generated", "publish:partially_saved")
	publication := events[len(events)-1]
	if r.saves != 1 || publication["saved_targets"] != float64(1) || publication["rejected_targets"] != float64(1) {
		t.Fatalf("saved %d targets, publication = %+v", r.saves, publication)
	}
}

func (r *recapDiagnosticsRepo) BeginRecapGeneration(ctx context.Context, _ session.Record, _ []*terminal.Record) (context.Context, func(), error) {
	if r.guardErr != nil || r.guardSkipped {
		return nil, nil, r.guardErr
	}
	return ctx, func() {}, nil
}

func TestRecapReportsSafeStageOutcomesAndBoundsRepeatedMisses(t *testing.T) {
	for _, test := range []struct {
		name    string
		stages  []string
		repeats bool
	}{
		{"no_binding", []string{"bind:no_binding"}, false},
		{"binding_failed", []string{"bind:binding_failed"}, true},
		{"history_read_failed", []string{"bind:bound", "read:history_read_failed"}, true},
		{"no_history", []string{"bind:bound", "read:no_history"}, false},
		{"generation_guard_failed", []string{"bind:bound", "read:history_read", "generate:generation_guard_failed"}, false},
		{"generation_guard_skipped", nil, false},
		{"generation_unavailable", []string{"bind:bound", "read:history_read", "generate:generation_unavailable"}, false},
		{"source_check_failed", []string{"bind:bound", "read:history_read", "generate:generated", "publish:source_check_failed"}, false},
		{"source_changed", []string{"bind:bound", "read:history_read", "generate:generated", "publish:source_changed"}, false},
		{"stale_rejected", []string{"bind:bound", "read:history_read", "generate:generated", "publish:stale_rejected"}, false},
		{"save_failed", []string{"bind:bound", "read:history_read", "generate:generated", "publish:save_failed"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now()
			private := errors.New("PRIVATE_ERROR_OUTPUT")
			r := &recapDiagnosticsRepo{recapRepo: recapRepo{
				sandbox:  session.Record{ID: "sandbox", OwnerID: "owner", RuntimeReachable: true, Status: session.StateReady},
				terminal: terminal.Record{ID: "tab", State: terminal.StateRunning, LaunchKind: "codex", Agent: &terminal.AgentMetadata{Kind: "codex", Binding: fixtureThread}},
			}}
			source := recap.Source{ThreadID: fixtureThread, Completed: 1, History: "PRIVATE_HISTORY", LastEvent: now, Revision: "r1"}
			switch test.name {
			case "no_binding":
				r.terminal.Agent = nil
			case "binding_failed":
				r.bindErr = private
			case "generation_guard_failed":
				r.guardErr = private
			case "generation_guard_skipped":
				r.guardSkipped = true
			case "stale_rejected":
				r.reject = true
			case "save_failed":
				r.saveErr = private
			}
			var output bytes.Buffer
			w := &Worker{Repository: r, Logger: slog.New(slog.NewJSONHandler(&output, nil)), Now: func() time.Time { return now }}
			reads := 0
			historyMissing := test.name == "no_history"
			w.readHistory = func(context.Context, session.Record, []string) ([]recap.Source, error) {
				reads++
				if test.name == "history_read_failed" || reads == 2 && test.name == "source_check_failed" {
					return nil, private
				}
				if historyMissing {
					return nil, nil
				}
				return []recap.Source{source}, nil
			}
			w.generateSummary = func(context.Context, session.Record, recap.Source, *recap.Record) (string, error) {
				if test.name == "generation_unavailable" {
					return "", private
				}
				if test.name == "source_changed" {
					source.Revision = "r2"
				}
				return "PRIVATE_SUMMARY", nil
			}
			w.Scan(t.Context(), r.sandbox.OwnerID)
			w.Scan(t.Context(), r.sandbox.OwnerID)
			events := recapLogRecords(t, &output)
			assertRecapStages(t, events, test.stages...)
			if r.saves != 0 {
				t.Fatalf("unexpected saved recap: %d", r.saves)
			}
			if test.repeats {
				output.Reset()
				now = now.Add(time.Minute)
				w.Scan(t.Context(), r.sandbox.OwnerID)
				later := recapLogRecords(t, &output)
				assertRecapStages(t, later, test.stages...)
				if events[0]["recap_attempt_id"] == later[0]["recap_attempt_id"] {
					t.Fatal("a new observation reused the attempt ID")
				}
			}
			if test.name == "no_binding" || test.name == "no_history" {
				output.Reset()
				now = now.Add(24 * time.Hour)
				w.Scan(t.Context(), r.sandbox.OwnerID)
				if output.Len() != 0 {
					t.Fatalf("unchanged miss should stay quiet: %s", &output)
				}
				r.terminal.Agent = &terminal.AgentMetadata{Kind: "codex", Binding: fixtureThread}
				historyMissing, source.Completed = false, 0
				w.Scan(t.Context(), r.sandbox.OwnerID)
				if output.Len() != 0 {
					t.Fatalf("a complete read without a due turn should stay quiet: %s", &output)
				}
				if test.name == "no_binding" {
					r.terminal.Agent = nil
				} else {
					historyMissing = true
				}
				w.Scan(t.Context(), r.sandbox.OwnerID)
				later := recapLogRecords(t, &output)
				assertRecapStages(t, later, test.stages...)
				if events[0]["recap_attempt_id"] == later[0]["recap_attempt_id"] {
					t.Fatal("a miss after recovery reused the attempt ID")
				}
			}
		})
	}
}

func recapLogRecords(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	raw := strings.TrimSpace(output.String())
	for _, private := range []string{"PRIVATE_", "Fix login", "Login fixed", fixtureThread} {
		if strings.Contains(raw, private) {
			t.Fatalf("history, binding, or recap leaked into stdout: %s", raw)
		}
	}
	if raw == "" {
		return nil
	}
	var entries []map[string]any
	for _, line := range strings.Split(raw, "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	return entries
}

func assertRecapStages(t *testing.T, entries []map[string]any, want ...string) {
	t.Helper()
	var got []string
	for _, entry := range entries {
		stage, _ := entry["stage"].(string)
		outcome, _ := entry["outcome"].(string)
		attempt, _ := entry["recap_attempt_id"].(string)
		duration, timed := entry["duration_ms"].(float64)
		if entry["event"] != "session_recap_refresh" || entry["session_id"] == "" || attempt == "" ||
			attempt != entries[0]["recap_attempt_id"] || !timed || duration < 0 {
			t.Fatalf("invalid recap diagnostics: %v", entry)
		}
		got = append(got, stage+":"+outcome)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("stages = %v, want %v", got, want)
	}
}
