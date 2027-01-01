package conversation

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/agents"
)

const (
	selectionChanged       = "selection_changed"
	checkingBackgroundWork = "checking_background_work"
)

type ModelEffort struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type SelectionChangeRequest struct {
	OwnerID, ConversationID string
	Role                    Role
	Model, Effort           string
	Expected                ModelEffort
}

type SelectionChangeResult struct {
	Selection ModelEffort `json:"selection"`
	Changed   bool        `json:"changed"`
}

// SelectionChangeRefusal explains why the requested change cannot be made
// from the current conversation or participant state.
type SelectionChangeRefusal struct {
	Code, Message, State string
}

func (e *SelectionChangeRefusal) Error() string { return e.Message }

// activeCommand finds the owner's conversation and runs its command in
// order with all its other transitions, including Stop.
func (s *Service) activeCommand(ctx context.Context, ownerID, id string, fn func(*runner) error) error {
	p, err := s.load(ctx, ownerID, id)
	if err != nil {
		return err
	}
	if p.Status.Terminal() {
		return &SelectionChangeRefusal{"conversation_stopped", "The conversation has closed", p.PublicStatus()}
	}
	r, err := s.liveRunner(p.ID)
	if err != nil {
		return err
	}
	return r.call(ctx, func() error { return fn(r) })
}

func (r *runner) admitActiveCommand() error {
	if r.conv.ServiceControlled {
		return ErrUnavailable
	}
	if err := r.confirmMemory(); err != nil {
		return err
	}
	if status := r.conv.PublicStatus(); status != string(StatusActive) {
		return &SelectionChangeRefusal{"conversation_not_active", "The conversation is not active", status}
	}
	return nil
}

func (s *Service) ChangeParticipantSelection(ctx context.Context, in SelectionChangeRequest) (SelectionChangeResult, error) {
	if in.OwnerID == "" || in.ConversationID == "" || !in.Role.Valid() || in.Model == "" || in.Effort == "" {
		return SelectionChangeResult{}, ErrInvalidInput
	}
	var result SelectionChangeResult
	err := s.activeCommand(ctx, in.OwnerID, in.ConversationID, func(r *runner) error {
		var err error
		result, err = r.changeParticipantSelection(in)
		return err
	})
	if err != nil {
		return SelectionChangeResult{}, err
	}
	return result, nil
}

// selectionWriteUnconfirmed tells load to read the store directly when a
// selection write may have committed without its acknowledgement.
func (r *runner) selectionWriteUnconfirmed() bool {
	if !r.unsynced {
		return false
	}
	for _, a := range r.conv.Participants {
		before := r.confirmed.View(a.Role)
		if a.Spec.Model != before.Spec.Model || a.Spec.Effort != before.Spec.Effort {
			return true
		}
	}
	return false
}

func (r *runner) changeParticipantSelection(in SelectionChangeRequest) (SelectionChangeResult, error) {
	if err := r.admitActiveCommand(); err != nil {
		return SelectionChangeResult{}, err
	}
	a := r.conv.Participant(in.Role)
	if a == nil {
		return SelectionChangeResult{}, &SelectionChangeRefusal{"participant_not_found", "The participant was not found", ""}
	}
	refuse := func(code, message string) (SelectionChangeResult, error) {
		return SelectionChangeResult{}, &SelectionChangeRefusal{code, message, string(a.State)}
	}
	if a.Spec.Kind != agents.Codex {
		return refuse("selection_unsupported", "This participant does not support model or effort changes")
	}
	present := ModelEffort{Model: a.Spec.Model, Effort: a.Spec.Effort}
	result := SelectionChangeResult{Selection: ModelEffort{Model: in.Model, Effort: in.Effort}}
	if present == result.Selection {
		return result, nil
	}
	catalog, _ := agents.Lookup(a.Spec.Kind)
	model, ok := catalog.Model(in.Model)
	if !ok {
		return refuse("invalid_model", "The model is outside the agent catalogue")
	}
	if _, ok := catalog.Effort(in.Effort); !ok || !model.SupportsEffort {
		return refuse("invalid_effort", "The reasoning effort is unavailable for this model")
	}
	if present != in.Expected {
		return refuse("selection_stale", "The participant's requested model or effort has changed since this selection was shown")
	}
	if err := r.selectionChangeAdmissible(a); err != nil {
		return SelectionChangeResult{}, err
	}
	// endAgent uses the existing endIdle path. In this batch its intent is
	// saved with the spec, and its cancel waits for the save to be confirmed.
	r.batch(func() {
		a.Spec.Model, a.Spec.Effort = in.Model, in.Effort
		r.dirty = true
		if a.State == AgentReady {
			r.endAgent(in.Role, AgentIdle, selectionChanged)
		}
	})
	if r.fenced || r.unconfirmedMemory() {
		return SelectionChangeResult{}, ErrUnconfirmed
	}
	result.Changed = true
	return result, nil
}

func (r *runner) selectionChangeAdmissible(a *Participant) error {
	return r.checkParticipantIdle(a, true)
}

// Changing a selection needs an existing thread. Deletion only needs to
// know that no work or unresolved process remains.
func (r *runner) checkParticipantIdle(a *Participant, requireThread bool) error {
	role := a.Role
	live := r.live[role.index()]
	refuse := func(code, message string) error {
		return &SelectionChangeRefusal{code, message, string(a.State)}
	}
	switch {
	case a.PendingStart != nil || len(a.StartArgv) > 0 || r.halfStarts[role.index()] || a.State == AgentStarting || a.State == AgentRestarting:
		return refuse("participant_start_unsettled", "The participant has an unresolved start")
	case a.Ending != nil:
		return refuse("participant_ending", "The participant's process is ending")
	case len(a.Retiring) > 0:
		return refuse("participant_retiring", "An earlier process of the participant is retiring")
	case a.State == AgentWorking || a.answeredTurn():
		return refuse("participant_turn_running", "The participant has a running turn")
	case r.operationsOpen(role):
		return refuse("operation_in_progress", "The participant has an open operation")
	case r.unconfirmedInput(role):
		return refuse("participant_input_pending", "The participant has input waiting for delivery or confirmation")
	case (a.State == AgentReady || a.State == AgentUnavailable) && (a.turnUnknown() || a.PendingTurn != ""):
		return refuse("participant_turn_unknown", "The participant's current turn is unknown")
	case a.State == AgentIdle:
		return nil
	case a.State == AgentUnavailable:
		if a.Wait != nil || (live != nil && (live.accepting || live.startOwed != nil)) {
			return refuse("participant_start_unsettled", "The participant has an unresolved start")
		}
		// hasProcess excludes unavailable by state alone. A retained
		// execution ID is safe only after its terminal evidence was applied.
		if (requireThread && (!a.ConversationStarted || a.ConversationID == "")) || (a.ExecutionID != "" && !a.ProcessEnded) {
			return refuse("participant_not_ready", "The participant must have a known thread and a settled process")
		}
		// Like an idle selection change, this saves only the Spec. The
		// next user message goes through the usual sandbox recovery checks.
		return nil
	case a.State != AgentReady || !r.hasProcess(role):
		return refuse("participant_not_ready", "The participant is not idle or ready")
	}
	if live == nil || live.generation != a.Generation || !live.caughtUp || r.backlogged.Load() || r.heldOutput.Load() != 0 {
		return refuse("participant_stream_pending", "The participant's output stream is not caught up")
	}
	if !r.quietBesideTerminals(role) {
		return refuse("participant_work_pending", "The participant is still processing work")
	}
	if r.quiet(role) {
		return nil
	}
	r.requestTerminalInspection(role, true)
	if live.terminals.rpc != 0 {
		return refuse(checkingBackgroundWork, "V1 is checking the participant's background work")
	}
	if live.terminals.busy || live.terminals.unsupported {
		return refuse("participant_work_pending", "The participant has background work or V1 cannot rule it out")
	}
	return refuse(checkingBackgroundWork, "V1 is checking the participant's background work")
}
