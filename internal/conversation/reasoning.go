package conversation

import "slices"

// Keep only recent keys of the active turn. A native CLI can report the
// same completed item twice at different journal offsets.
const reasoningItemsLimit = 256

func (r *runner) observeReasoning(role Role, a *Participant, o observation) {
	if !a.ConversationStarted || o.source == "" || o.source != a.ConversationID ||
		a.State != AgentWorking || a.TurnID == "" || a.PendingTurn != "" ||
		(o.turnID != "" && o.turnID != a.TurnID) || (o.turnID == "" && a.TurnGap) {
		return
	}
	if slices.Contains(a.ReasoningItems, o.itemID) {
		return
	}
	if len(a.ReasoningItems) == reasoningItemsLimit {
		a.ReasoningItems = a.ReasoningItems[1:]
	}
	a.ReasoningItems = append(a.ReasoningItems, o.itemID)
	data := map[string]any{"item_id": o.itemID, "text": o.text}
	if o.storageCut {
		data["truncated_for_storage"] = true
	}
	r.emit(EventAgentReasoning, role, data)
}
