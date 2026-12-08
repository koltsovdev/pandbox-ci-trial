package conversation

import (
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// turnStarted opens a turn. A replayed start of the open turn changes
// nothing. The start of another turn while one is open means the end of the
// open one was not seen (lost in an output gap): it is closed as unknown,
// never guessed completed.
func (r *runner) turnStarted(role Role, o observation) {
	a := r.conv.Participant(role)
	r.turnObserved(role)
	a.WakeupAt = nil // the turn a finished background task owed
	r.workMayStart(role)
	defer r.pump(role) // a message that waited for a blocked turn probes again
	if a.State == AgentWorking && a.TurnID == o.turnID {
		return
	}
	a.PendingTurn = "" // a native boundary: the turn that runs is this one
	if a.answeredTurn() && a.TurnID != o.turnID {
		// The turn the provider confirmed is over: another one starts.
		r.operationTurnEnded(role, a.TurnID, "unknown", false)
	}
	if a.State == AgentWorking && a.TurnID != "" {
		r.closeTurn(role, &turnObservation{Status: "unknown", concluded: true}, "end_not_observed")
		a.clearTurn()
	}
	if a.State == AgentReady && a.TurnID != "" && a.TurnID != o.turnID && a.Spec.Kind == agents.Codex {
		// Our turn/start was answered for another turn; the notification wins.
		a.TurnID = ""
	}
	if a.State != AgentReady && a.State != AgentWorking {
		return
	}
	a.TurnID, a.TurnKind, a.TurnStartedAt, a.TurnMessages = o.turnID, o.turn.Kind, o.turn.StartedAt, o.turn.MessageIDs
	if a.Spec.Kind == agents.Claude && len(o.turn.MessageIDs) > 0 {
		// A turn a message of V1's opened: what an interrupt names from now
		// on, also for the turns the CLI starts on its own after it.
		a.InterruptNames = interruptNames(o.turn.MessageIDs)
	}
	selection := a.selectionForProcess()
	a.TurnSelection = &selection
	a.usageTurnStarted()
	a.State, a.StateReason, a.StatePhase = AgentWorking, "", ""
	if current := r.conv.ControlledTurn; current != nil && slices.Contains(a.TurnMessages, current.MessageID) {
		r.controlledStarted(a, current.MessageID, a.TurnID)
	}
	data := map[string]any{"phase": "started", "kind": a.TurnKind}
	if a.TurnStartedAt != nil {
		data["started_at"] = *a.TurnStartedAt
	}
	if len(a.TurnMessages) > 0 {
		data["message_ids"] = a.TurnMessages
	}
	r.emit(EventAgentTurn, role, data)
}

// closeTurn publishes the end of the open turn with what the provider
// reported: its status, times, usage and messages, and the selection it ran
// with. Unknown values are left out, never zero. failure is the provider's
// own failure text. An end V1 concludes itself (the process exited, the
// conversation stopped) has a nil turn or no provider figures and names its
// reason instead: it is not a provider failure. The same transition makes
// it the participant's last turn and adds its usage to the totals.
// usage_incomplete names the metrics V1 does not know for that turn.
func (r *runner) closeTurn(role Role, turn *turnObservation, failure string) {
	a := r.conv.Participant(role)
	native := turn != nil && !turn.concluded
	reason := ""
	if turn == nil {
		turn, reason, failure = &turnObservation{Status: "lost"}, failure, ""
	} else if turn.concluded {
		reason, failure = failure, ""
	}
	data := map[string]any{"phase": "completed", "status": turn.Status, "kind": a.TurnKind}
	selection := a.selectionForProcess()
	if a.TurnSelection != nil {
		selection = *a.TurnSelection
	}
	for name, value := range map[string]string{"model": selection.Model, "effort": selection.Effort, "service_tier": selection.ServiceTier} {
		if value != "" {
			data[name] = value
		}
	}
	if a.TurnGap {
		// Output of this turn was lost: its end may be a later turn's.
		data["output_gap"] = true
	}
	started := a.TurnStartedAt
	if started == nil {
		started = turn.StartedAt
	}
	completed := turn.CompletedAt
	if completed == nil && started != nil && turn.DurationMS != nil {
		at := started.Add(time.Duration(*turn.DurationMS) * time.Millisecond)
		completed = &at
	}
	for name, value := range map[string]*time.Time{"started_at": started, "completed_at": completed} {
		if value != nil {
			data[name] = *value
		}
	}
	if turn.DurationMS != nil {
		data["duration_ms"] = *turn.DurationMS
	}
	usage, incomplete := r.turnUsage(a, turn, native, !native && reason != "end_not_observed")
	if usage != nil {
		// Claude: as the result reported it, and a
		// measured 0 of an empty cost report (usage_claude.go).
		data["usage"] = usage.data()
	}
	if len(incomplete) > 0 {
		data["usage_incomplete"] = incomplete
	}
	messages := turn.MessageIDs
	if len(messages) == 0 {
		messages = a.TurnMessages
	}
	if len(messages) > 0 {
		data["message_ids"] = messages
	}
	if failure != "" {
		data["failure"] = failure // whole; the short view and LastTurn bound it
	}
	if turn.Result != "" {
		data["local_command"], data["local_command_result"] = turn.LocalCommand, turn.Result
		if turn.ResultCut {
			data["truncated_for_storage"] = true
		}
	}
	if reason != "" {
		data["reason"] = reason
	}
	last := &LastTurn{TurnID: a.TurnID, Generation: a.Generation, Kind: a.TurnKind, Status: turn.Status, Selection: selection,
		StartedAt: cloneTime(started), CompletedAt: cloneTime(completed), Usage: usage, UsageIncomplete: slices.Clone(incomplete), OutputGap: a.TurnGap, Reason: reason}
	if turn.DurationMS != nil {
		duration := *turn.DurationMS
		last.DurationMS = &duration
	}
	if failure == "" && turn.Status != "completed" {
		failure = turn.Result
	}
	last.Failure = boundedFailure(failure)
	a.LastTurn = last
	a.State = AgentReady
	r.controlledEnded(last)
	r.emit(EventAgentTurn, role, data)
	r.operationTurnEnded(role, a.TurnID, turn.Status, native)
}

// turnEndMatches reports that a turn end names the open turn itself: its
// native turn ID (Codex), or one of the messages the turn consumed (Claude).
func (a *Participant) turnEndMatches(o observation) bool {
	if o.turnID != "" {
		return o.turnID == a.TurnID
	}
	if o.turn == nil {
		return false
	}
	for _, id := range o.turn.MessageIDs {
		if slices.Contains(a.TurnMessages, id) {
			return true
		}
	}
	return false
}

// answeredTurn reports a Codex turn the provider named running (its start
// or steer answer, a refusal naming the active turn) whose start V1 did not
// see (lost in a gap, or not read yet) and whose end it has not seen: the
// participant is ready, yet the turn is work.
func (a Participant) answeredTurn() bool {
	return a.Spec.Kind == agents.Codex && a.State == AgentReady && a.TurnID != ""
}

// noTurnRuns applies a steer into target refused because no turn runs: the
// turn only answered (answeredTurn) is over when it is that target (a
// refusal of an older request leaves a later answer alone); an observed
// turn ends only by its own observation. The provider answered after
// everything it printed before, a lost stretch included: no turn a gap
// hid runs (TurnHidden), and one starting later is read. Saved with the
// refusal.
func (r *runner) noTurnRuns(a *Participant, target string) {
	if a.TurnHidden {
		a.TurnHidden, a.TurnHiddenUntil, r.dirty = false, "", true
	}
	if a.answeredTurn() && a.TurnID == target {
		r.operationTurnEnded(a.Role, a.TurnID, "unknown", false)
		a.clearTurn()
		r.dirty = true
	}
	if a.PendingTurn != "" && a.PendingTurn == target {
		a.PendingTurn, r.dirty = "", true // the turn it named is over
	}
}

func (a *Participant) clearTurn() {
	a.TurnID, a.TurnKind, a.TurnStartedAt, a.TurnMessages, a.TurnSelection, a.TurnGap = "", "", nil, nil, nil, false
	a.TurnUsage = nil
	a.ReasoningItems = nil
}
