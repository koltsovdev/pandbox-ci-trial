package conversation

import (
	"slices"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// UsageMark is the running token sum of a Codex thread V1 applied last
// (thread/tokenUsage/updated total, metric by metric the highest one read
// of the thread): the base the next figure advances. For Claude it holds
// the total_cost_usd of the last result of the process (usage_claude.go).
type UsageMark struct {
	ThreadID string `bson:"thread_id"`
	// Generation is the process that opened the thread or read the figure;
	// a resumed process confirms it by its first figure.
	Generation int   `bson:"generation"`
	Total      Usage `bson:"total"`
	// Gap: output of the process was lost after this figure; what the lost
	// stretch reported is owed to the totals until a later figure.
	Gap bool `bson:"gap,omitempty"`
	// Behind: metrics whose last figure was below Total (the running sum
	// went back) or missing. Total keeps what V1 counted, but what the
	// provider goes on from is unknown: a turn's advance in them is unknown
	// until a figure reaches Total again.
	Behind []string `bson:"behind,omitempty"`
}

func (m *UsageMark) clone() *UsageMark {
	if m == nil {
		return nil
	}
	copied := *m
	copied.Total = m.Total.clone()
	copied.Behind = slices.Clone(m.Behind)
	return &copied
}

// TurnUsage is what the open Codex turn advanced its thread's running sum
// by so far.
type TurnUsage struct {
	Usage Usage `bson:"usage"`
	// Incomplete: metrics whose advance in this turn V1 does not know (no
	// base at its start, a figure missing or going back).
	Incomplete []string `bson:"incomplete,omitempty"`
	// Gap: output of the turn was lost after its last figure.
	Gap bool `bson:"gap,omitempty"`
}

func (t *TurnUsage) clone() *TurnUsage {
	if t == nil {
		return nil
	}
	return &TurnUsage{Usage: t.Usage.clone(), Incomplete: slices.Clone(t.Incomplete), Gap: t.Gap}
}

// usageObservation is a Codex usage fact: a new thread (its running sum
// starts at zero), or the thread's running sum after a provider response.
type usageObservation struct {
	threadStarted bool
	total         Usage
}

// codexUsageTotal reads tokenUsage.total (the thread's running sum); a
// figure Codex does not report stays nil.
func codexUsageTotal(total *codexTokenBreakdown) Usage {
	if total == nil {
		return Usage{}
	}
	return Usage{InputTokens: total.InputTokens, CachedInputTokens: total.CachedInputTokens, OutputTokens: total.OutputTokens,
		ReasoningOutputTokens: total.ReasoningOutputTokens}
}

// observeUsage applies a Codex usage fact. A turn's usage is the advance
// of its thread's running sum over the turn's figures, never a sum of
// `last` (probe token_usage_per_response): a repeated figure and a
// compaction's context-size figure advance nothing. A resumed process
// repeats the stored sum once under an earlier turn, before the next
// turn's turn/started (right after the thread/resume answer or after the
// turn/start request: a race in codex 0.166 and 0.167 alike); that repeat
// confirms the base and adds nothing, so the thread's history from before
// the conversation is never counted.
func (r *runner) observeUsage(role Role, o observation) {
	a := r.conv.Participant(role)
	if a.Spec.Kind != agents.Codex || o.usage == nil {
		return
	}
	thread := o.source
	if thread == "" {
		thread = a.ConversationID
	}
	metrics := providerMetrics(agents.Codex)
	mark := a.UsageMark
	r.dirty = true
	if o.usage.threadStarted {
		if mark != nil && mark.Gap {
			// What the previous thread's lost output reported is owed for
			// good: no later figure of that thread will be read.
			a.addUsage(Usage{}, metrics)
		}
		zero := Usage{}
		for _, m := range metrics {
			value := int64(0)
			*zero.tokens(m) = &value
		}
		a.UsageMark = &UsageMark{ThreadID: thread, Generation: a.Generation, Total: zero}
		return
	}
	total := o.usage.total
	open := a.State == AgentWorking && a.TurnUsage != nil && o.turnID != "" && o.turnID == a.TurnID
	var advance Usage
	var unknown []string
	switch {
	case mark == nil || mark.ThreadID != thread:
		// No figure of this thread to go on from (an adopted thread, a
		// mark an earlier release dropped): this one is the base. A figure
		// of the open turn has an advance V1 cannot know, and so has one
		// read after lost output (what the lost stretch reported is not
		// in the totals).
		if open || (mark != nil && mark.Gap) {
			unknown = metrics
		}
	case mark.Generation != a.Generation && !open:
		// The repeat of a resumed process: the stored sum, or more when
		// output of the previous process was lost after its last figure.
		for _, m := range metrics {
			switch {
			case !total.known(m) || !mark.Total.known(m) || **total.tokens(m) < **mark.Total.tokens(m):
				unknown = append(unknown, m)
			case **total.tokens(m) > **mark.Total.tokens(m):
				if !mark.Gap {
					unknown = append(unknown, m) // the thread moved without V1
					continue
				}
				value := **total.tokens(m) - **mark.Total.tokens(m)
				*advance.tokens(m) = &value
			}
		}
	case mark.Generation != a.Generation && !mark.Total.zero(metrics):
		// A resumed process's first figure is its open turn's, without the
		// repeat of a stored sum: V1 cannot tell what Codex went on from.
		unknown = metrics
	default:
		for _, m := range metrics {
			if !total.known(m) || !mark.Total.known(m) || **total.tokens(m) < **mark.Total.tokens(m) {
				unknown = append(unknown, m)
				continue
			}
			value := **total.tokens(m) - **mark.Total.tokens(m)
			*advance.tokens(m) = &value
		}
	}
	a.addUsage(advance, unknown)
	if open {
		turn := a.TurnUsage
		for _, m := range metrics {
			if advance.known(m) {
				turn.Usage.add(advance, m)
			}
		}
		turn.Incomplete = mergeMetrics(turn.Incomplete, unknown)
		if mark != nil && mark.ThreadID == thread {
			// Advanced from a kept figure the provider went back from: by how
			// much the provider's own sum moved is unknown.
			turn.Incomplete = mergeMetrics(turn.Incomplete, mark.Behind)
		}
		turn.Gap = false // this running sum covers what was lost before it
	}
	next, behind := total.clone(), []string(nil)
	if mark != nil && mark.ThreadID == thread {
		// A figure that went back (or is missing) is unknown above; the
		// thread's mark keeps what V1 counted until a figure covers it.
		next = mark.Total.highest(total, metrics)
		for _, m := range metrics {
			// Missing: what the provider's sum is now is unknown, as below.
			if total.known(m) && **total.tokens(m) < **next.tokens(m) || !total.known(m) && next.known(m) {
				behind = append(behind, m)
			}
		}
	}
	if !open && a.State == AgentWorking && a.TurnUsage != nil && thread == a.ConversationID {
		// Another turn's figure of the open turn's thread (an ended turn, a
		// turn V1 did not see, a resumed process's repeat): its advance is
		// not this turn's, but where it leaves the thread's sum unknown or
		// behind, the base the open turn advances from is unknown. Merged
		// for good: a later figure does not make what this turn moved known.
		a.TurnUsage.Incomplete = mergeMetrics(a.TurnUsage.Incomplete, mergeMetrics(unknown, behind))
	}
	a.UsageMark = &UsageMark{ThreadID: thread, Generation: a.Generation, Total: next, Behind: behind}
}

// highest is, metric by metric, the larger known figure of u and other.
func (u Usage) highest(other Usage, metrics []string) Usage {
	kept := u.clone()
	for _, m := range metrics {
		if other.known(m) && (!kept.known(m) || **other.tokens(m) > **kept.tokens(m)) {
			value := **other.tokens(m)
			*kept.tokens(m) = &value
		}
	}
	return kept
}

// zero reports every metric of metrics known and 0.
func (u Usage) zero(metrics []string) bool {
	for _, m := range metrics {
		if !u.known(m) || **u.tokens(m) != 0 {
			return false
		}
	}
	return true
}

// usageTurnStarted opens the usage of a Codex turn: its advance is known
// only from a base that nothing lost since, and in a metric only from a
// known figure of it (a running sum without the metric, or without any
// total, gives none) the provider did not go back from (Behind).
func (a *Participant) usageTurnStarted() {
	if a.Spec.Kind != agents.Codex {
		return
	}
	a.TurnUsage = &TurnUsage{}
	metrics := providerMetrics(agents.Codex)
	mark := a.UsageMark
	if mark == nil || mark.ThreadID != a.ConversationID || mark.Gap {
		a.TurnUsage.Incomplete = metrics
		return
	}
	var unknown []string
	for _, m := range metrics {
		if !mark.Total.known(m) {
			unknown = append(unknown, m)
		}
	}
	a.TurnUsage.Incomplete = mergeMetrics(unknown, mark.Behind)
}
