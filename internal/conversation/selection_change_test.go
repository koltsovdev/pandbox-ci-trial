package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const testChangedModel = "gpt-6.2-astra"
const testChangedEffort = "xhigh"

func selectionRequest(h *harness, role Role) SelectionChangeRequest {
	seen := h.snapshot().View(role).Spec
	return SelectionChangeRequest{OwnerID: "owner", ConversationID: h.pair.ID, Role: role,
		Model: testChangedModel, Effort: testChangedEffort, Expected: ModelEffort{Model: seen.Model, Effort: seen.Effort}}
}

func requireSelectionRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *SelectionChangeRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("selection refusal = %+v (%v), want %s", refusal, err, code)
	}
}

func stopCodexForSelection(h *harness) {
	h.t.Helper()
	h.tick(time.Hour)
	h.eventually("Codex idle", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
}

func assertSelectionResume(h *harness, role Role, old Participant, message Message, want ModelEffort) {
	t := h.t
	t.Helper()
	h.eventually("input delivered to resumed process", func() bool { return h.message(message.ID).State == MessageDelivered })
	c := h.snapshot()
	current := c.View(role)
	selection := c.Snapshot().Participants[role.index()].Selection
	if current.Generation != old.Generation+1 || current.ConversationID != old.ConversationID || !slices.Equal(current.Restarts, old.Restarts) {
		t.Fatalf("resumed as generation %d, thread %q, restarts %v", current.Generation, current.ConversationID, current.Restarts)
	}
	if selection == nil || selection.Model != want.Model || selection.Effort != want.Effort ||
		!slices.Contains(selection.Confirmed, "model") || !slices.Contains(selection.Confirmed, "effort") {
		t.Fatalf("confirmed selection = %+v", selection)
	}
	process := h.executions.process(current.ExecutionID)
	resumes := inputsWithMethod(t, process, "thread/resume")
	if len(resumes) != 1 || len(inputsWithMethod(t, process, "thread/start")) != 0 {
		t.Fatalf("resumes = %v", resumes)
	}
	params := resumes[0]["params"].(map[string]any)
	if params["threadId"] != old.ConversationID || params["model"] != want.Model || params["excludeTurns"] != true ||
		params["config"].(map[string]any)["model_reasoning_effort"] != want.Effort {
		t.Fatalf("resume params = %v", params)
	}
	if h.writesOf(old.ExecutionID, message.Text) != 0 || h.writesOf(current.ExecutionID, message.Text) != 1 {
		t.Fatal("the new input must be written once, to the new process")
	}
}

func TestIdleParticipantSelectionSurvivesRestart(t *testing.T) {
	h := newSoloHarness(t, "codex")
	old := h.snapshot().View(Primary)
	stopCodexForSelection(h)
	request := selectionRequest(h, Primary)
	result, err := h.service.ChangeParticipantSelection(context.Background(), request)
	if err != nil || !result.Changed || result.Selection.Model != request.Model || result.Selection.Effort != request.Effort {
		t.Fatalf("change = %+v, %v", result, err)
	}
	changed := h.snapshot()
	if a := changed.Snapshot().Participants[0]; a.Selection != nil || a.Agent.Model != request.Model || a.NativeConversationID != old.ConversationID {
		t.Fatalf("idle participant = %+v", a)
	}
	repeat, err := h.service.ChangeParticipantSelection(context.Background(), request)
	if err != nil || repeat.Changed || h.snapshot().Revision != changed.Revision {
		t.Fatalf("repeat = %+v, %v", repeat, err)
	}
	h.restart()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.reported = map[string]any{"model": request.Model, "reasoningEffort": request.Effort}
	})
	message, err := h.send("after-change", Primary, "resume on Astra")
	if err != nil {
		t.Fatal(err)
	}
	assertSelectionResume(h, Primary, old, message, result.Selection)
}

func TestReadyParticipantSelectionCommitsBeforeCancelAndKeepsLateInput(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	old, other := h.storedParticipant(Peer), h.storedParticipant(Primary)
	request := selectionRequest(h, Peer)
	_, err := h.service.ChangeParticipantSelection(context.Background(), request)
	requireSelectionRefusal(t, err, "checking_background_work")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.processes[other.ExecutionID].hold = true })
	if _, err := h.send("primary-turn", Primary, "the primary keeps working"); err != nil {
		t.Fatal(err)
	}
	h.eventually("primary has a stored running turn", func() bool { return h.storedParticipant(Primary).State == AgentWorking })
	h.eventually("quiet proof for the peer", func() bool {
		var quiet bool
		h.onRunner(func(r *runner) { quiet = r.quiet(Peer) })
		return quiet
	})
	h.fault(func(m *memoryRepository, f *fakeExecutions) {
		m.failReplace = func(p Conversation) bool { return p.View(Peer).Spec.Model == request.Model }
		f.failCancels = 100 // the cancellation intent cannot reach the runtime yet
	})
	if _, err := h.service.ChangeParticipantSelection(context.Background(), request); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("failed save = %v", err)
	}
	stored := h.storedParticipant(Peer)
	if stored.Spec != old.Spec || stored.Ending != nil {
		t.Fatalf("half a selection write was stored: %+v, ending %+v", stored.Spec, stored.Ending)
	}
	h.executions.mu.Lock()
	attempted := len(h.executions.cancelReasons)
	h.executions.mu.Unlock()
	if attempted != 0 {
		t.Fatal("the process was asked to stop before the selection write")
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.onRunner(func(r *runner) { r.housekeeping() })
	stored = h.storedParticipant(Peer)
	if stored.Spec.Model != request.Model || stored.Spec.Effort != request.Effort || stored.Generation != old.Generation ||
		stored.Ending == nil || stored.Ending.Action != endIdle || stored.Ending.Reason != selectionChanged ||
		stored.Ending.Generation != old.Generation || stored.Ending.ExecutionID != old.ExecutionID {
		t.Fatalf("committed = %+v, ending %+v", stored.Spec, stored.Ending)
	}
	view := h.snapshot().Snapshot().Participants[Peer.index()].Selection
	if view == nil || view.Model == request.Model || view.Effort == request.Effort {
		t.Fatalf("old process was shown with the new settings: %+v", view)
	}
	message, err := h.send("late-input", Peer, "while the old process ends")
	if err != nil || message.State != MessageAccepted {
		t.Fatalf("input behind Ending = %+v, %v", message, err)
	}
	if h.ended(old.ExecutionID) || h.writesOf(old.ExecutionID, message.Text) != 0 {
		t.Fatal("the old process must still be running and has not received the queued input")
	}
	// The new Manager reads the committed Spec and Ending together.
	h.restartAfter(func() {
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.failCancels = 0
			f.reported = map[string]any{"model": request.Model, "reasoningEffort": request.Effort}
		})
	})
	h.onRunner(func(r *runner) { r.housekeeping() })
	assertSelectionResume(h, Peer, old, message, ModelEffort{Model: request.Model, Effort: request.Effort})
	if primary := h.storedParticipant(Primary); primary.Spec != other.Spec || primary.Generation != other.Generation || primary.ExecutionID != other.ExecutionID {
		t.Fatalf("primary changed: %+v", primary)
	}
	h.executions.mu.Lock()
	cancellations := slices.Clone(h.executions.cancels)
	reasons := slices.Clone(h.executions.cancelReasons)
	h.executions.mu.Unlock()
	if !slices.Equal(cancellations, []string{old.ExecutionID}) || !slices.Contains(reasons, execution.CancelPairIdle) {
		t.Fatalf("cancellations = %v, reasons = %v", cancellations, reasons)
	}
	if slices.ContainsFunc(h.eventsOf(EventConversationStatus), func(e Event) bool { return e.Data["reason"] == "idle_stopped" }) {
		t.Fatal("changing one participant announced an inactivity stop")
	}
}

func TestParticipantSelectionLostSaveAcknowledgementAndStaleEffort(t *testing.T) {
	h := newSoloHarness(t, "codex")
	stopCodexForSelection(h)
	ctx := context.Background()
	request := selectionRequest(h, Primary)
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostAcks = 1 })
	if _, err := h.service.ChangeParticipantSelection(ctx, request); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("lost acknowledgement = %v", err)
	}
	loaded := h.snapshot()
	if loaded.View(Primary).Spec.Model != request.Model {
		t.Fatal("the fresh read did not find the stored selection")
	}
	if result, err := h.service.ChangeParticipantSelection(ctx, request); err != nil || result.Changed {
		t.Fatalf("reconciled repeat = %+v, %v", result, err)
	}
	stale := selectionRequest(h, Primary)
	stale.Model = "gpt-6.2-sol"
	newer := stale
	newer.Model, newer.Effort = newer.Expected.Model, "low"
	if result, err := h.service.ChangeParticipantSelection(ctx, newer); err != nil || !result.Changed {
		t.Fatalf("new choice = %+v, %v", result, err)
	}
	_, err := h.service.ChangeParticipantSelection(ctx, stale)
	requireSelectionRefusal(t, err, "selection_stale")
	spec := h.snapshot().View(Primary).Spec
	if spec.Model != newer.Model || spec.Effort != newer.Effort {
		t.Fatal("a stale selection replaced the newer one")
	}
	stale.Model, stale.Effort = newer.Model, newer.Effort
	if result, err := h.service.ChangeParticipantSelection(ctx, stale); err != nil || result.Changed {
		t.Fatalf("already stored with a stale expectation = %+v, %v", result, err)
	}
}

func TestParticipantSelectionAlreadyStoredIsANoopAfterCatalogueRetirement(t *testing.T) {
	h := newSoloHarness(t, "codex")
	stopCodexForSelection(h)
	var saveErr error
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.Spec.Model, a.Spec.Effort = "retired-model", "retired-effort"
		r.dirty = true
		saveErr = r.save()
	})
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	in := selectionRequest(h, Primary)
	in.Model, in.Effort = in.Expected.Model, in.Expected.Effort
	revision := h.snapshot().Revision
	result, err := h.service.ChangeParticipantSelection(context.Background(), in)
	if err != nil || result.Changed || result.Selection != in.Expected || h.snapshot().Revision != revision {
		t.Fatalf("already-stored selection = %+v, %v", result, err)
	}
}

func TestCodexEventAuthorUsesOnlyTheGenerationsConfirmation(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	var events []Event
	h.onRunner(func(r *runner) {
		peer := r.conv.Participant(Peer)
		old := *peer
		defer func() { *peer = old }()
		peer.Spec.Model, peer.Spec.Effort = testChangedModel, testChangedEffort
		peer.Confirmed = Confirmation{Model: reported(json.RawMessage(`"gpt-6.2-sol"`)), Effort: reported(json.RawMessage(`"high"`))}
		r.record(EventAgentText, Peer, map[string]any{"text": "old output"})
		peer.Generation++
		peer.Confirmed = Confirmation{Model: reported(json.RawMessage(`"gpt-6.2-astra"`))}
		r.record(EventAgentTool, Peer, map[string]any{"tool_id": "test"})
		r.record(EventMessage, Peer, map[string]any{"from": "peer", "to": "primary"})
		r.record(EventAgentTurn, Peer, map[string]any{"phase": "completed", "effort": testChangedEffort})
		r.record(EventAgentTurn, Peer, map[string]any{"phase": "started"})
		peer.Confirmed = Confirmation{Effort: reported(json.RawMessage(`null`))}
		r.record(EventAgentCompact, Peer, map[string]any{"occurrence_id": "test"})
		r.record(EventAgentText, Primary, map[string]any{"text": "Claude output"})
		events = slices.Clone(r.unsent[len(r.unsent)-7:])
	})
	for i, want := range []string{`{"effort":"high","model":"gpt-6.2-sol"}`, `{"model":"gpt-6.2-astra"}`, `{"model":"gpt-6.2-astra"}`, `{"model":"gpt-6.2-astra"}`, `null`, `{}`, `null`} {
		raw, err := bson.Marshal(events[i])
		if err != nil {
			t.Fatal(err)
		}
		var stored Event
		if err := bson.Unmarshal(raw, &stored); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(stored.Wire().Data["author_selection"])
		if err != nil || string(got) != want {
			t.Fatalf("%s generation %d author = %s, %v, want %s", stored.Type, stored.Generation, got, err, want)
		}
	}
}

func TestParticipantSelectionRemainsUnconfirmedWhenStopReplacesTheEnding(t *testing.T) {
	h := newSoloHarness(t, "codex")
	in := selectionRequest(h, Primary)
	ctx := context.Background()
	_, err := h.service.ChangeParticipantSelection(ctx, in)
	requireSelectionRefusal(t, err, "checking_background_work")
	h.eventually("quiet proof for the old process", func() bool {
		var quiet bool
		h.onRunner(func(r *runner) { quiet = r.quiet(Primary) })
		return quiet
	})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.failCancels = 100 })
	if result, err := h.service.ChangeParticipantSelection(ctx, in); err != nil || !result.Changed {
		t.Fatalf("change = %+v, %v", result, err)
	}
	if _, err := h.service.Stop(ctx, "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	stored := h.storedParticipant(Primary)
	if stored.Ending == nil || stored.Ending.Action != endStop || h.ended(stored.ExecutionID) {
		t.Fatalf("the old process should be ending for stop: %+v", stored.Ending)
	}
	view := h.snapshot().Snapshot().Participants[0]
	if view.Agent.Model != in.Model || view.Agent.Effort != in.Effort || view.Selection == nil || view.Selection.Model != "" || view.Selection.Effort != "" {
		t.Fatalf("old process selection = %+v, requested = %+v", view.Selection, view.Agent)
	}

	// A native turn notification can already be in flight when the
	// selection is committed. Its model and effort belong to the old process.
	h.executions.push(stored.ExecutionID, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"late-turn"}}}`+"\n")
	h.eventually("old generation's late turn", func() bool { return h.storedParticipant(Primary).TurnID == "late-turn" })
	if frozen := h.storedParticipant(Primary).TurnSelection; frozen == nil || frozen.Model != "" || frozen.Effort != "" {
		t.Fatalf("late turn inferred the next process's settings: %+v", frozen)
	}
	// A preexisting record may also lack its frozen selection at completion.
	h.onRunner(func(r *runner) { r.conv.Participant(Primary).TurnSelection = nil })
	h.executions.push(stored.ExecutionID, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"late-turn","status":"completed"}}}`+"\n")
	h.eventually("old generation's completed turn", func() bool {
		last := h.storedParticipant(Primary).LastTurn
		return last != nil && last.TurnID == "late-turn"
	})
	if last := h.storedParticipant(Primary).LastTurn; last.Selection.Model != "" || last.Selection.Effort != "" {
		t.Fatalf("last turn inferred the next process's settings: %+v", last.Selection)
	}
	var completed Event
	h.eventually("old generation's completed turn in history", func() bool {
		for _, event := range h.eventsOf(EventAgentTurn) {
			if event.Role == Primary && event.TurnID == "late-turn" && event.Data["phase"] == "completed" {
				completed = event
				return true
			}
		}
		return false
	})
	if completed.Data["model"] != nil || completed.Data["effort"] != nil {
		t.Fatalf("completed turn history inferred the next process's settings: %+v", completed.Data)
	}
}

func TestClaudeEndingPreservesSelection(t *testing.T) {
	t.Run("live selection and messenger", func(t *testing.T) {
		rooms := newRooms(t)
		source, target := rooms.running("sender", true), rooms.running("target", true)
		want := target.storedParticipant(Primary).Spec
		rooms.fault(func(_ *memoryRepository, f *fakeExecutions) { f.slowCancels = true })
		target.onRunner(func(r *runner) { r.endAgent(Primary, AgentIdle, "inactivity") })
		stored := target.storedParticipant(Primary)
		if stored.Ending == nil || stored.Ending.Action != endIdle || rooms.ended(stored.ExecutionID) {
			t.Fatalf("expected live Claude process with inactivity ending, got %+v", stored.Ending)
		}
		view := target.snapshot().Snapshot().Participants[0].Selection
		if view == nil || view.Model != want.Model || view.Effort != want.Effort {
			t.Fatalf("Claude's ending selection = %+v", view)
		}
		list := source.listed("ending-claude")
		if !list.OK || len(list.Sandboxes) != 1 || list.Sandboxes[0].Sandbox != target.name() || list.Sandboxes[0].Model != want.Model {
			t.Fatalf("messenger list = %+v", list)
		}
	})
	t.Run("ending a turn saved by an older release", func(t *testing.T) {
		h := newSoloHarness(t, "claude")
		executionID := h.executionOf(Primary)
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.slowCancels, f.processes[executionID].hold = true, true
		})
		if _, err := h.send("held-turn", Primary, "keep this turn running"); err != nil {
			t.Fatal(err)
		}
		h.eventually("Claude's working turn", func() bool { return h.storedParticipant(Primary).State == AgentWorking })
		participant := h.storedParticipant(Primary)
		want := participant.runningSelection()
		var saveErr error
		h.onRunner(func(r *runner) {
			r.conv.Participant(Primary).TurnSelection = nil
			r.dirty = true
			saveErr = r.save()
		})
		if saveErr != nil {
			t.Fatal(saveErr)
		}
		if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
			t.Fatal(err)
		}
		h.executions.end(executionID, 143)
		h.eventually("Claude stopped", func() bool { return h.snapshot().Status == StatusStopped })
		last := h.snapshot().Snapshot().Participants[0].LastTurn
		if last == nil || last.TurnID != participant.TurnID || last.Selection != want || want.Effort == "" {
			t.Fatalf("last turn = %+v, selection want %+v", last, want)
		}
		turns := h.eventsOf(EventAgentTurn)
		if !slices.ContainsFunc(turns, func(event Event) bool {
			return event.TurnID == participant.TurnID && event.Data["phase"] == "completed" && event.Data["model"] == want.Model && event.Data["effort"] == want.Effort
		}) {
			t.Fatalf("turn events = %+v", turns)
		}
	})
}

func TestParticipantSelectionChecksOnlyFreshBackgroundEvidence(t *testing.T) {
	h := newSoloHarness(t, "codex")
	old := h.storedParticipant(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.silent = map[string]bool{"thread/backgroundTerminals/list": true}
	})
	change := func(code string) {
		_, err := h.service.ChangeParticipantSelection(context.Background(), selectionRequest(h, Primary))
		requireSelectionRefusal(t, err, code)
	}
	change("checking_background_work")
	rpc := h.inspectionRequest(old.ExecutionID)
	h.onRunner(func(r *runner) { r.workMayStart(Primary) })
	h.executions.push(old.ExecutionID, "stdout", fmt.Sprintf(`{"id":%d,"result":{"data":[],"nextCursor":null}}`+"\n", rpc))
	h.eventually("stale answer processed", func() bool { return h.inspectionPending() == 0 })
	change("checking_background_work")
	rpc = h.inspectionRequest(old.ExecutionID)
	h.executions.push(old.ExecutionID, "stdout", fmt.Sprintf(`{"id":%d,"result":{"data":[{"id":"running"}],"nextCursor":null}}`+"\n", rpc))
	h.eventually("busy answer processed", func() bool { return h.inspectionPending() == 0 })
	change("participant_work_pending")
	if stored := h.storedParticipant(Primary); stored.Spec != old.Spec || stored.Ending != nil {
		t.Fatalf("the uncertain or busy process changed: %+v", stored.Spec)
	}
	h.clock.Add(terminalsRecheck)
	change("checking_background_work")
	if next := h.inspectionRequest(old.ExecutionID); next <= rpc {
		t.Fatalf("renewed inspection = %d, previous = %d", next, rpc)
	}
}

func TestParticipantSelectionRefusalsPreserveState(t *testing.T) {
	cases := []struct {
		code  string
		setup func(*runner, *SelectionChangeRequest)
	}{
		{"selection_unsupported", func(r *runner, _ *SelectionChangeRequest) { r.conv.Participant(Primary).Spec.Kind = "claude" }},
		{"invalid_model", func(_ *runner, in *SelectionChangeRequest) { in.Model = "claude-opus-5-5" }},
		{"invalid_effort", func(_ *runner, in *SelectionChangeRequest) { in.Effort = "invalid" }},
		{"participant_not_found", func(_ *runner, in *SelectionChangeRequest) { in.Role = Peer }},
		{"conversation_not_active", func(r *runner, _ *SelectionChangeRequest) { r.conv.Status = StatusProvisioning }},
		{"conversation_not_active", func(r *runner, _ *SelectionChangeRequest) { r.conv.StopStatus = StatusStopped }},
		{"participant_turn_running", func(r *runner, _ *SelectionChangeRequest) { r.conv.Participant(Primary).State = AgentWorking }},
		{"participant_turn_unknown", func(r *runner, _ *SelectionChangeRequest) { r.conv.Participant(Primary).StartUnknown = true }},
		{"participant_start_unsettled", func(r *runner, _ *SelectionChangeRequest) { r.halfStarts[0] = true }},
		{"participant_start_unsettled", func(r *runner, _ *SelectionChangeRequest) { r.conv.Participant(Primary).StartArgv = []string{"codex"} }},
		{"participant_start_unsettled", func(r *runner, _ *SelectionChangeRequest) { r.conv.Participant(Primary).PendingStart = &PendingStart{} }},
		{"participant_ending", func(r *runner, _ *SelectionChangeRequest) {
			r.conv.Participant(Primary).Ending = &Ending{Action: endIdle}
		}},
		{"participant_retiring", func(r *runner, _ *SelectionChangeRequest) {
			r.conv.Participant(Primary).Retiring = []string{"retiring"}
		}},
		{"participant_input_pending", func(r *runner, _ *SelectionChangeRequest) {
			r.conv.Inbox = []InboxEntry{{To: Primary, State: MessageAccepted}}
		}},
		{"participant_input_pending", func(r *runner, _ *SelectionChangeRequest) {
			r.conv.Inbox = []InboxEntry{{To: Primary, State: MessageSending}}
		}},
		{"operation_in_progress", func(r *runner, _ *SelectionChangeRequest) {
			r.conv.Operations = []Operation{{Role: Primary, State: OperationSent}}
		}},
		{"participant_stream_pending", func(r *runner, _ *SelectionChangeRequest) { r.live[0].caughtUp = false }},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			in := selectionRequest(h, Primary)
			var err error
			var unchanged bool
			h.onRunner(func(r *runner) {
				tc.setup(r, &in)
				before := r.conv.View(Primary).Spec
				revision := r.conv.Revision
				_, err = r.changeParticipantSelection(in)
				unchanged = r.conv.View(Primary).Spec == before && r.conv.Revision == revision
			})
			requireSelectionRefusal(t, err, tc.code)
			if !unchanged {
				t.Fatal("the refusal changed settings or wrote conversation state")
			}
		})
	}
	t.Run("closed", func(t *testing.T) {
		h := newSoloHarness(t, "codex")
		in := selectionRequest(h, Primary)
		if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
			t.Fatal(err)
		}
		h.eventually("closed", func() bool { return h.snapshot().Status.Terminal() })
		_, err := h.service.ChangeParticipantSelection(context.Background(), in)
		requireSelectionRefusal(t, err, "conversation_stopped")
	})
}

func TestSelectionResumeWithDifferentThreadIsRefused(t *testing.T) {
	h := newSoloHarness(t, "codex")
	old := h.snapshot().View(Primary)
	stopCodexForSelection(h)
	if _, err := h.service.ChangeParticipantSelection(context.Background(), selectionRequest(h, Primary)); err != nil {
		t.Fatal(err)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"thread/resume": true} })
	if _, err := h.send("wrong-thread", Primary, "next"); err != nil {
		t.Fatal(err)
	}
	var id string
	var resumes []map[string]any
	h.eventually("resume sent", func() bool {
		id = h.executionOf(Primary)
		if id == "" || id == old.ExecutionID {
			return false
		}
		resumes = inputsWithMethod(t, h.executions.process(id), "thread/resume")
		return len(resumes) == 1
	})
	rpc := int64(resumes[0]["id"].(float64))
	h.executions.push(id, "stdout", fmt.Sprintf(`{"id":%d,"result":{"thread":{"id":"unexpected"},"model":"gpt-6.2-astra","reasoningEffort":"xhigh"}}`+"\n", rpc))
	h.eventually("resume failed", func() bool { return h.snapshot().View(Primary).StateReason == "resume_failed" })
	view := h.snapshot().Snapshot().Participants[0]
	process := h.executions.process(id)
	if view.NativeConversationID != old.ConversationID || view.Selection != nil || len(inputsWithMethod(t, process, "thread/start")) != 0 ||
		len(inputsWithMethod(t, process, "turn/start")) != 0 {
		t.Fatalf("wrong resume reported success: %+v", view)
	}
}
