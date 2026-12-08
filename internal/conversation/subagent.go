package conversation

import (
	"maps"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// The work of a participant's subagents is history only (agent.subagent):
// it never opens, ends or attributes the participant's own turns, tools or
// state. Its events carry the participant's running turn; a child's own
// turn is named in its data.

// resolveSubagent finds the link a row's observation needs before it is
// applied: a row of another Codex thread belongs to the participant only
// through the link of that thread, a Claude task row that does not name
// itself an agent task only through the link of its task. A row whose
// link is not stored stays what it was before (another conversation's row,
// a background task). err: the link could not be read, the row waits.
func (r *runner) resolveSubagent(role Role, o *observation) error {
	a := r.conv.Participant(role)
	foreign := o.source != "" && a.ConversationStarted && a.ConversationID != "" && o.source != a.ConversationID
	switch {
	case foreign && a.Spec.Kind == agents.Codex && childKind(o.kind):
		link, found, err := r.link(role, linkKey(r.conv.ID, role, agents.Codex, "", o.source))
		if err != nil {
			return err
		}
		if found {
			o.child = &link
		}
	case !foreign && a.Spec.Kind == agents.Claude && o.kind == obsSubagent && o.subagent.TaskID != "" && !o.subagent.AgentTask:
		_, found, err := r.link(role, linkKey(r.conv.ID, role, agents.Claude, r.nativeSession(a, o), o.subagent.TaskID))
		if err != nil {
			return err
		}
		o.subagent.Linked = found
	}
	return nil
}

// childKind reports the observations of a child thread kept as its work.
func childKind(kind observationKind) bool {
	switch kind {
	case obsText, obsTool, obsTurnStarted, obsTurnCompleted, obsSubagent:
		return true
	}
	return false
}

// nativeSession is the native conversation a row belongs to.
func (r *runner) nativeSession(a *Participant, o *observation) string {
	if o.source != "" {
		return o.source
	}
	return a.ConversationID
}

// observeSubagent records one subagent observation of the participant's
// own native conversation and the links it proves.
func (r *runner) observeSubagent(role Role, o observation) {
	a := r.conv.Participant(role)
	sub := o.subagent
	switch {
	case sub.TaskID != "" && !sub.AgentTask && !sub.Linked:
		return // a background task of the participant's own (obsBackground)
	case sub.TaskID != "" && sub.AgentTask && sub.Kind == "task_started":
		toolUseID, _ := sub.Data["tool_use_id"].(string)
		r.observeLink(role, SubagentLink{Session: r.nativeSession(a, &o), ChildID: sub.TaskID, ToolUseID: toolUseID, Via: linkTaskStarted})
	}
	r.callLinks(role, sub, r.nativeSession(a, &o))
	data := maps.Clone(sub.Data)
	data["kind"] = sub.Kind
	r.emitInTurn(EventAgentSubagent, role, o.turnID, data)
}

// callLinks adds the links a Codex collab call of thread proves: the
// threads its spawnAgent created, with thread as their parent, and the
// threads a resumeAgent resumed, without a parent.
func (r *runner) callLinks(role Role, sub *subagentObservation, thread string) {
	for _, child := range sub.Spawned {
		r.observeLink(role, SubagentLink{ChildID: child, ParentThreadID: thread, Via: linkSpawn})
	}
	for _, child := range sub.Resumed {
		r.observeLink(role, SubagentLink{ChildID: child, Via: linkResume})
	}
}

// observeChild records one observation of a linked child thread as its
// work. A child's collab call proves the links of its own children.
func (r *runner) observeChild(role Role, o observation) {
	data := map[string]any{"thread_id": o.child.ChildID}
	if o.child.ParentThreadID != "" {
		data["parent_thread_id"] = o.child.ParentThreadID
	}
	switch o.kind {
	case obsText:
		data["kind"], data["text"] = "text", o.text
	case obsTool:
		maps.Copy(data, toolEventData(o.tool))
		data["kind"] = "tool"
	case obsTurnStarted, obsTurnCompleted:
		data["kind"], data["phase"] = "turn", "started"
		if o.kind == obsTurnCompleted {
			data["phase"] = "completed"
		}
		if o.turnID != "" {
			data["child_turn_id"] = o.turnID
		}
		if o.turn != nil && o.turn.Status != "" {
			data["status"] = o.turn.Status
		}
		if o.failure != "" {
			data["failure"] = o.failure
		}
	case obsSubagent:
		r.callLinks(role, o.subagent, o.child.ChildID)
		maps.Copy(data, o.subagent.Data)
		data["kind"] = o.subagent.Kind
		if o.turnID != "" {
			data["child_turn_id"] = o.turnID
		}
	default:
		return
	}
	r.emitInTurn(EventAgentSubagent, role, "", data)
}
