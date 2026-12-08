package conversation

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Item 4 and 5: the snapshot names what the current process runs with,
// field by field confirmed by the provider or taken from the spec, for which
// generation; and when that process started with which CLI version. The
// requested spec stays agent; a last turn is never the current selection.
func TestSnapshotNamesTheRunningSelectionAndProcess(t *testing.T) {
	started := time.Date(2026, 11, 6, 10, 0, 1, 0, time.UTC)
	h := usageHarness(t, agents.Codex, func(f *fakeExecutions) {
		f.startedAt = &started
		f.reported = map[string]any{"model": "gpt-confirmed", "serviceTier": nil}
	})
	h.sandboxes.mu.Lock()
	h.sandboxes.tools = []session.Tool{{Name: agents.Codex, Version: "0.167.0"}}
	h.sandboxes.mu.Unlock()
	h.startPrimary()
	snapshot := h.primarySnapshot()
	spec := h.pair.Participants[0].Spec
	selection := snapshot.Selection
	if selection == nil || selection.Generation != 1 || selection.ExecutionID != snapshot.ExecutionID || selection.Model != "gpt-confirmed" ||
		selection.Effort != spec.Effort || selection.ServiceTier != "" || !slices.Equal(selection.Confirmed, []string{"model", "service_tier"}) {
		t.Fatalf("selection = %+v", selection)
	}
	if snapshot.Agent != spec {
		t.Fatalf("agent = %+v, want the requested %+v", snapshot.Agent, spec)
	}
	process := snapshot.Process
	if process == nil || process.Generation != 1 || process.ExecutionID != snapshot.ExecutionID || process.CLIVersion != "0.167.0" ||
		process.StartedAt == nil || !process.StartedAt.Equal(started) {
		t.Fatalf("process = %+v", process)
	}
	h.userTurn("one")
	h.idleStop()
	snapshot = h.primarySnapshot()
	if snapshot.Selection != nil || snapshot.Process != nil {
		t.Fatalf("an idle participant runs nothing: %+v %+v", snapshot.Selection, snapshot.Process)
	}
	if snapshot.LastTurn == nil || snapshot.LastTurn.Selection.Model != "gpt-confirmed" {
		t.Fatalf("last turn = %+v", snapshot.LastTurn)
	}
}

// Review of 1367 (P2-5): the snapshot and Get name a selection and a process
// only while one runs: an execution whose process has not ended. Not for a
// participant whose state runs but whose process ended (it waits for what
// that process left, Retiring), nor for one waiting for room without an
// execution; a live process in its handshake has both.
func TestSnapshotNamesAProcessOnlyWhileOneRuns(t *testing.T) {
	check := func(t *testing.T, h *harness, want bool) {
		t.Helper()
		snapshot := h.primarySnapshot()
		got, err := h.service.Get(context.Background(), "owner", h.pair.ID)
		if err != nil {
			t.Fatal(err)
		}
		process := got.Participants[0].Process
		if want {
			if snapshot.Selection == nil || snapshot.Process == nil || process == nil || process.ExecutionID != snapshot.ExecutionID ||
				snapshot.Selection.ExecutionID != snapshot.ExecutionID || snapshot.Selection.Generation != snapshot.Generation {
				t.Fatalf("selection %+v, process %+v, Get %+v", snapshot.Selection, snapshot.Process, process)
			}
			return
		}
		if snapshot.Selection != nil || snapshot.Process != nil || process != nil {
			t.Fatalf("state %s, execution %q: selection %+v, process %+v, Get %+v", snapshot.State, snapshot.ExecutionID, snapshot.Selection, snapshot.Process, process)
		}
	}
	t.Run("ended and retiring", func(t *testing.T) {
		h := usageHarness(t, agents.Codex, func(f *fakeExecutions) { f.retainResources = true })
		id := h.startPrimary()
		h.executions.end(id, 1)
		h.eventually("retiring", func() bool {
			stored := h.storedParticipant(Primary)
			return stored.ProcessEnded && len(stored.Retiring) > 0
		})
		if stored := h.storedParticipant(Primary); !stored.running() || stored.ExecutionID == "" {
			t.Fatalf("participant = %+v", stored)
		}
		check(t, h, false)
	})
	t.Run("waiting for room", func(t *testing.T) {
		h := usageHarness(t, agents.Codex, nil)
		id := h.startPrimary()
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.runtimeFull = "resource_capacity_exhausted" })
		h.executions.end(id, 1)
		h.eventually("waiting", func() bool {
			stored := h.storedParticipant(Primary)
			return stored.Wait != nil && stored.Wait.Cause == waitCapacity
		})
		if stored := h.storedParticipant(Primary); !stored.running() || stored.ExecutionID != "" || stored.Generation == 0 {
			t.Fatalf("participant = %+v", stored)
		}
		check(t, h, false)
	})
	t.Run("in its handshake", func(t *testing.T) {
		h := usageHarness(t, agents.Codex, func(f *fakeExecutions) { f.silent = map[string]bool{"initialize": true} })
		h.startParticipants()
		h.eventually("starting", func() bool {
			stored := h.storedParticipant(Primary)
			return stored.State == AgentStarting && stored.ExecutionID != ""
		})
		check(t, h, true)
	})
}

// Coordinator (P3): a provider failure is at most 2000 bytes in the
// agent.turn event and in last_turn (maxLength 2000), its cut mark
// included, cut on a rune boundary; one that fits is unchanged. Through
// the provider's result row, the parser, normalized and closeTurn.
func TestTurnFailureFitsItsLimitWithTheCutMark(t *testing.T) {
	for _, c := range []struct {
		name, text, want string
	}{
		{"ascii of 2000 bytes", strings.Repeat("a", 2000), strings.Repeat("a", 2000)},
		{"ascii of 2001 bytes", strings.Repeat("a", 2001), strings.Repeat("a", 1997) + "…"},
		{"multibyte of 2000 bytes", strings.Repeat("я", 1000), strings.Repeat("я", 1000)},
		{"multibyte cut inside a rune", strings.Repeat("a", 1996) + strings.Repeat("я", 10), strings.Repeat("a", 1996) + "…"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := usageHarness(t, agents.Claude, nil)
			id := h.startPrimary()
			h.holdTurns(Primary)
			if _, err := h.send(freshKey(), Primary, "one"); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
			h.executions.mu.Lock()
			p := h.executions.processes[id]
			var end map[string]any
			_ = json.Unmarshal([]byte(p.claudeEnd), &end)
			end["is_error"], end["result"] = true, c.text
			encoded, _ := json.Marshal(end)
			p.claudeEnd = string(encoded) + "\n"
			h.executions.mu.Unlock()
			h.releaseClaudeTurn(id)
			h.eventually("turn ended", func() bool { return len(h.completedTurns()) == 1 })
			// The stream serves the bounded failure; the stored event keeps
			// the provider's text whole.
			stored := h.completedTurns()[0]
			if whole, _ := stored.Data["failure"].(string); whole != c.text {
				t.Fatalf("stored failure: %d bytes, want the whole %d", len(whole), len(c.text))
			}
			event, _ := stored.Wire().Data["failure"].(string)
			last := h.primarySnapshot().LastTurn
			for what, got := range map[string]string{"event": event, "last turn": last.Failure} {
				if got != c.want || len(got) > failureTextLimit || !utf8.ValidString(got) {
					t.Fatalf("%s failure: %d bytes, valid %v, want %d bytes", what, len(got), utf8.ValidString(got), len(c.want))
				}
			}
			if last.Status != "failed" {
				t.Fatalf("last turn = %+v", last)
			}
		})
	}
}
