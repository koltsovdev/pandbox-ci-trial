package conversation

import (
	"context"
	"reflect"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

func TestUnavailableParticipantCanReturnToItsPreviousSelection(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		recovery     bool
	}{
		{name: "refused resume", reason: "resume_failed"},
		{name: "exhausted restart budget after unconfirmed dispatch", reason: "restart_budget_exhausted"},
		{name: "sandbox recovery still gates input", reason: "resume_failed", recovery: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			ctx := context.Background()
			reason := test.reason
			original := h.storedParticipant(Primary)
			stopCodexForSelection(h)
			request := selectionRequest(h, Primary)
			changed, err := h.service.ChangeParticipantSelection(ctx, request)
			if err != nil || !changed.Changed {
				t.Fatalf("switch to Astra = %+v, %v", changed, err)
			}
			if reason == "resume_failed" {
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.refuse = map[string]map[string]any{"thread/resume": {"code": -32600, "message": "resume refused"}}
				})
			}
			attempt, err := h.send("attempt-with-astra", Primary, "Try Astra")
			if err != nil {
				t.Fatal(err)
			}
			if reason == "restart_budget_exhausted" {
				h.eventually("Astra was reached", func() bool { return h.message(attempt.ID).State == MessageDelivered })
				for crash := 1; crash < restartBudget; crash++ {
					id := h.executionOf(Primary)
					h.executions.end(id, 1)
					h.eventually("automatic resume", func() bool {
						a := h.storedParticipant(Primary)
						return a.ExecutionID != id && a.State == AgentReady
					})
				}
				// The final attempt's dispatch stays unconfirmed until its
				// terminal event proves the process started and exited.
				started := h.clock.Now()
				h.fault(func(_ *memoryRepository, f *fakeExecutions) {
					f.dispatchLost, f.startedAt = true, &started
				})
				previous := h.executionOf(Primary)
				h.executions.end(previous, 1)
				h.eventually("the last execution waits for acceptance", func() bool {
					a := h.storedParticipant(Primary)
					return a.ExecutionID != "" && a.ExecutionID != previous && a.Wait != nil && a.Wait.Cause == waitUnresolved && a.PendingStart != nil
				})
				h.executions.end(h.executionOf(Primary), 1)
			}
			h.eventually("settled unavailable participant", func() bool {
				a := h.storedParticipant(Primary)
				return a.State == AgentUnavailable && a.StateReason == reason && a.Ending == nil && len(a.Retiring) == 0 && a.ProcessEnded
			})
			failed := h.storedParticipant(Primary)
			if failed.ConversationID != original.ConversationID || failed.Spec.Model != request.Model || failed.Spec.Effort != request.Effort {
				t.Fatalf("failed participant changed threads or lost the requested selection: %+v", failed)
			}
			if test.recovery {
				h.setRecovery(session.RecoveryRequired)
				h.onRunner(func(r *runner) { r.recoveryRequired = [2]bool{true, true} })
			}
			want := request.Expected
			var createCalls int
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.refuse = nil
				f.dispatchLost = false
				f.reported = map[string]any{"model": want.Model, "reasoningEffort": want.Effort}
				createCalls = f.createCalls
			})
			back := SelectionChangeRequest{OwnerID: request.OwnerID, ConversationID: request.ConversationID, Role: Primary,
				Model: want.Model, Effort: want.Effort, Expected: changed.Selection}
			rolledBack, err := h.service.ChangeParticipantSelection(ctx, back)
			if err != nil || !rolledBack.Changed || rolledBack.Selection != want {
				t.Fatalf("restore previous selection = %+v, %v", rolledBack, err)
			}
			failed.Spec.Model, failed.Spec.Effort = want.Model, want.Effort
			if stored := h.storedParticipant(Primary); !reflect.DeepEqual(stored, failed) {
				t.Fatalf("rollback changed more than Spec: before %+v, after %+v", failed, stored)
			}
			h.requireSelectionCreateCalls(createCalls)
			if test.recovery {
				blocked, err := h.send("during-sandbox-recovery", Primary, "This must wait for recovery")
				if err != nil || blocked.State != MessageFailed || !isReason(blocked, reasonRecoveryRequired) {
					t.Fatalf("recovery must still block input: %+v, %v", blocked, err)
				}
				h.requireSelectionCreateCalls(createCalls)
				h.setRecovery("")
			}
			// Unavailable wake has always reset the budget on explicit user
			// input. The selection write above left it exactly as it was.
			failed.Restarts = nil
			message, err := h.send("after-reverting-selection", Primary, "Continue on the original model")
			if err != nil {
				t.Fatal(err)
			}
			assertSelectionResume(h, Primary, failed, message, want)
			h.requireSelectionCreateCalls(createCalls + 1)
		})
	}
}

func (h *harness) requireSelectionCreateCalls(want int) {
	h.t.Helper()
	h.executions.mu.Lock()
	got := h.executions.createCalls
	h.executions.mu.Unlock()
	if got != want {
		h.t.Fatalf("execution Create calls = %d, want %d", got, want)
	}
}

func TestUnavailableParticipantSelectionRequiresSettledOwnership(t *testing.T) {
	for _, test := range []struct {
		name, code string
		block      func(*runner, *Participant)
	}{
		{"no known native thread", "participant_not_ready", func(_ *runner, a *Participant) { a.ConversationStarted = false }},
		{"terminal evidence missing", "participant_not_ready", func(_ *runner, a *Participant) { a.ProcessEnded = false }},
		{"older pending start", "participant_start_unsettled", func(_ *runner, a *Participant) {
			a.StateReason, a.PendingStart = "start_failed", &PendingStart{Generation: a.Generation}
		}},
		{"owed start", "participant_start_unsettled", func(r *runner, a *Participant) {
			r.live[Primary.index()].startOwed = &startRequest{generation: a.Generation}
		}},
		{"start waits", "participant_start_unsettled", func(_ *runner, a *Participant) {
			a.ExecutionID, a.Wait = "", &StartWait{Cause: waitCapacity}
		}},
		{"start awaits runtime acceptance", "participant_start_unsettled", func(r *runner, _ *Participant) {
			r.live[Primary.index()].accepting = true
		}},
		{"pending turn", "participant_turn_unknown", func(_ *runner, a *Participant) { a.PendingTurn = "turn-pending" }},
		{"unknown turn", "participant_turn_unknown", func(_ *runner, a *Participant) { a.StartUnknown = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t, "codex", "claude")
			request := selectionRequest(h, Primary)
			var err error
			var unchanged bool
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Primary)
				a.State, a.StateReason, a.ProcessEnded = AgentUnavailable, "resume_failed", true
				test.block(r, a)
				revision := r.conv.Revision
				_, err = r.changeParticipantSelection(request)
				unchanged = a.Spec.Model == request.Expected.Model && a.Spec.Effort == request.Expected.Effort && r.conv.Revision == revision
			})
			requireSelectionRefusal(t, err, test.code)
			if !unchanged {
				t.Fatal("a refused rollback changed the selection or saved state")
			}
		})
	}
}
