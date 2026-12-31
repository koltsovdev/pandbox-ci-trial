package conversation

import (
	"slices"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// activeToolMemory bounds the running tools remembered per participant.
const activeToolMemory = 16

// trackTool keeps the running tools: a start is remembered, an end forgets
// it and takes its name, input and start time when the provider did not
// repeat them (Claude's tool_result names only the tool ID).
func (a *Participant) trackTool(tool *toolObservation, turnID string) {
	index := slices.IndexFunc(a.ActiveTools, func(t ActiveTool) bool { return t.ID == tool.ID })
	switch tool.Phase {
	case "started":
		if index >= 0 || tool.ID == "" {
			return
		}
		// The state keeps the short input; the full one is in the start event.
		a.ActiveTools = append(slices.Clone(a.ActiveTools), ActiveTool{ID: tool.ID, TurnID: turnID, Name: tool.Name, Input: bounded(tool.Input, toolInputLimit), StartedAt: tool.StartedAt})
		if len(a.ActiveTools) > activeToolMemory {
			a.ActiveTools, a.ToolsOverflow = a.ActiveTools[len(a.ActiveTools)-activeToolMemory:], true
		}
	case "completed":
		if index < 0 {
			return
		}
		started := a.ActiveTools[index]
		if tool.Name == "" {
			tool.Name = started.Name
		}
		if !tool.InputSent && tool.Input == "" && started.Input != "" {
			tool.Input, tool.Recovered = started.Input, true
		}
		if tool.StartedAt == nil {
			tool.StartedAt = started.StartedAt
		}
		a.ActiveTools = slices.Delete(slices.Clone(a.ActiveTools), index, index+1)
	}
}

// toolEventData flattens one tool observation; unknown values are left out,
// an input or output the CLI sent empty is kept.
func toolEventData(tool *toolObservation) map[string]any {
	data := map[string]any{"tool_id": tool.ID, "phase": tool.Phase, "is_error": tool.IsError}
	for name, value := range map[string]struct {
		text string
		sent bool
	}{"name": {tool.Name, false}, "input": {tool.Input, tool.InputSent}, "output": {tool.Output, tool.OutputSent}} {
		if value.text != "" || value.sent {
			data[name] = value.text
		}
	}
	for name, value := range map[string]*time.Time{"started_at": tool.StartedAt, "completed_at": tool.CompletedAt} {
		if value != nil {
			data[name] = *value
		}
	}
	if duration := toolDuration(tool); duration != nil {
		data["duration_ms"] = *duration
	}
	if tool.ExitCode != nil {
		data["exit_code"] = *tool.ExitCode
	}
	if tool.Recovered {
		data["input_recovered"] = true
	}
	for name, value := range tool.Extra {
		data[name] = value
	}
	return data
}

// toolDuration is the provider's duration of a tool (0 included); without it
// a completed tool with both source times in order gets their difference in
// whole milliseconds: the interval between the tool use and its result, which
// may include waiting. Neither the event time nor the Manager's clock counts;
// otherwise the duration stays unknown.
func toolDuration(tool *toolObservation) *int64 {
	if tool.DurationMS != nil {
		return tool.DurationMS
	}
	if tool.Phase != "completed" || tool.StartedAt == nil || tool.CompletedAt == nil || tool.CompletedAt.Before(*tool.StartedAt) {
		return nil
	}
	duration := tool.CompletedAt.Sub(*tool.StartedAt).Milliseconds()
	return &duration
}

// backgroundMemory bounds the background tasks remembered per participant.
const backgroundMemory = 32

// backgroundUnknown reports background work V1 cannot rule out beyond the
// tasks it lists: more ran than it remembers, or output of the current
// Claude process was lost (Gapped), which may have held a task's start.
// Either holds until the process ends: no row of a Claude process proves
// what a gap hid (a later task list does not show a turn the gap started,
// nor a task that ended in it and owes a turn).
func (a Participant) backgroundUnknown() bool {
	return a.BackgroundOverflow || (a.Spec.Kind == agents.Claude && a.Gapped)
}

// backgroundKnown reports work V1 saw start and outlive its turn: a Claude
// task, or a Codex command. Its end may be in lost output (Gapped), so
// after a gap neither is known to run.
func (a Participant) backgroundKnown() bool {
	if a.State != AgentReady || a.Gapped {
		return false
	}
	if a.Spec.Kind == agents.Codex {
		return !a.ProcessEnded && !a.answeredTurn() &&
			slices.ContainsFunc(a.ActiveTools, func(tool ActiveTool) bool { return tool.Name == "shell" })
	}
	return len(a.Background) != 0
}

// turnUnknown reports a Codex process that may run a turn V1 cannot name:
// its lost output may have hidden a turn's start (TurnHidden), or a start
// of it may still start one (StartUnknown). Nothing V1 can ask the CLI shows
// a running turn (its background terminal list does not), so it is work
// until the process ends, or until the turn that ran through a gap ends
// after it.
func (a Participant) turnUnknown() bool {
	return a.Spec.Kind == agents.Codex && (a.TurnHidden || a.StartUnknown)
}

// endedTurnsLimit bounds EndedTurns. More turns can end while one start
// or steer waits for its answer (a handed notice holds no messages); past
// the bound turnEnded falls back to StartUnknown.
const endedTurnsLimit = 8

// startUnknown records a Codex turn/start of the current process that may
// still start a turn V1 cannot name (StartUnknown).
func (r *runner) startUnknown(role Role) {
	if a := r.conv.Participant(role); a.Spec.Kind == agents.Codex && !a.StartUnknown {
		a.StartUnknown, r.dirty = true, true
	}
}

// turnEnded records the native end of a Codex turn (EndedTurns). Once the
// bound drops an end while a start or steer of V1's (a message's or any
// notice's) is unanswered, that answer may name the dropped turn: a turn it
// names cannot be told from a running one, so the process is work until it
// ends (StartUnknown) and such answers name no turn (codexStartAnswered).
func (r *runner) turnEnded(role Role, turnID string) {
	a := r.conv.Participant(role)
	if a.Spec.Kind != agents.Codex || turnID == "" || slices.Contains(a.EndedTurns, turnID) {
		return
	}
	a.EndedTurns, r.dirty = append(slices.Clone(a.EndedTurns), turnID), true
	if len(a.EndedTurns) > endedTurnsLimit {
		a.EndedTurns = a.EndedTurns[len(a.EndedTurns)-endedTurnsLimit:]
		if r.codexAnswerAwaited(role) {
			r.startUnknown(role)
		}
	}
}

// codexAnswerAwaited reports a turn/start or turn/steer of role's process
// whose answer was not read (an answer that may name a turn): the sending
// message's, or a notice's by its saved request or its request in memory.
func (r *runner) codexAnswerAwaited(role Role) bool {
	if entry := r.sending(role); entry != nil && entry.Send != nil && (entry.Send.Method == "turn/start" || entry.Send.Method == "turn/steer") {
		return true
	}
	a := r.conv.Participant(role)
	if slices.ContainsFunc(a.Notices, func(n OpenNotice) bool {
		return n.SentTo == a.Generation && (n.SentMethod == "turn/start" || n.SentMethod == "turn/steer")
	}) {
		return true
	}
	if live := r.live[role.index()]; live != nil {
		for _, pending := range live.rpc {
			if pending.purpose == "start" || pending.purpose == "steer" {
				return true
			}
		}
	}
	return false
}

// hideTurn records lost output of a Codex process: unless a turn V1 knows
// ran through the gap (observed or confirmed, and still the one that ran
// at an earlier gap), only the process's end settles what it hid.
func (a *Participant) hideTurn() {
	if a.Spec.Kind != agents.Codex {
		return
	}
	running := ""
	if a.State == AgentWorking || a.answeredTurn() {
		running = a.TurnID
	}
	if !a.TurnHidden {
		a.TurnHidden, a.TurnHiddenUntil = true, running
	} else if a.TurnHiddenUntil != running {
		a.TurnHiddenUntil = ""
	}
}

// hiddenTurnEnded clears TurnHidden at the native end, read after the
// gap, of the turn that ran through it: one turn runs at a time, so none
// started in the gap.
func (a *Participant) hiddenTurnEnded(turnID string, native bool) {
	if native && a.TurnHidden && a.TurnHiddenUntil != "" && a.TurnHiddenUntil == turnID {
		a.TurnHidden, a.TurnHiddenUntil = false, ""
	}
}

// observeBackground tracks work that outlives its turn: a Claude task moved
// to the background. Only a task seen starting in the background ends one.
func (r *runner) observeBackground(role Role, task *backgroundObservation) {
	a := r.conv.Participant(role)
	known := slices.Contains(a.Background, task.TaskID)
	switch {
	case task.Phase == "started" && !known:
		a.Background = append(a.Background, task.TaskID)
		if len(a.Background) > backgroundMemory {
			a.Background, a.BackgroundOverflow = slices.Clone(a.Background[len(a.Background)-backgroundMemory:]), true
		}
	case task.Phase == "completed" && known:
		a.Background = slices.DeleteFunc(slices.Clone(a.Background), func(id string) bool { return id == task.TaskID })
		now := r.service.now()
		a.WakeupAt = &now
	default:
		return
	}
	data := map[string]any{"task_id": task.TaskID, "phase": task.Phase}
	if task.Description != "" {
		data["description"] = task.Description
	}
	r.emit(EventAgentBackground, role, data)
}
