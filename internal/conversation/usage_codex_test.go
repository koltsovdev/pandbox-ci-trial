package conversation

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// Scenario 1: a Codex turn's end carries its usage: the advance of the
// thread's running sum over its figures (several responses, a repeated
// figure, a compaction's context size), never the sum of last. Its last
// turn and the totals say the same.
func TestCodexTurnEndCarriesTheAdvanceOfTheThreadSum(t *testing.T) {
	h := usageHarness(t, agents.Codex, nil)
	id := h.startPrimary()
	held := h.holdTurns(Primary)
	if held != id {
		t.Fatal("another process")
	}
	if _, err := h.send(freshKey(), Primary, "work"); err != nil {
		t.Fatal(err)
	}
	h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
	h.codexResponse(id)              // a second response of the turn
	h.codexRepeat(id, "turn-1")      // a figure repeated
	h.codexContextSize(id, "turn-1") // a compaction's context size: total unchanged
	h.codexEnd(id)                   // turn/completed carries no usage
	h.eventually("turn completed", func() bool { return len(h.completedTurns()) == 1 })
	end := h.completedTurns()[0]
	sameUsage(t, "turn usage", end.Data["usage"], tokens(2))
	if _, ok := end.Data["usage_incomplete"]; ok {
		t.Fatalf("complete turn names incomplete metrics: %v", end.Data)
	}
	snapshot := h.primarySnapshot()
	last := snapshot.LastTurn
	if last == nil || last.TurnID != "turn-1" || last.Generation != 1 || last.Status != "completed" || last.Kind != turnUser ||
		!reflect.DeepEqual(*last.Usage, usageOf(2)) || len(last.UsageIncomplete) != 0 || last.Selection.Model != h.pair.Participants[0].Spec.Model {
		t.Fatalf("last turn = %+v", last)
	}
	sameTotals(t, snapshot.UsageTotals, usageOf(2), []string{})

	// A figure read after its turn's end counts in the totals only; the
	// next turn advances from it.
	h.holdOff(id)
	h.codexResponseFor(id, "turn-1")
	second := h.userTurn("again")
	sameUsage(t, "second turn usage", second.Data["usage"], tokens(1))
	snapshot = h.primarySnapshot()
	sameTotals(t, snapshot.UsageTotals, usageOf(4), []string{})
	if snapshot.LastTurn.TurnID != "turn-2" || !reflect.DeepEqual(*snapshot.LastTurn.Usage, usageOf(1)) {
		t.Fatalf("last turn = %+v", snapshot.LastTurn)
	}
}

// Scenario 5 (coordinator): the first turn of a resumed Codex thread whose
// running sum V1 does not know (an adopted thread with history). When the
// repeat comes before the turn's turn/started (both observed positions)
// the turn has a base and is exact. When the turn starts with no base yet
// (the repeat after turn/started, never observed; or none, a thread
// without a stored sum) its usage is incomplete, never counted from zero.
// The thread's history is never in the totals.
func TestFirstCodexTurnOfAThreadWithUnknownSum(t *testing.T) {
	all := providerMetrics(agents.Codex)
	for _, c := range []struct {
		name, repeat string
		exact        bool
		totals       []string // incomplete totals after the first turn
	}{
		{"repeat after the resume answer", "", true, []string{}},
		{"repeat after the turn/start request", "turn_start", true, []string{}},
		{"repeat after turn/started", "late", false, []string{}},
		{"no repeat", "none", false, all},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := adoptionHarness(t)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.codexUsage, f.usageRepeat = true, c.repeat
				f.threadResponses["thread-native"], f.threadLastTurn["thread-native"] = 5, "turn-0" // its history
			})
			request := h.adoptRequest("adopt-1")
			request.Primary, request.PrimaryNative, request.Peer, request.PeerNative = *request.Peer, request.PeerNative, nil, ""
			p, err := h.service.Create(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			h.pair = p
			h.eventually("idle", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
			end := h.userTurn("after adoption")
			snapshot := h.primarySnapshot()
			if c.exact {
				sameUsage(t, "turn usage", end.Data["usage"], tokens(1))
			} else {
				if end.Data["usage"] != nil || !reflect.DeepEqual(end.Data["usage_incomplete"], all) {
					t.Fatalf("turn without a base = %v", end.Data)
				}
				if snapshot.LastTurn.Usage != nil || !slices.Equal(snapshot.LastTurn.UsageIncomplete, all) {
					t.Fatalf("last turn = %+v", snapshot.LastTurn)
				}
			}
			// After a repeat the advance is known: the totals hold it and none
			// of the history. Without one the first figure's advance is not.
			want := usageOf(1)
			if c.repeat == "none" {
				want = Usage{}
			}
			sameTotals(t, snapshot.UsageTotals, want, c.totals)
			second := h.userTurn("next")
			sameUsage(t, "next turn usage", second.Data["usage"], tokens(1))
			if c.repeat == "none" {
				want = usageOf(1)
			} else {
				want = usageOf(2)
			}
			sameTotals(t, h.primarySnapshot().UsageTotals, want, c.totals)
		})
	}
}

// codexResponse is one more provider response of the open turn of id.
func (h *harness) codexResponse(id string) {
	h.emit(func(f *fakeExecutions) {
		f.codexResponseLocked(f.processes[id], f.processes[id].codexThread())
	})
}

// codexResponseFor is a response's figure naming turn (not the open one).
func (h *harness) codexResponseFor(id, turn string) {
	h.emit(func(f *fakeExecutions) {
		p := f.processes[id]
		f.threadResponses[p.codexThread()]++
		f.pushLocked(p, "stdout", f.codexUsageLine(p.codexThread(), turn, f.threadResponses[p.codexThread()]))
	})
}

// codexHiddenResponse is a response the provider counted whose figure V1
// will not read (it is in output a gap holds).
func (h *harness) codexHiddenResponse(id string) {
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.threadResponses[f.processes[id].codexThread()]++ })
}

// codexRepeat repeats the thread's running sum under turn.
func (h *harness) codexRepeat(id, turn string) {
	h.emit(func(f *fakeExecutions) {
		p := f.processes[id]
		f.pushLocked(p, "stdout", f.codexUsageLine(p.codexThread(), turn, f.threadResponses[p.codexThread()]))
	})
}

// codexContextSize is a compaction's third figure: the running sum
// unchanged, last the context size with zero components (probe).
func (h *harness) codexContextSize(id, turn string) {
	h.emit(func(f *fakeExecutions) {
		p := f.processes[id]
		var update map[string]any
		_ = json.Unmarshal([]byte(f.codexUsageLine(p.codexThread(), turn, f.threadResponses[p.codexThread()])), &update)
		update["params"].(map[string]any)["tokenUsage"].(map[string]any)["last"] = map[string]any{"totalTokens": 6040, "inputTokens": 0,
			"cachedInputTokens": 0, "cacheWriteInputTokens": 0, "outputTokens": 0, "reasoningOutputTokens": 0}
		encoded, _ := json.Marshal(update)
		f.pushLocked(p, "stdout", string(encoded)+"\n")
	})
}

// codexEnd completes the held turn of id (turn/completed, no usage).
func (h *harness) codexEnd(id string) {
	h.emit(func(f *fakeExecutions) { f.completeTurnLocked(f.processes[id]) })
}

// A resumed Codex thread whose repeat is larger than the sum V1 stored,
// with no output lost: the thread moved without V1 (another client). That
// advance is not this conversation's to count: the totals are incomplete
// for good, not grown by it; the next turn has a base again.
func TestCodexThreadThatMovedWithoutV1IsNotCounted(t *testing.T) {
	h := usageHarness(t, agents.Codex, nil)
	h.startPrimary()
	h.userTurn("one")
	h.idleStop()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.threadResponses["thread-1"]++ })
	next := h.userTurn("two")
	sameUsage(t, "turn after the repeat", next.Data["usage"], tokens(1))
	sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(2), providerMetrics(agents.Codex))
}

// Scenario 5 on the wire: the recorded app-server rows of codex 0.167.0
// (probe token_usage_per_response, resume_exec_thread) through the parser
// and the usage rules. Several updates in a turn, a repeated figure, a
// compaction's context size, a resumed process's repeat and an adopted
// exec thread's history: each turn's usage is the advance of the running
// sum, exactly, and the totals hold no history.
func TestCodexUsageOfTheRecordedWire(t *testing.T) {
	sum := func(input, cached, output, reasoning int64) Usage {
		return usageFromData(map[string]any{metricInput: input, metricCached: cached, metricOutput: output, metricReasoning: reasoning})
	}
	for _, c := range []struct {
		name   string
		turns  []Usage
		totals Usage
	}{
		{"codex-step3-token-usage-per-response", []Usage{
			sum(35000, 3500, 350, 35), // two responses
			sum(19000, 1900, 190, 19),
			sum(20000, 2000, 200, 20), // the compaction: repeat, request, context size
			sum(21000, 2100, 210, 21), // after the resume's repeat
		}, sum(95000, 9500, 950, 95)},
		{"codex-resume-exec-thread", []Usage{sum(40, 0, 7, 2)}, sum(40, 0, 7, 2)}, // the exec turn before it is history
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &runner{conv: Conversation{Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Codex}, Totals: &UsageTotals{}}}}}
			a := &r.conv.Participants[0]
			process := -1.0
			var turns []Usage
			for _, row := range loadProtocol(t, c.name) {
				if !row.out() {
					continue
				}
				if p, _ := row.fields["process"].(float64); p != process {
					process = p
					a.Generation++
					a.State = AgentReady
					a.clearTurn()
				}
				for _, o := range parseCodex(row.raw) {
					if a.ConversationID == "" && o.source != "" {
						a.ConversationID, a.ConversationStarted = o.source, true
					}
					switch o.kind {
					case obsUsage:
						r.observeUsage(Primary, o)
					case obsTurnStarted:
						a.State, a.TurnID = AgentWorking, o.turnID
						a.usageTurnStarted()
					case obsTurnCompleted:
						usage, incomplete := r.turnUsage(a, o.turn, true, false)
						if len(incomplete) > 0 || usage == nil {
							t.Fatalf("turn %d: usage %+v, incomplete %v", len(turns)+1, usage, incomplete)
						}
						turns = append(turns, *usage)
						a.State = AgentReady
						a.clearTurn()
					}
				}
			}
			if !reflect.DeepEqual(turns, c.turns) {
				got, _ := json.Marshal(turns)
				want, _ := json.Marshal(c.turns)
				t.Fatalf("turns = %s, want %s", got, want)
			}
			sameTotals(t, a.usageTotals(), c.totals, []string{})
		})
	}
}

// Codex output lost before V1 read any figure of the
// thread (here its thread/started, then a response the gap holds). There
// is no base the next figure could advance from: the totals are
// incomplete, never exact without what was lost, and so is the turn.
func TestCodexOutputLostBeforeAnyFigureLeavesTheTotalsIncomplete(t *testing.T) {
	all := providerMetrics(agents.Codex)
	t.Run("between turns", func(t *testing.T) {
		h := usageHarness(t, agents.Codex, func(f *fakeExecutions) { f.threadStartedLost = true })
		id := h.startPrimary()
		h.eventually("gap", func() bool { return len(h.eventsOf(EventAgentOutputGap)) == 1 })
		// A turn the gap hid ran: one response unseen, then a figure of it
		// read while V1 sees no turn open.
		h.codexHiddenResponse(id)
		h.codexResponseFor(id, "turn-hidden")
		h.eventually("figure read", func() bool {
			mark := h.storedParticipant(Primary).UsageMark
			return mark != nil && mark.Total.InputTokens != nil
		})
		sameTotals(t, h.primarySnapshot().UsageTotals, Usage{}, all)
		// That figure is the base now: the next turn is known, the totals
		// stay a lower bound.
		end := h.userTurn("one")
		sameUsage(t, "turn after the base", end.Data["usage"], tokens(1))
		sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(1), all)
	})
	t.Run("a new thread after a gap of another", func(t *testing.T) {
		r := &runner{conv: Conversation{Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Codex}, Totals: &UsageTotals{},
			ConversationID: "thread-new", ConversationStarted: true, Generation: 2, State: AgentReady,
			UsageMark: &UsageMark{ThreadID: "thread-old", Generation: 1, Total: usageOf(3), Gap: true}}}}}
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-new", turnID: "t1", usage: &usageObservation{total: usageOf(1)}})
		sameTotals(t, r.conv.Participants[0].usageTotals(), Usage{}, all)
	})
	t.Run("a new thread read opened after a gap of another", func(t *testing.T) {
		r := &runner{conv: Conversation{Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Codex}, Totals: &UsageTotals{},
			ConversationID: "thread-new", ConversationStarted: true, Generation: 2, State: AgentReady,
			UsageMark: &UsageMark{ThreadID: "thread-old", Generation: 1, Total: usageOf(3), Gap: true}}}}}
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-new", usage: &usageObservation{threadStarted: true}})
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-new", turnID: "t1", usage: &usageObservation{total: usageOf(1)}})
		sameTotals(t, r.conv.Participants[0].usageTotals(), usageOf(1), all)
	})
}

// Review of 1367 (P2-1): a Codex turn V1 ends itself (the process exited
// without the turn's end, no output lost) may have had responses whose
// figures V1 never read. The totals owe them: incomplete, not exact, until
// the thread's next running sum (the repeat of the resumed process) covers
// them, counted once. A stop without a new process leaves them owed.
func TestCodexTurnEndedByV1OwesWhatTheProcessReportedAfter(t *testing.T) {
	all := providerMetrics(agents.Codex)
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "resumed", true: "stopped after"}[stop], func(t *testing.T) {
			// The resumed process repeats its sum at its first turn request:
			// until then the totals wait incomplete.
			h := usageHarness(t, agents.Codex, func(f *fakeExecutions) { f.usageRepeat = "turn_start" })
			h.startPrimary()
			h.userTurn("one")
			id := h.holdTurns(Primary)
			if _, err := h.send(freshKey(), Primary, "two"); err != nil {
				t.Fatal(err)
			}
			h.eventually("figure of the turn read", func() bool {
				return reflect.DeepEqual(h.primarySnapshot().UsageTotals.Usage, usageOf(2))
			})
			h.codexHiddenResponse(id) // in the native sum only
			h.executions.end(id, 1)
			h.eventually("turn lost", func() bool { return len(h.completedTurns()) == 2 })
			if gaps := h.eventsOf(EventAgentOutputGap); len(gaps) != 0 {
				t.Fatalf("output gaps: %v", gaps)
			}
			end := h.completedTurns()[1]
			if end.Data["reason"] != "process_exited" || end.Data["usage"] != nil || !reflect.DeepEqual(end.Data["usage_incomplete"], all) {
				t.Fatalf("end = %v", end.Data)
			}
			sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(2), all)
			if stop {
				if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
				sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(2), all)
				return
			}
			h.eventually("restarted", func() bool { return h.primarySnapshot().Generation == 2 && h.primarySnapshot().State == AgentReady })
			next := h.userTurn("three")
			// The repeat says 3: the hidden response once, then the turn's own.
			sameUsage(t, "turn after the resume", next.Data["usage"], tokens(1))
			sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(4), []string{})
		})
	}
}

// Review of 1367 (P2-2): a running sum that goes back (0, 3, 1, 4) is
// unknown, and the thread's mark keeps what V1 counted: the next figure
// advances from 3, not from 1, so nothing is counted twice. Each metric
// on its own; the first repeat of a resumed process alike.
func TestCodexRunningSumThatWentBackIsNotCountedAgain(t *testing.T) {
	all := providerMetrics(agents.Codex)
	codex := func(generation int, mark *UsageMark, totals Usage) *runner {
		return &runner{conv: Conversation{Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Codex},
			Totals: &UsageTotals{Usage: totals}, ConversationID: "thread-1", ConversationStarted: true, Generation: generation,
			State: AgentReady, UsageMark: mark}}}}
	}
	figure := func(r *runner, total Usage) {
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", turnID: "t1", usage: &usageObservation{total: total}})
	}
	t.Run("in one process", func(t *testing.T) {
		r := codex(1, nil, Usage{})
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", usage: &usageObservation{threadStarted: true}})
		for _, n := range []int64{3, 1, 4} {
			figure(r, usageOf(n))
		}
		sameTotals(t, r.conv.Participants[0].usageTotals(), usageOf(4), all)
	})
	t.Run("one metric", func(t *testing.T) {
		r := codex(1, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		back := usageOf(3)
		one := int64(40)
		back.InputTokens = &one
		figure(r, back)
		figure(r, usageOf(4))
		sameTotals(t, r.conv.Participants[0].usageTotals(), usageOf(4), []string{metricInput})
		if mark := r.conv.Participants[0].UsageMark; !reflect.DeepEqual(mark.Total, usageOf(4)) {
			t.Fatalf("mark = %+v", mark.Total)
		}
	})
	t.Run("the first repeat after a resume", func(t *testing.T) {
		r := codex(2, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		figure(r, usageOf(1)) // the repeat
		figure(r, usageOf(4))
		sameTotals(t, r.conv.Participants[0].usageTotals(), usageOf(4), all)
	})
	// Reviewer: what a turn advanced from a kept figure the provider went
	// back from is unknown (the provider may have gone on from 1, not 3),
	// until a figure reaches the kept one; then turns are exact again.
	turn := func(r *runner, id string, totals ...int64) ([]string, *Usage) {
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, id
		a.usageTurnStarted()
		for _, n := range totals {
			r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", turnID: id, usage: &usageObservation{total: usageOf(n)}})
		}
		usage, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false)
		a.State = AgentReady
		a.clearTurn()
		return incomplete, usage
	}
	t.Run("the turns after it", func(t *testing.T) {
		r := codex(1, nil, Usage{})
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", usage: &usageObservation{threadStarted: true}})
		if incomplete, _ := turn(r, "A", 3, 1); !slices.Equal(incomplete, all) {
			t.Fatalf("turn that went back: incomplete %v", incomplete)
		}
		if incomplete, usage := turn(r, "A2"); !slices.Equal(incomplete, all) || usage != nil {
			t.Fatalf("turn without a figure from the kept one: %+v, incomplete %v", usage, incomplete)
		}
		if incomplete, usage := turn(r, "B", 4); !slices.Equal(incomplete, all) || usage != nil {
			t.Fatalf("turn from the kept figure: %+v, incomplete %v", usage, incomplete)
		}
		if incomplete, usage := turn(r, "C", 5); len(incomplete) != 0 || usage == nil || !reflect.DeepEqual(*usage, usageOf(1)) {
			t.Fatalf("turn after the sum caught up: %+v, incomplete %v", usage, incomplete)
		}
		sameTotals(t, r.conv.Participants[0].usageTotals(), usageOf(5), all)
	})
	t.Run("the turn after a figure missing a metric", func(t *testing.T) {
		r := codex(1, nil, Usage{})
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", usage: &usageObservation{threadStarted: true}})
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, "A"
		a.usageTurnStarted()
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", turnID: "A", usage: &usageObservation{total: usageOf(3)}})
		missing := usageOf(4)
		missing.InputTokens = nil
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", turnID: "A", usage: &usageObservation{total: missing}})
		if _, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); !slices.Equal(incomplete, []string{metricInput}) {
			t.Fatalf("turn with the missing figure: incomplete %v", incomplete)
		}
		a.State = AgentReady
		a.clearTurn()
		if incomplete, usage := turn(r, "B", 5); !slices.Equal(incomplete, []string{metricInput}) || usage == nil || usage.InputTokens != nil {
			t.Fatalf("turn after the missing figure: %+v, incomplete %v", usage, incomplete)
		}
		if incomplete, _ := turn(r, "C", 6); len(incomplete) != 0 {
			t.Fatalf("turn after the sum was read whole again: incomplete %v", incomplete)
		}
	})
	t.Run("a turn open when another turn's figure went back", func(t *testing.T) {
		r := codex(1, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, "B"
		a.usageTurnStarted()
		figure(r, usageOf(1)) // names turn t1, not the open one
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", turnID: "B", usage: &usageObservation{total: usageOf(4)}})
		if usage, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); !slices.Equal(incomplete, all) || usage != nil {
			t.Fatalf("turn = %+v, incomplete %v", usage, incomplete)
		}
	})
	// Coordinator (P2 b): the open turn learns at once that another turn's
	// figure left its base unknown, without a figure of its own; a figure
	// that later covers the kept sum does not make the turn known again.
	t.Run("a turn open when another turn's figure went back, without a figure of its own", func(t *testing.T) {
		r := codex(1, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, "B"
		a.usageTurnStarted()
		figure(r, usageOf(1)) // names turn t1, not the open one
		if usage, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); !slices.Equal(incomplete, all) || usage != nil {
			t.Fatalf("turn = %+v, incomplete %v", usage, incomplete)
		}
		figure(r, usageOf(5)) // another turn's figure covers the kept sum
		if _, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); !slices.Equal(incomplete, all) {
			t.Fatalf("after the sum recovered: incomplete %v", incomplete)
		}
		sameTotals(t, a.usageTotals(), usageOf(5), all)
	})
	t.Run("a turn open when another turn's figure lacks a metric", func(t *testing.T) {
		r := codex(1, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, "B"
		a.usageTurnStarted()
		missing := usageOf(4)
		missing.InputTokens = nil
		figure(r, missing)
		if usage, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); !slices.Equal(incomplete, []string{metricInput}) || usage != nil {
			t.Fatalf("turn = %+v, incomplete %v", usage, incomplete)
		}
	})
	t.Run("a resumed process's repeat that went back, read while a turn runs", func(t *testing.T) {
		r := codex(2, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, "B"
		a.usageTurnStarted()
		figure(r, usageOf(2)) // the repeat, under an earlier turn
		if usage, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); !slices.Equal(incomplete, all) || usage != nil {
			t.Fatalf("turn = %+v, incomplete %v", usage, incomplete)
		}
	})
	t.Run("another thread's figure leaves the open turn alone", func(t *testing.T) {
		r := codex(1, &UsageMark{ThreadID: "thread-1", Generation: 1, Total: usageOf(3)}, usageOf(3))
		a := &r.conv.Participants[0]
		a.State, a.TurnID = AgentWorking, "B"
		a.usageTurnStarted()
		r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-sub", turnID: "t9", usage: &usageObservation{total: usageOf(1)}})
		if _, incomplete := r.turnUsage(a, &turnObservation{Status: "completed"}, true, false); len(incomplete) != 0 {
			t.Fatalf("incomplete %v", incomplete)
		}
	})
}

// Coordinator (P2 a): a turn's advance in a metric is known only from a
// known figure of it at the turn's start. The base of an adopted thread
// (or one whose mark a release dropped) is its first figure, which may
// lack a metric, or carry no total at all: a turn that ends without a
// figure of its own is incomplete in those metrics, not exact.
func TestCodexTurnWithoutABaseForAMetricIsIncompleteInIt(t *testing.T) {
	all := providerMetrics(agents.Codex)
	missing := usageOf(2)
	missing.InputTokens = nil
	for _, c := range []struct {
		name  string
		total Usage
		want  []string
	}{{"a figure without a metric", missing, []string{metricInput}}, {"a figure without a total", codexUsageTotal(nil), all}} {
		t.Run(c.name, func(t *testing.T) {
			r := &runner{conv: Conversation{Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: agents.Codex}, Totals: &UsageTotals{},
				ConversationID: "thread-1", ConversationStarted: true, Generation: 2, State: AgentReady}}}}
			a := &r.conv.Participants[0]
			// The resumed process's repeat: the base of a thread V1 has no
			// mark of.
			r.observeUsage(Primary, observation{kind: obsUsage, source: "thread-1", turnID: "earlier", usage: &usageObservation{total: c.total}})
			a.State, a.TurnID = AgentWorking, "B"
			a.usageTurnStarted()
			if usage, incomplete := r.turnUsage(a, &turnObservation{Status: "failed"}, true, false); !slices.Equal(incomplete, c.want) || usage != nil {
				t.Fatalf("turn = %+v, incomplete %v", usage, incomplete)
			}
		})
	}
}

// codexFigure prints a running sum of id's thread after responses
// responses, naming turn, without the field omit (when not empty).
func (h *harness) codexFigure(id, turn string, responses int64, omit string) {
	h.emit(func(f *fakeExecutions) {
		p := f.processes[id]
		var update map[string]any
		_ = json.Unmarshal([]byte(f.codexUsageLine(p.codexThread(), turn, responses)), &update)
		delete(update["params"].(map[string]any)["tokenUsage"].(map[string]any)["total"].(map[string]any), omit)
		encoded, _ := json.Marshal(update)
		f.pushLocked(p, "stdout", string(encoded)+"\n")
	})
}

// The same through the service: the agent.turn completed event and the
// last turn of a turn without a figure of its own name the metrics an
// earlier figure left without a base, or another turn's figure read while
// it ran.
func TestCodexTurnWithoutAKnownBaseEndsIncomplete(t *testing.T) {
	all := providerMetrics(agents.Codex)
	for _, c := range []struct {
		name   string
		before func(h *harness, id string) // between the turns
		during func(h *harness, id string) // while the second turn runs
		want   []string
	}{
		{"a figure without a metric before it", func(h *harness, id string) {
			h.codexFigure(id, "turn-old", 1, "inputTokens")
			h.eventually("figure read", func() bool { return len(h.storedParticipant(Primary).UsageMark.Behind) > 0 })
		}, nil, []string{metricInput}},
		{"the base of a dropped mark lacks a metric", func(h *harness, id string) {
			// Older records have no pending usage marker.
			h.service.Close()
			h.repo.mu.Lock()
			stored := h.repo.pairs[h.pair.ID].Clone()
			stored.Participants[0].UsageMark = nil
			h.repo.pairs[h.pair.ID] = stored
			h.repo.mu.Unlock()
			h.service = h.newService()
			if err := h.service.Start(context.Background()); err != nil {
				h.t.Fatal(err)
			}
			h.attached(Primary)
			h.codexFigure(id, "turn-old", 2, "inputTokens")
			h.eventually("base read", func() bool {
				mark := h.storedParticipant(Primary).UsageMark
				return mark != nil && mark.Total.OutputTokens != nil && mark.Total.InputTokens == nil
			})
		}, nil, []string{metricInput}},
		{"another turn's figure went back while it ran", nil, func(h *harness, id string) { h.codexFigure(id, "turn-old", 0, "") }, all},
		{"another turn's figure lacks a metric while it ran", nil, func(h *harness, id string) { h.codexFigure(id, "turn-old", 1, "outputTokens") }, []string{metricOutput}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := usageHarness(t, agents.Codex, nil)
			id := h.startPrimary()
			h.userTurn("one")
			if c.before != nil {
				c.before(h, id)
			}
			// The second turn reports no figure of its own (it fails before
			// any provider response).
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.codexUsage = false })
			h.holdTurns(Primary)
			if _, err := h.send(freshKey(), Primary, "two"); err != nil {
				t.Fatal(err)
			}
			h.eventually("turn running", func() bool { return h.primarySnapshot().Turn != nil })
			if c.during != nil {
				c.during(h, id)
				h.eventually("figure read", func() bool {
					stored := h.storedParticipant(Primary)
					return stored.TurnUsage != nil && len(stored.UsageMark.Behind) > 0
				})
			}
			h.codexEnd(id)
			h.eventually("turn ended", func() bool { return len(h.completedTurns()) == 2 })
			end := h.completedTurns()[1]
			if end.Data["usage"] != nil || !reflect.DeepEqual(end.Data["usage_incomplete"], c.want) {
				t.Fatalf("end = %v", end.Data)
			}
			last := h.primarySnapshot().LastTurn
			if last == nil || last.Usage != nil || !slices.Equal(last.UsageIncomplete, c.want) {
				t.Fatalf("last turn = %+v", last)
			}
		})
	}
}

// The same for a turn the stop ends while it runs: interrupted with its
// reason, every metric of it incomplete, the totals owe what the process
// reported after V1 last read.
func TestCodexTurnAStopEndsOwesWhatTheProcessReportedAfter(t *testing.T) {
	all := providerMetrics(agents.Codex)
	h := usageHarness(t, agents.Codex, nil)
	h.startPrimary()
	h.userTurn("one")
	id := h.holdTurns(Primary)
	if _, err := h.send(freshKey(), Primary, "two"); err != nil {
		t.Fatal(err)
	}
	h.eventually("figure of the turn read", func() bool {
		return reflect.DeepEqual(h.primarySnapshot().UsageTotals.Usage, usageOf(2))
	})
	h.codexHiddenResponse(id)
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	turns := h.completedTurns()
	if len(turns) != 2 {
		t.Fatalf("turn ends:\n%s", h.describeEvents())
	}
	end := turns[1]
	if end.Data["status"] != "interrupted" || end.Data["reason"] == nil || end.Data["usage"] != nil || !reflect.DeepEqual(end.Data["usage_incomplete"], all) {
		t.Fatalf("end = %v", end.Data)
	}
	sameTotals(t, h.primarySnapshot().UsageTotals, usageOf(2), all)
}
