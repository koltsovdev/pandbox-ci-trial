package conversation

import (
	"encoding/json"
	"reflect"
	"slices"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// Context usage and compaction. A pair process is an ordinary
// execution, so the runtime gives Claude the same managed context channel as
// any other execution: the launcher applies the auto-compact threshold and
// writes "context" and "compact" events to the execution's "claude" stream.
// Codex reports the same facts as app-server notifications on stdout.

// compactMemory bounds the occurrence IDs kept per agent for deduplication.
const compactMemory = 16

// claudeMetadataEvent is one event the runtime writes to the "claude" stream.
type claudeMetadataEvent struct {
	Type         string                   `json:"type"`
	Context      *execution.ClaudeContext `json:"context"`
	OccurrenceID string                   `json:"occurrence_id"`
	Trigger      string                   `json:"trigger"`
	Threshold    *int64                   `json:"threshold"`
	BeforeTokens *int64                   `json:"before_tokens"`
	AfterTokens  *int64                   `json:"after_tokens"`
}

// parseClaudeMetadata turns one "claude" stream chunk into observations. The
// runtime writes one JSON event per chunk; anything else is ignored, since
// this display evidence must never stop the pair.
func parseClaudeMetadata(data []byte) []observation {
	var event claudeMetadataEvent
	if json.Unmarshal(data, &event) != nil {
		return nil
	}
	return event.observations()
}

func (e claudeMetadataEvent) observations() []observation {
	switch {
	case e.Type == "context" && e.Context != nil:
		return []observation{{kind: obsContext, context: e.Context}}
	case e.Type == "compact" && e.OccurrenceID != "" && (e.Trigger == "auto" || e.Trigger == "manual"):
		return []observation{{kind: obsCompact, compact: &compactObservation{OccurrenceID: e.OccurrenceID, Trigger: e.Trigger,
			Threshold: e.Threshold, BeforeTokens: e.BeforeTokens, AfterTokens: e.AfterTokens, Phase: compactCompleted}}}
	}
	return nil
}

// codexContext maps app-server token usage to the context fields. Codex
// counts the last request's tokens as the context in use; the percentage is
// of the model context window, which Codex compacts on its own.
func codexContext(used int64, window *int64) *execution.ClaudeContext {
	if used < 0 {
		return nil
	}
	context := &execution.ClaudeContext{Used: used, PercentageBase: "window"}
	if window != nil && *window > 0 {
		limit := *window
		percentage := used * 100 / limit
		context.Window, context.Limit, context.Percentage = &limit, &limit, &percentage
	}
	return context
}

func (r *runner) observeContext(role Role, context *execution.ClaudeContext) {
	a := r.conv.Participant(role)
	value := *context
	if a.Spec.Kind == agents.Codex {
		value.Model = ""
		if a.Confirmed.Model != nil {
			value.Model = *a.Confirmed.Model
		}
	} else if value.Model == "" {
		value.Model = a.Spec.Model
	}
	if reflect.DeepEqual(a.Context, &value) {
		return
	}
	a.Context = &value
	r.emit(EventAgentContext, role, contextEventData(value))
}

// observeCompact publishes a completed compaction once per occurrence. A
// Claude compaction has one source per trigger: a manual one is the CLI's
// own compact_boundary row, which a compact operation's turn is matched
// with in the order of its output; an auto one is the runtime's metadata
// event, which carries the threshold. The runtime's event about a manual
// one has an ID of its own V1 cannot match with the row, and is not read;
// neither is the row of an auto one.
func (r *runner) observeCompact(role Role, compact *compactObservation) {
	a := r.conv.Participant(role)
	if compact.Phase != compactCompleted || (a.Spec.Kind == agents.Claude && compact.Stdout != (compact.Trigger == "manual")) {
		return
	}
	if slices.Contains(a.Compacts, compact.OccurrenceID) {
		return
	}
	a.Compacts = append(a.Compacts, compact.OccurrenceID)
	if len(a.Compacts) > compactMemory {
		a.Compacts = slices.Clone(a.Compacts[len(a.Compacts)-compactMemory:])
	}
	// A Codex item names its turn, which may not be the one V1 sees open
	// (output lost in a gap); a Claude boundary belongs to the open turn.
	r.emitInTurn(EventAgentCompact, role, compact.TurnID, map[string]any{"occurrence_id": compact.OccurrenceID, "trigger": compact.Trigger,
		"threshold": optional(compact.Threshold), "before_tokens": optional(compact.BeforeTokens), "after_tokens": optional(compact.AfterTokens)})
}

// contextEventData flattens the context into plain event fields; unknown
// values are null, as in the execution's claude_context.
func contextEventData(c execution.ClaudeContext) map[string]any {
	return map[string]any{"model": c.Model, "used": c.Used, "window": optional(c.Window), "threshold": optional(c.Threshold),
		"percentage_base": c.PercentageBase, "limit": optional(c.Limit), "percentage": optional(c.Percentage)}
}

// optional stores a missing value as an untyped nil, which every encoder
// writes as null.
func optional(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}
