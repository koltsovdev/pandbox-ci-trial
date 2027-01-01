package conversation

import (
	"slices"
)

func (r *runner) observe(role Role, o observation) {
	a := r.conv.Participant(role)
	if o.child != nil {
		r.observeChild(role, o)
		return
	}
	if o.source != "" && a.ConversationStarted && a.ConversationID != "" && o.source != a.ConversationID {
		return // another native conversation (a subagent or child thread) is not this participant's
	}
	switch o.kind {
	case obsConversation:
		if o.model != "" {
			model := o.model
			a.Confirmed.Model = &model
		}
		if o.conversationID != "" && (o.conversationID != a.ConversationID || !a.ConversationStarted) {
			a.ConversationID, a.ConversationStarted = o.conversationID, true
			r.save()
		}
	case obsSubagent:
		r.observeSubagent(role, o)
	case obsText:
		r.emitInTurn(EventAgentText, role, o.turnID, map[string]any{"text": o.text})
	case obsReasoning:
		r.observeReasoning(role, a, o)
	case obsPlan:
		r.observePlan(role, a, o)
	case obsTool:
		// The provider's own attribution wins; otherwise a tool ends in the
		// turn it started in, and starts in the running one.
		turnID := o.turnID
		if index := slices.IndexFunc(a.ActiveTools, func(t ActiveTool) bool { return t.ID == o.tool.ID }); turnID == "" && index >= 0 {
			turnID = a.ActiveTools[index].TurnID
		}
		if turnID == "" {
			turnID = a.TurnID
		}
		switch o.tool.Phase {
		case "started":
			r.workSeen(role)
		case "completed":
			r.terminalEnded(role)
		}
		a.trackTool(o.tool, turnID)
		r.emitInTurn(EventAgentTool, role, turnID, toolEventData(o.tool))
	case obsTurnStarted:
		r.turnStarted(role, o)
	case obsTurnCompleted:
		if !a.TurnGap && o.turn != nil && o.turn.LocalCommand != "" && len(o.turn.MessageIDs) > 0 && len(a.TurnMessages) > 0 && !a.turnEndMatches(o) {
			return // without a gap, a replay of a local command cannot finish another turn
		}
		r.turnEnded(role, o.turnID)
		if o.turnID != "" && a.PendingTurn == o.turnID && o.turnID != a.TurnID {
			// The end of the turn the provider named active while another
			// one was open: that one is over too (its end was lost), and no
			// turn runs now. Neither end is published with figures: the
			// open turn's end is concluded, the named turn's start was never
			// published.
			if a.State == AgentWorking {
				r.closeTurn(role, &turnObservation{Status: "unknown", concluded: true}, "end_not_observed")
			}
			a.hiddenTurnEnded(o.turnID, true) // the named turn ran through a gap: its own end
			a.clearTurn()
			a.PendingTurn, r.dirty = "", true
			r.turnObserved(role)
			r.pump(role)
			return
		}
		if o.turnID != "" && a.TurnID != "" && o.turnID != a.TurnID {
			// The end of another turn, older (replayed) or newer (its start
			// lost in a gap), never ends the open one; the next start of
			// another turn does, as unknown.
			return
		}
		if a.State == AgentWorking && a.TurnGap && !a.turnEndMatches(o) {
			// After lost output this end may be a later turn's (its start was
			// lost too): the open turn ends unknown, without these figures.
			r.closeTurn(role, &turnObservation{Status: "unknown", concluded: true}, "end_not_observed")
			a.clearTurn()
			return
		}
		if o.turnID != "" && o.turnID == a.TurnID {
			a.hiddenTurnEnded(o.turnID, true) // a Codex end names its turn
		}
		if a.State == AgentWorking {
			r.closeTurn(role, o.turn, o.failure)
		}
		if o.turnID == "" || o.turnID == a.TurnID {
			pending := a.PendingTurn
			if a.answeredTurn() {
				// The end of a turn whose start was not seen: no agent.turn
				// (its start was never published), but the saved state
				// loses it, with the cursor past this end, at once.
				r.dirty = true
				if o.turn != nil {
					r.operationTurnEnded(role, a.TurnID, o.turn.Status, true)
				}
			}
			a.clearTurn()
			if pending != "" && pending != o.turnID {
				// The turn the provider named while this one was open runs:
				// a turn whose start V1 has not seen (answeredTurn).
				a.TurnID, a.PendingTurn, r.dirty = pending, "", true
			}
		}
		// A turn that took no input (a compaction) ended, and with any turn
		// end a Codex message is started rather than steered.
		r.turnObserved(role)
		r.pump(role)
	case obsDelivered:
		r.claudeDelivered(role, o.messageID)
	case obsReceived:
		r.claudeReceived(role, o.messageID)
	case obsResumeFailed:
		if !a.ResumeFailed {
			a.ResumeFailed = true
			r.dirty = true
		}
	case obsRPC:
		r.codexResponse(role, o.rpc)
	case obsControl:
		r.claudeOperationAnswered(role, o.control)
	case obsServerRequest:
		// approvalPolicy=never: nobody can answer a prompt in a live conversation.
		id := o.rpc.ID
		r.effect(role, func() {
			r.write(role, codexResponseError(id, "Pandbox conversations do not answer interactive requests"))
		})
		r.emit(EventAgentStatus, role, map[string]any{"state": string(a.State), "reason": "unanswered_request", "method": o.rpc.Method})
	case obsWarning:
		r.emit(EventAgentStatus, role, map[string]any{"state": string(a.State), "reason": "agent_error", "message": o.failure})
	case obsContext:
		r.observeContext(role, o.context)
	case obsUsage:
		r.observeUsage(role, o)
	case obsLimits:
		r.reportLimits(a, o.limits)
	case obsCompact:
		r.observeCompact(role, o.compact)
	case obsBackground:
		r.observeBackground(role, o.background)
	}
}
