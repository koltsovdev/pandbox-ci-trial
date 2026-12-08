package conversation

// The cost of a Claude result. A result reports its own cost
// per model since the previous result (model_usage_since_last_result) and
// the running cost of the process (total_cost_usd). An empty per-model
// report is not a cost by itself: a successful compaction reports its model
// and cost, while a no-op or refused one ("Not enough messages to compact",
// a failed summary, an interrupted compaction) reports {} and its running
// cost stays where it was (probes compact_*). So {} is a measured 0 only
// when the running cost did not grow since the previous result of the same
// process; a missing or null report, or a model without its cost, stays
// unknown.

// claudeCostFlat reports a result whose per-model report is {} and whose
// running cost is the one of the previous result of the process (none yet:
// 0, the start of the process). A running cost an earlier process carried
// into this one, or one that went back, says nothing: never a 0.
func (a *Participant) claudeCostFlat(turn *turnObservation) bool {
	if !turn.costEmpty || turn.runningCost == nil {
		return false
	}
	previous := 0.0
	if mark := a.UsageMark; mark != nil && mark.Generation == a.Generation && mark.Total.CostUSD != nil {
		previous = *mark.Total.CostUSD
	}
	return *turn.runningCost == previous
}

// claudeCostRead records the running cost of the process's last result:
// the base the next {} report is compared with. Without one the base is 0:
// the running cost only grows within a process, so only a process that has
// cost nothing yet has a flat {} then.
func (a *Participant) claudeCostRead(turn *turnObservation) {
	if turn.runningCost == nil {
		a.UsageMark = nil
		return
	}
	cost := *turn.runningCost
	a.UsageMark = &UsageMark{Generation: a.Generation, Total: Usage{CostUSD: &cost}}
}
