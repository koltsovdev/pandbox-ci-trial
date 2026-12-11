package conversation

import (
	"context"
	"slices"
	"testing"
	"time"
)

// A resume of a native conversation the provider no longer has makes the
// participant unavailable with resume_failed: V1 never continues in a new
// native conversation on its own and does not restart into the same
// failure. The next user message makes one new attempt to resume.
func TestFailedResumeMakesTheParticipantUnavailable(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			first, err := h.send("k1", Primary, "first")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("first delivered", func() bool { return h.message(first.ID).State == MessageDelivered })
			h.eventually("turn ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
			native := h.snapshot().View(Primary).ConversationID
			// The provider lost the native conversation.
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				delete(f.claudeSessions, native)
				if f.refuse == nil {
					f.refuse = map[string]map[string]any{}
				}
				f.refuse["thread/resume"] = map[string]any{"code": -32600, "message": "no rollout found for thread id " + native}
			})
			h.eventually("idle", func() bool {
				h.clock.Add(idleTimeout + time.Second)
				h.onRunner(func(r *runner) { r.housekeeping() })
				return h.snapshot().View(Primary).State == AgentIdle
			})
			processes := func() []string {
				h.executions.mu.Lock()
				defer h.executions.mu.Unlock()
				return slices.Clone(h.executions.order)
			}
			before := len(processes())
			unavailable := func(attempts int) {
				t.Helper()
				h.eventually("resume failed", func() bool {
					view := h.snapshot().View(Primary)
					return view.State == AgentUnavailable && view.StateReason == "resume_failed" && len(processes()) == before+attempts
				})
				h.clock.Add(time.Minute)
				h.onRunner(func(r *runner) { r.housekeeping() })
				view := h.snapshot().View(Primary)
				if started := processes(); len(started) != before+attempts || view.State != AgentUnavailable || view.ConversationID != native {
					t.Fatalf("after %d attempts: %d processes, %s %s, conversation %q, want %q", attempts, len(started)-before, view.State, view.StateReason, view.ConversationID, native)
				}
				p := h.executions.process(processes()[before+attempts-1])
				if kind == "claude" && argValue(p.record.Argv, "--resume") != native {
					t.Fatalf("argv %v does not resume %s", p.record.Argv, native)
				}
				if kind == "codex" && (len(inputsWithMethod(t, p, "thread/resume")) != 1 || len(inputsWithMethod(t, p, "thread/start")) != 0) {
					t.Fatal("Codex must resume once and never start a new thread")
				}
				if kind == "codex" && view.StatePhase != "thread_resume" {
					t.Fatalf("phase %q, want thread_resume", view.StatePhase)
				}
			}
			second, err := h.send("k2", Primary, "second")
			if err != nil {
				t.Fatal(err)
			}
			unavailable(1)
			if m := h.message(second.ID); m.State != MessageFailed && m.State != MessageUnknown {
				t.Fatalf("message after a failed resume: %s", m.State)
			}
			if _, err := h.send("k3", Primary, "third"); err != nil {
				t.Fatal(err)
			}
			unavailable(2)
			if got := h.eventsOf(EventAgentStatus); slices.ContainsFunc(got, func(e Event) bool { return e.Data["reason"] == "resume_failed_new_thread" }) {
				t.Fatal("a new thread was announced")
			}
			// The provider has it again: the next attempt resumes it, and a
			// later crash of that process is restarted as usual.
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.claudeSessions[native] = true
				delete(f.refuse, "thread/resume")
			})
			fourth, err := h.send("k4", Primary, "fourth")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("fourth delivered", func() bool { return h.message(fourth.ID).State == MessageDelivered })
			h.eventually("its turn ended", func() bool { return h.snapshot().View(Primary).State == AgentReady })
			resumed := h.executionOf(Primary)
			h.executions.end(resumed, 1)
			h.eventually("restarted", func() bool {
				view := h.snapshot().View(Primary)
				return view.ExecutionID != resumed && view.State == AgentReady
			})
		})
	}
}

// Open conversations report the fixed idle timeout. Ended conversations omit it.
func TestSnapshotNamesTheIdleStopInForce(t *testing.T) {
	h := newSoloHarness(t, "claude")
	if idle := h.snapshot().Snapshot().IdleSeconds; idle == nil || *idle != 900 {
		t.Fatalf("idle_seconds = %v, want 900", idle)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("ended", func() bool { return h.runner() == nil })
	if idle := h.snapshot().Snapshot().IdleSeconds; idle != nil {
		t.Fatalf("an ended conversation names idle_seconds %d", *idle)
	}
}
