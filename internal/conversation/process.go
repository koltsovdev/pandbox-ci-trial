package conversation

import (
	"maps"
	"slices"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// The start record (agent.process) says how a process generation was
// started: why, with which settings, argv and instructions. It is built
// with the start intent by the same builders as the process's own argv and
// thread request, rendered for the record (startView) and without a key:
// the process key is never read for it. An MCP server's environment is
// reduced to the names of its variables and the pair role; the
// instructions are marked where they are passed and kept once in the
// record's own field. It is kept in the state (PendingStart) and recorded
// once the runtime confirms the process ran.

// PendingStart is the start record of a generation not confirmed yet.
type PendingStart struct {
	Generation int            `bson:"generation"`
	Data       map[string]any `bson:"data"`
}

// startRecordLimit bounds one start record in the state: V1's own argv,
// settings and instructions.
const startRecordLimit = 64 << 10

// instructionsMark stands in argv for the instructions, kept once in the
// record's own field.
const instructionsMark = "(instructions)"

// startView renders the parts of a start that the process gets as they are
// and the start record does not keep: an MCP server's environment and the
// instructions.
type startView struct{ record bool }

var (
	forProcess = startView{}
	forRecord  = startView{record: true}
)

// server is an MCP server with its environment: the variables themselves
// for the process, their names and the pair role for the record.
func (v startView) server(fields map[string]any, env map[string]string) map[string]any {
	if !v.record {
		fields["env"] = env
		return fields
	}
	fields["env_names"] = slices.Sorted(maps.Keys(env))
	if role, ok := env["PANDBOX_PEER_ROLE"]; ok {
		fields["role"] = role
	}
	return fields
}

func (v startView) instructions(text string) string {
	if v.record {
		return instructionsMark
	}
	return text
}

// pendingStart builds the start record of the generation nextGeneration
// prepared.
func pendingStart(a, other *Participant, reason string, resume bool, tools processTools) *PendingStart {
	settings := map[string]any{"provider": a.Spec.Kind, "model": a.Spec.Model, "effort": a.Spec.Effort, "resume": resume}
	if a.Spec.ServiceTier != "" {
		settings["service_tier"] = a.Spec.ServiceTier
	}
	data := map[string]any{"reason": reason, "settings": settings}
	if tools.channel(other != nil) {
		data["instructions"] = startInstructions(a, other, tools)
	}
	switch a.Spec.Kind {
	case agents.Claude:
		settings["session_id"] = a.ConversationID
		settings["argv"] = claudeArgvAs(a, other, "", resume, tools, forRecord)
	case agents.Codex:
		settings["argv"] = slices.Clone(codexArgv)
		settings["initialize"] = codexInitialize()
		method := "thread/start"
		if a.ConversationID != "" {
			method = "thread/resume"
			settings["thread_id"] = a.ConversationID
		}
		// What V1 will send after the handshake: planned, not a request the
		// process received or accepted.
		settings["thread_request"] = map[string]any{"planned": true, "method": method, "params": codexThreadParamsAs(a, other, "", tools, forRecord)}
	}
	return &PendingStart{Generation: a.Generation, Data: data}
}

// recordStart records the start of the current generation as execution
// id once the runtime confirmed it ran: its pending record becomes an
// agent.process event, saved without the pending record by the caller's
// next save, so it is recorded once. A generation without a pending record
// (one started by a release before it) is not recorded.
func (r *runner) recordStart(role Role, id string) {
	a := r.conv.Participant(role)
	if a.PendingStart == nil || a.PendingStart.Generation != a.Generation || id == "" {
		return
	}
	r.recordExecutionEvent(EventAgentProcess, role, id, maps.Clone(a.PendingStart.Data))
	a.PendingStart, r.dirty = nil, true
}

// recordExecutionEvent attributes events to an execution that the
// participant might not currently hold.
func (r *runner) recordExecutionEvent(kind string, role Role, id string, data map[string]any) Event {
	r.record(kind, role, data)
	last := &r.unsent[len(r.unsent)-1]
	if id != "" && last.ExecutionID != id {
		before := eventSize(*last)
		last.ExecutionID = id
		r.sizeOutbox(eventSize(*last) - before)
	}
	return *last
}
