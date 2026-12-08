package conversation

import (
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// The bound of one conversation document. Full events are
// stored in the document's outbox until they are published, so a stdout row
// is applied only when the document that would hold its events and changes
// still fits MongoDB's limit with the reserve a stop needs. The bound starts
// from the document as the next save would write it now (unsaved changes of
// failed saves and the whole outbox included) and adds an upper bound of
// every row applied since.
const (
	// documentLimit is MongoDB's limit of one document.
	documentLimit = 16 << 20
	// stopReserve is kept free for what a stop or a process end records
	// after the last applied row, also while no event can be published.
	stopReserve = 1 << 20
	// sourceLineLimit bounds a stdout line. A longer line leaves a gap
	// (line_too_long) and only its Codex handshake reply envelope can be read.
	// A line within the bound is stored only when its events fit the document.
	sourceLineLimit = 10 << 20
)

// stateGrowth bounds what a row's observations add to the state besides
// their events. Every component is bounded where it is applied: a started
// tool in ActiveTools (with its short input), a background task, a turn and
// its message IDs, the subagent links a row proves (the threads of a
// spawnAgent or resumeAgent, a Claude agent task; waiting to be stored),
// and the moves of a delivery's fan-out (every unconfirmed message of both
// participants becoming an outcome). The rest of the state has fixed fields.
func stateGrowth(observations []observation) int {
	size := fixedStateGrowth
	for _, o := range observations {
		switch o.kind {
		case obsReasoning:
			size += stringElement("reasoning_items", o.itemID) + 32
		case obsTool:
			size += 2*idLimit + nameLimit + toolInputLimit + 128
		case obsBackground:
			size += 2*idLimit + 64
		case obsTurnStarted, obsTurnCompleted:
			size += idLimit + 64 + turnMessagesLimit*(idLimit+16)
		case obsRPC, obsDelivered:
			size += 2 * inboxMessages * outcomeStateBytes
		case obsSubagent:
			if o.subagent != nil {
				links := len(o.subagent.Spawned) + len(o.subagent.Resumed)
				if o.subagent.TaskID != "" && o.subagent.AgentTask && o.subagent.Kind == "task_started" {
					links++ // a Claude agent task's link
				}
				size += links * linkStateBytes
			}
		}
	}
	return size
}

const (
	// spawnedLimit bounds the threads one spawnAgent or resumeAgent links;
	// a call linking more is not applied (a row beyond the protocol
	// bounds). Another call only names threads, in its data.
	spawnedLimit = 128
	// linkStateBytes bounds one pending subagent link in the state.
	linkStateBytes = 8*idLimit + 256
	// outcomeStateBytes bounds what one message outcome adds to the state.
	outcomeStateBytes = 4 << 10
	// fixedStateGrowth bounds the fixed-size fields a row may set (states,
	// reasons, the cursor, session and thread IDs, usage, timestamps).
	fixedStateGrowth = 4 << 10
)

// candidateSize is the size of the document the next save would write now.
// A document that cannot be encoded counts as full: it fits nothing more.
func (r *runner) candidateSize() int {
	c := r.conv
	c.Revision++
	c.SaveID, c.UpdatedAt, c.OpenSession = strings.Repeat("0", 2*saveIDBytes), r.now(), c.claim()
	c.Outbox, c.EventsOrder = r.unsent, eventsStateFirst
	raw, err := bson.Marshal(c)
	if err != nil {
		r.service.logger.Error("conversation document could not be encoded to measure it", "conversation_id", r.conv.ID, "error", err)
		return r.service.documentLimit
	}
	return len(raw)
}

// rowFits reports whether a row whose events and changes are bounded by
// bytes still fits the document with the stop reserve.
func (r *runner) rowFits(bytes int) bool {
	return r.chunkBase+r.chunkGrowth+bytes <= r.service.documentLimit-r.service.stopReserve
}

// stringElement is the size of one BSON string element: type, key, length,
// value and its terminator.
func stringElement(key, value string) int { return 1 + len(key) + 1 + 4 + len(value) + 1 }

// fullBytes is the exact size of the fields an observation stores whole
// (text, tool input and output, failures, descriptions, tool extras and a
// subagent's record) as BSON elements of one event.
func fullBytes(o observation) int {
	size := 0
	if o.text != "" {
		size += stringElement("text", o.text)
	}
	if o.kind == obsReasoning {
		size += stringElement("item_id", o.itemID)
		if o.storageCut {
			size += len("truncated_for_storage") + 3 // BSON bool type, key, terminator and value
		}
	}
	if o.failure != "" {
		size += stringElement("message", o.failure)
	}
	if o.turn != nil && o.turn.Result != "" {
		size += stringElement("local_command", o.turn.LocalCommand) + stringElement("local_command_result", o.turn.Result)
		if o.turn.ResultCut {
			size += len("truncated_for_storage") + 3
		}
	}
	if o.tool != nil {
		size += stringElement("input", o.tool.Input) + stringElement("output", o.tool.Output)
		for key, value := range o.tool.Extra {
			size += stringElement(key, value)
		}
	}
	if o.background != nil {
		size += stringElement("description", o.background.Description)
	}
	if o.kind == obsPlan {
		raw, err := bson.Marshal(map[string]any{"items": o.plan})
		if err != nil {
			return documentLimit
		}
		size += len(raw)
	}
	if o.subagent != nil {
		raw, err := bson.Marshal(o.subagent.Data)
		if err != nil {
			return documentLimit // never stored
		}
		size += len(raw)
	}
	return size
}
