package conversation

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// The turn data a client draws "Done" and status from.

// usageHarness is a one-participant conversation of kind whose provider
// reports usage as recorded (fakeExecutions.codexUsage); configure adjusts
// the fake before the process starts.
func usageHarness(t *testing.T, kind string, configure func(f *fakeExecutions)) *harness {
	t.Helper()
	h := newBareHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.codexUsage = true
		if configure != nil {
			configure(f)
		}
	})
	request := h.createRequest(kind, kind)
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	return h
}

// completedTurns are the agent.turn completed events so far.
func (h *harness) completedTurns() []Event {
	var turns []Event
	for _, event := range h.eventsOf(EventAgentTurn) {
		if event.Data["phase"] == "completed" {
			turns = append(turns, event)
		}
	}
	return turns
}

// userTurn sends a user message to the primary and waits for the end of
// the turn it starts; it returns that end.
func (h *harness) userTurn(text string) Event {
	h.t.Helper()
	before := len(h.completedTurns())
	if _, err := h.send(freshKey(), Primary, text); err != nil {
		h.t.Fatal(err)
	}
	h.eventually("turn completed", func() bool { return len(h.completedTurns()) > before })
	return h.completedTurns()[before]
}

// primarySnapshot is the primary's participant snapshot.
func (h *harness) primarySnapshot() ParticipantSnapshot {
	return h.snapshot().Snapshot().Participants[0]
}

// tokens is a Codex usage of n provider responses of the fake (40 input of
// which 8 cached, 7 output of which 2 reasoning).
func tokens(n int64) map[string]any {
	return map[string]any{metricInput: 40 * n, metricCached: 8 * n, metricOutput: 7 * n, metricReasoning: 2 * n}
}

func usageOf(n int64) Usage { return usageFromData(tokens(n)) }

// claudeResult is the fake Claude result's usage, as reported.
var claudeResult = map[string]any{metricInput: int64(24), metricOutput: int64(10), metricCached: int64(300), metricCacheCreation: int64(12), metricCost: 0.01}

// claudeUsage is n of those results summed.
func claudeSum(n int64) Usage {
	u := usageFromData(claudeResult)
	sum := Usage{}
	for range n {
		for _, m := range metricOrder {
			if u.known(m) {
				sum.add(u, m)
			}
		}
	}
	return sum
}

func sameUsage(t *testing.T, what string, got any, want map[string]any) {
	t.Helper()
	encoded, _ := json.Marshal(got)
	wanted, _ := json.Marshal(want)
	if string(encoded) != string(wanted) {
		t.Fatalf("%s = %s, want %s", what, encoded, wanted)
	}
}

func sameTotals(t *testing.T, got UsageTotals, want Usage, incomplete []string) {
	t.Helper()
	if !reflect.DeepEqual(got.Usage, want) || !slices.Equal(got.Incomplete, incomplete) || got.Incomplete == nil {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(UsageTotals{Usage: want, Incomplete: incomplete})
		t.Fatalf("totals = %s, want %s", g, w)
	}
}

// Scenario 1: Claude's turn end is what it was before the
// result's own usage, unchanged, without usage_incomplete.
func TestClaudeTurnEndIsUnchanged(t *testing.T) {
	h := usageHarness(t, agents.Claude, nil)
	h.startPrimary()
	end := h.userTurn("work")
	if !reflect.DeepEqual(end.Data["usage"], claudeResult) {
		t.Fatalf("usage = %#v, want the result's %#v", end.Data["usage"], claudeResult)
	}
	if _, ok := end.Data["usage_incomplete"]; ok {
		t.Fatalf("usage_incomplete on a complete Claude turn: %v", end.Data)
	}
	snapshot := h.primarySnapshot()
	sameTotals(t, snapshot.UsageTotals, claudeSum(1), []string{})
	if !reflect.DeepEqual(*snapshot.LastTurn.Usage, claudeSum(1)) {
		t.Fatalf("last turn usage = %+v", snapshot.LastTurn.Usage)
	}
}

// Scenario 2 and 5: two turns sum; after an idle stop the next process
// (generation 2) resumes the native conversation and the totals go on. A
// resumed Codex thread repeats its stored sum once under an earlier turn,
// before the next turn's turn/started: right after the thread/resume answer
// or after the turn/start request (a race in codex 0.166 and 0.167 alike,
// probe token_usage_per_response). The repeat confirms the base and adds
// nothing.
func TestUsageTotalsGoOnAcrossIdleAndResume(t *testing.T) {
	for _, c := range []struct {
		name, kind, repeat string
		usage              func(int64) Usage
	}{
		{"claude", agents.Claude, "", claudeSum},
		{"codex repeat after the resume answer", agents.Codex, "", usageOf},
		{"codex repeat after the turn/start request", agents.Codex, "turn_start", usageOf},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := usageHarness(t, c.kind, func(f *fakeExecutions) { f.usageRepeat = c.repeat })
			h.startPrimary()
			h.userTurn("one")
			h.userTurn("two")
			sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(2), []string{})
			h.idleStop()
			resumed := h.userTurn("three")
			snapshot := h.primarySnapshot()
			if snapshot.Generation != 2 || snapshot.LastTurn.Generation != 2 {
				t.Fatalf("generation %d, last turn %+v", snapshot.Generation, snapshot.LastTurn)
			}
			if _, ok := resumed.Data["usage_incomplete"]; ok {
				t.Fatalf("resumed turn incomplete: %v", resumed.Data)
			}
			if !reflect.DeepEqual(*snapshot.LastTurn.Usage, c.usage(1)) {
				t.Fatalf("resumed turn usage = %+v", snapshot.LastTurn.Usage)
			}
			sameTotals(t, snapshot.UsageTotals, c.usage(3), []string{})
		})
	}
}

// Scenario 3: the usage of a turn is added once. The save that carries a
// turn's end fails: the stored state keeps the turn before it, totals
// included, and the next Manager reads the same output again from the
// stored cursor and applies it once.
func TestTurnUsageIsAddedOnceAcrossFailedSaveAndReplay(t *testing.T) {
	for _, c := range []struct {
		kind  string
		usage func(int64) Usage
	}{{agents.Claude, claudeSum}, {agents.Codex, usageOf}} {
		t.Run(c.kind, func(t *testing.T) {
			h := usageHarness(t, c.kind, nil)
			h.startPrimary()
			first := h.userTurn("one").TurnID
			ended := func(c Conversation) bool {
				last := c.Participants[0].LastTurn
				return last != nil && last.TurnID != first
			}
			var refused atomic.Bool
			h.fault(func(m *memoryRepository, _ *fakeExecutions) {
				m.failReplace = func(c Conversation) bool {
					if ended(c) {
						refused.Store(true) // the save of the second turn's end, with its totals
						return true
					}
					return false
				}
			})
			if _, err := h.send(freshKey(), Primary, "two"); err != nil {
				t.Fatal(err)
			}
			h.eventually("the end's save failed", refused.Load)
			// Readers see the stored state: the end is not in it. A Claude
			// turn's usage comes with its end; a Codex figure is in the
			// totals from the save that read it, before the end.
			before := c.usage(1)
			if c.kind == agents.Codex {
				before = c.usage(2)
			}
			sameTotals(t, h.primarySnapshot().UsageTotals, before, []string{})
			if stored := h.storedParticipant(Primary); stored.LastTurn.TurnID != first || !reflect.DeepEqual(stored.Totals.Usage, before) {
				t.Fatalf("stored = %+v %+v", stored.LastTurn, stored.Totals)
			}
			h.service.Close()
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
			h.service = h.newService()
			if err := h.service.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			h.eventually("replayed and saved", func() bool { return ended(h.stored()) })
			// A save writes the state before it publishes its events.
			// The stored end can be seen before its agent.turn completed event.
			h.eventually("replayed end published", func() bool {
				for _, event := range h.completedTurns() {
					if event.TurnID != first {
						return true
					}
				}
				return false
			})
			if got := len(h.completedTurns()); got != 2 {
				t.Fatalf("turn ends = %d\n%s", got, h.describeEvents())
			}
			sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(2), []string{})
			if stored := h.storedParticipant(Primary); !reflect.DeepEqual(stored.Totals.Usage, c.usage(2)) {
				t.Fatalf("stored totals = %+v", stored.Totals)
			}
			h.userTurn("three")
			sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(3), []string{})
		})
	}
}

// Scenario 3: a Manager restart re-reads the output event its cursor
// stopped in: the turn's end and an unfinished line after it came in one
// chunk. The end is applied already (cursor_skip) and is not applied again.
func TestTurnUsageIsAddedOnceWhenAManagerReplaysItsOutput(t *testing.T) {
	for _, c := range []struct {
		kind  string
		usage func(int64) Usage
	}{{agents.Claude, claudeSum}, {agents.Codex, usageOf}} {
		t.Run(c.kind, func(t *testing.T) {
			h := usageHarness(t, c.kind, nil)
			id := h.startPrimary()
			h.holdTurns(Primary)
			if _, err := h.send(freshKey(), Primary, "one"); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
			h.emit(func(f *fakeExecutions) {
				p := f.processes[id]
				end := p.claudeEnd
				if c.kind == agents.Codex {
					end = fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":"completed"}}}`+"\n", p.codexThread(), p.turn)
				}
				f.pushLocked(p, "stdout", end+`{"type":"system",`)
				p.turn, p.claudeOpen, p.claudeEnd, p.hold = "", "", "", false
			})
			h.eventually("turn ended and saved", func() bool { return h.storedParticipant(Primary).LastTurn != nil })
			if skip := h.storedParticipant(Primary).CursorSkip; skip == 0 {
				t.Fatal("the end is not inside the stored cursor's event")
			}
			h.restart()
			h.attached(Primary)
			h.executions.push(id, "stdout", `"subtype":"noise"}`+"\n")
			h.userTurn("two")
			if got := len(h.completedTurns()); got != 2 {
				t.Fatalf("turn ends = %d\n%s", got, h.describeEvents())
			}
			sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(2), []string{})
		})
	}
}

// Scenario 4: lost output inside a turn whose own end is read. Claude's
// result is its own usage and is kept; a Codex figure read after the gap
// covers what the gap held, one lost after the last figure does not.
func TestGapInsideATurnKeepsWhatWasReliablyReceived(t *testing.T) {
	t.Run("claude result after the gap", func(t *testing.T) {
		h := usageHarness(t, agents.Claude, nil)
		h.startPrimary()
		h.userTurn("one")
		id := h.holdTurns(Primary)
		if _, err := h.send(freshKey(), Primary, "two"); err != nil {
			t.Fatal(err)
		}
		h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
		h.executions.lose(id, 3)
		h.eventually("gap", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
		h.releaseClaudeTurn(id)
		h.eventually("turn completed", func() bool { return len(h.completedTurns()) == 2 })
		end := h.completedTurns()[1]
		if end.Data["output_gap"] != true || end.Data["status"] != "completed" {
			t.Fatalf("end = %v", end.Data)
		}
		snapshot := h.primarySnapshot()
		if !snapshot.LastTurn.OutputGap {
			t.Fatalf("last turn = %+v", snapshot.LastTurn)
		}
		// The turn's own result is read: its usage is kept, exact.
		if !reflect.DeepEqual(end.Data["usage"], claudeResult) || len(snapshot.LastTurn.UsageIncomplete) != 0 {
			t.Fatalf("end = %v, last turn = %+v", end.Data, snapshot.LastTurn)
		}
		sameTotals(t, snapshot.UsageTotals, claudeSum(2), []string{})
	})
	for _, c := range []struct {
		name  string
		after bool // a figure of the turn is read after the gap
	}{{"codex figure after the gap", true}, {"codex gap after the last figure", false}} {
		t.Run(c.name, func(t *testing.T) {
			h := usageHarness(t, agents.Codex, nil)
			id := h.startPrimary()
			h.holdTurns(Primary)
			if _, err := h.send(freshKey(), Primary, "work"); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
			h.codexHiddenResponse(id) // a response the gap holds
			h.executions.lose(id, 2)
			h.eventually("gap", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
			if c.after {
				h.codexResponse(id)
			}
			h.codexEnd(id)
			h.eventually("turn completed", func() bool { return len(h.completedTurns()) == 1 })
			end := h.completedTurns()[0]
			snapshot := h.primarySnapshot()
			if c.after {
				sameUsage(t, "turn usage", end.Data["usage"], tokens(3))
				sameTotals(t, snapshot.UsageTotals, usageOf(3), []string{})
				return
			}
			if end.Data["usage"] != nil || !reflect.DeepEqual(end.Data["usage_incomplete"], providerMetrics(agents.Codex)) {
				t.Fatalf("end = %v", end.Data)
			}
			// The totals have the figure read before the gap and owe what
			// the gap held until a later figure of the thread.
			sameTotals(t, snapshot.UsageTotals, usageOf(1), providerMetrics(agents.Codex))
			h.holdOff(id)
			h.userTurn("next")
			sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(3), []string{})
		})
	}
}

// Scenario 4: a process that exits inside a turn invents no usage: the turn
// ends lost with its reason, every metric of it is incomplete, and the
// totals keep what they knew, incomplete: what the process reported after
// V1 last read is unknown (for Codex until the resumed process repeats the
// thread's sum, TestCodexTurnEndedByV1OwesWhatTheProcessReportedAfter).
func TestProcessExitWithoutAResultInventsNoUsage(t *testing.T) {
	for _, c := range []struct {
		kind  string
		usage func(int64) Usage
	}{{agents.Claude, claudeSum}, {agents.Codex, usageOf}} {
		t.Run(c.kind, func(t *testing.T) {
			h := usageHarness(t, c.kind, func(f *fakeExecutions) { f.usageRepeat = "turn_start" })
			h.startPrimary()
			h.userTurn("one")
			id := h.holdTurns(Primary)
			if _, err := h.send(freshKey(), Primary, "two"); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
			h.executions.end(id, 1)
			h.eventually("turn lost", func() bool { return len(h.completedTurns()) == 2 })
			end := h.completedTurns()[1]
			all := providerMetrics(c.kind)
			if end.Data["status"] != "lost" || end.Data["reason"] != "process_exited" || !reflect.DeepEqual(end.Data["usage_incomplete"], all) {
				t.Fatalf("end = %v", end.Data)
			}
			snapshot := h.primarySnapshot()
			last := snapshot.LastTurn
			if last.Status != "lost" || last.Reason != "process_exited" || !slices.Equal(last.UsageIncomplete, all) {
				t.Fatalf("last turn = %+v", last)
			}
			want := c.usage(1)
			if c.kind == agents.Codex {
				// The figure of the lost turn read before the exit is the
				// thread's: the totals hold it, the turn's own is unknown.
				want = c.usage(2)
				if last.Usage != nil {
					t.Fatalf("lost turn usage = %+v", last.Usage)
				}
			}
			sameTotals(t, snapshot.UsageTotals, want, all)
		})
	}
}

// Scenario 4 (coordinator): output is lost between turns, then the process
// ends without another turn. The totals are incomplete, and what they knew
// is not zeroed. A Codex thread's next running sum (the repeat of its
// resumed process) covers what the lost output reported; a Claude result
// in it is gone for good.
func TestGapBetweenTurnsThenExitMarksTheTotalsIncomplete(t *testing.T) {
	for _, c := range []struct {
		kind  string
		usage func(int64) Usage
	}{{agents.Claude, claudeSum}, {agents.Codex, usageOf}} {
		t.Run(c.kind, func(t *testing.T) {
			// The resumed Codex process repeats its sum at its first turn
			// request here, so the totals wait incomplete until then.
			h := usageHarness(t, c.kind, func(f *fakeExecutions) { f.usageRepeat = "turn_start" })
			id := h.startPrimary()
			h.userTurn("one")
			if c.kind == agents.Codex {
				h.codexHiddenResponse(id)
			}
			h.executions.lose(id, 4)
			h.eventually("gap", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
			h.executions.end(id, 1)
			all := providerMetrics(c.kind)
			h.eventually("restarted", func() bool { return h.primarySnapshot().Generation == 2 })
			sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(1), all)
			stored := h.storedParticipant(Primary)
			if stored.Totals == nil || !reflect.DeepEqual(stored.Totals.Usage, c.usage(1)) {
				t.Fatalf("stored totals = %+v", stored.Totals)
			}
			h.eventually("ready", func() bool { return h.primarySnapshot().State == AgentReady })
			next := h.userTurn("two")
			snapshot := h.primarySnapshot()
			if c.kind == agents.Claude {
				sameTotals(t, snapshot.UsageTotals, c.usage(2), all)
				return
			}
			// The repeat, read before the turn started, covers the hidden
			// response: the totals are exact again, and the turn has a base.
			sameTotals(t, snapshot.UsageTotals, c.usage(3), []string{})
			sameUsage(t, "turn after the gap", next.Data["usage"], tokens(1))
		})
	}
}

// If an older release dropped usage fields on save, the restored totals
// stay incomplete as new metrics arrive. Without its saved watermark, the
// Codex running sum provides no baseline for the open turn.
func TestTotalsDroppedByAnEarlierReleaseAreIncomplete(t *testing.T) {
	for _, c := range []struct {
		kind  string
		usage func(int64) Usage
	}{{agents.Claude, claudeSum}, {agents.Codex, usageOf}} {
		t.Run(c.kind, func(t *testing.T) {
			h := usageHarness(t, c.kind, nil)
			h.startPrimary()
			h.userTurn("one")
			h.service.Close()
			// What the previous release saves: the document without the fields
			// it does not know.
			h.repo.mu.Lock()
			stored := h.repo.pairs[h.pair.ID]
			stored = stored.Clone()
			a := &stored.Participants[0]
			a.Totals, a.LastTurn, a.UsageMark, a.TurnUsage = nil, nil, nil, nil
			h.repo.pairs[h.pair.ID] = stored
			h.repo.mu.Unlock()
			h.service = h.newService()
			if err := h.service.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			all := providerMetrics(c.kind)
			h.attached(Primary)
			snapshot := h.primarySnapshot()
			if snapshot.LastTurn != nil {
				t.Fatalf("last turn = %+v", snapshot.LastTurn)
			}
			sameTotals(t, snapshot.UsageTotals, Usage{}, all)
			end := h.userTurn("two")
			snapshot = h.primarySnapshot()
			if c.kind == agents.Codex {
				// Without its mark the running sum gives no advance: nothing
				// is counted from zero.
				if end.Data["usage"] != nil || !reflect.DeepEqual(end.Data["usage_incomplete"], all) {
					t.Fatalf("end = %v", end.Data)
				}
				sameTotals(t, snapshot.UsageTotals, Usage{}, all)
				h.userTurn("three")
				sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(1), all)
				return
			}
			sameTotals(t, snapshot.UsageTotals, c.usage(1), all)
		})
	}
}

// ---- helpers ----

// startPrimary starts the primary's first process and waits until it is
// ready and read; it returns its execution.
func (h *harness) startPrimary() string {
	h.t.Helper()
	h.startParticipants()
	h.eventually("primary ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.attached(Primary)
	return h.executionOf(Primary)
}

// idleStop stops the primary's process as quiet and waits until it is idle.
func (h *harness) idleStop() {
	h.t.Helper()
	h.eventually("idle", func() bool {
		h.tick(idleTimeout)
		return h.snapshot().View(Primary).State == AgentIdle
	})
}

// emit changes the fake under its lock and wakes its readers: what apply
// pushes is output the process printed.
func (h *harness) emit(apply func(f *fakeExecutions)) {
	h.executions.mu.Lock()
	apply(h.executions)
	h.executions.broadcastLocked()
	h.executions.mu.Unlock()
}

// holdOff lets the turns of execution id end on their own again.
func (h *harness) holdOff(id string) {
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.processes[id].hold = false })
}

// cutLine prints text without its end of line as the last output of
// execution id and waits until V1 read it (not applied yet: unfinished).
func (h *harness) cutLine(id, text string) {
	h.t.Helper()
	h.executions.push(id, "stdout", text)
	h.executions.mu.Lock()
	last := h.executions.processes[id].seq
	h.executions.mu.Unlock()
	h.eventually("cut line read", func() bool {
		read := false
		h.onRunner(func(r *runner) { read = r.live[Primary.index()].lineThrough == last })
		return read
	})
}

// Review of 1367 (P2-4): a process that ends in the middle of a line lost
// what the line held, inside a turn or after its end alike: a Claude result
// (the totals are incomplete for good) or a Codex figure (owed until the
// resumed process repeats the thread's sum, which covers it once).
func TestCutLineAtTheProcessEndLeavesTheTotalsIncomplete(t *testing.T) {
	for _, c := range []struct {
		kind  string
		usage func(int64) Usage
		line  string
	}{{agents.Claude, claudeSum, `{"type":"result","subtype":"success","usage":`}, {agents.Codex, usageOf, `{"method":"thread/tokenUsage/updated","params":`}} {
		for _, inTurn := range []bool{false, true} {
			t.Run(c.kind+map[bool]string{false: " after completed", true: " inside a turn"}[inTurn], func(t *testing.T) {
				h := usageHarness(t, c.kind, func(f *fakeExecutions) { f.usageRepeat = "turn_start" })
				id := h.startPrimary()
				h.userTurn("one")
				known := c.usage(1)
				if inTurn {
					h.holdTurns(Primary)
					if _, err := h.send(freshKey(), Primary, "two"); err != nil {
						t.Fatal(err)
					}
					h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
					if c.kind == agents.Codex {
						known = c.usage(2)
						h.eventually("figure read", func() bool { return reflect.DeepEqual(h.primarySnapshot().UsageTotals.Usage, known) })
					}
				}
				if c.kind == agents.Codex {
					h.codexHiddenResponse(id) // the figure the cut line held
				}
				h.cutLine(id, c.line)
				h.executions.end(id, 1)
				h.eventually("cut line lost", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
				all := providerMetrics(c.kind)
				h.eventually("restarted", func() bool { return h.primarySnapshot().Generation == 2 && h.primarySnapshot().State == AgentReady })
				sameTotals(t, h.primarySnapshot().UsageTotals, known, all)
				h.userTurn("next")
				if c.kind == agents.Claude {
					sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(2), all)
					return
				}
				// The repeat covers the lost figure, then the turn's own.
				want := int64(3)
				if inTurn {
					want = 4
				}
				sameTotals(t, h.primarySnapshot().UsageTotals, c.usage(want), []string{})
			})
		}
	}
}
