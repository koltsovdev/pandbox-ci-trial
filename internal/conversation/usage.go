package conversation

import (
	"slices"

	"github.com/koltsovdev/pandbox/internal/agents"
)

// Turn data: the usage of each turn, the participant's totals
// over the life of the conversation, its last turn, and what its process
// runs with. Everything here changes in the transition that applies the
// provider output it comes from, so it is saved with that output's cursor
// and its agent.turn event, and a replay or a failed save leaves it as the
// stored state has it. The contract is docs/conversation-contract.md
// ("Turn data").
//
// Unknown is never 0. Completeness is per metric: a metric whose
// contribution V1 does not know is listed incomplete, and its figure (when
// present) holds only what V1 knows.

// Usage metrics: the keys of usage, usage_incomplete and the totals.
const (
	metricInput         = "input_tokens"
	metricCached        = "cached_input_tokens"
	metricCacheCreation = "cache_creation_input_tokens"
	metricOutput        = "output_tokens"
	metricReasoning     = "reasoning_output_tokens"
	metricCost          = "cost_usd"
)

// metricOrder is the order metrics are listed in.
var metricOrder = []string{metricInput, metricCached, metricCacheCreation, metricOutput, metricReasoning, metricCost}

// providerMetrics are the metrics a provider reports: Claude a result's
// usage and cost, Codex the thread's running token sum.
func providerMetrics(kind string) []string {
	if kind == agents.Codex {
		return []string{metricInput, metricCached, metricOutput, metricReasoning}
	}
	return []string{metricInput, metricCached, metricCacheCreation, metricOutput, metricCost}
}

// Usage is token usage as a provider reports it; a nil figure is unknown.
// Claude's input_tokens leave cache reads and writes out; Codex's include
// cached_input_tokens, and its output_tokens include reasoning_output_tokens.
type Usage struct {
	InputTokens              *int64   `bson:"input_tokens,omitempty" json:"input_tokens,omitempty"`
	CachedInputTokens        *int64   `bson:"cached_input_tokens,omitempty" json:"cached_input_tokens,omitempty"`
	CacheCreationInputTokens *int64   `bson:"cache_creation_input_tokens,omitempty" json:"cache_creation_input_tokens,omitempty"`
	OutputTokens             *int64   `bson:"output_tokens,omitempty" json:"output_tokens,omitempty"`
	ReasoningOutputTokens    *int64   `bson:"reasoning_output_tokens,omitempty" json:"reasoning_output_tokens,omitempty"`
	CostUSD                  *float64 `bson:"cost_usd,omitempty" json:"cost_usd,omitempty"`
}

// tokens is the token figure of metric m (nil for cost).
func (u *Usage) tokens(m string) **int64 {
	switch m {
	case metricInput:
		return &u.InputTokens
	case metricCached:
		return &u.CachedInputTokens
	case metricCacheCreation:
		return &u.CacheCreationInputTokens
	case metricOutput:
		return &u.OutputTokens
	case metricReasoning:
		return &u.ReasoningOutputTokens
	}
	return nil
}

// known reports whether metric m has a figure.
func (u *Usage) known(m string) bool {
	if m == metricCost {
		return u.CostUSD != nil
	}
	field := u.tokens(m)
	return field != nil && *field != nil
}

// add adds metric m of other to u (other's figure must be known).
func (u *Usage) add(other Usage, m string) {
	if m == metricCost {
		sum := *other.CostUSD
		if u.CostUSD != nil {
			sum += *u.CostUSD
		}
		u.CostUSD = &sum
		return
	}
	field := u.tokens(m)
	sum := **other.tokens(m)
	if *field != nil {
		sum += **field
	}
	*field = &sum
}

// only keeps the figures of the metrics not in incomplete; nil when none.
func (u Usage) only(incomplete []string) *Usage {
	kept, any := Usage{}, false
	for _, m := range metricOrder {
		if u.known(m) && !slices.Contains(incomplete, m) {
			kept.add(u, m)
			any = true
		}
	}
	if !any {
		return nil
	}
	return &kept
}

// data is the usage as event data: only known figures, as Claude's were
// published before turn usage was stored.
func (u Usage) data() map[string]any {
	values := map[string]any{}
	for _, m := range metricOrder {
		switch {
		case m == metricCost && u.CostUSD != nil:
			values[m] = *u.CostUSD
		case m != metricCost && *u.tokens(m) != nil:
			values[m] = **u.tokens(m)
		}
	}
	return values
}

// usageFromData reads usage event data (a Claude result's).
func usageFromData(data map[string]any) Usage {
	var u Usage
	for _, m := range metricOrder {
		switch value := data[m].(type) {
		case int64:
			if m != metricCost {
				v := value
				*u.tokens(m) = &v
			}
		case float64:
			if m == metricCost {
				v := value
				u.CostUSD = &v
			}
		}
	}
	return u
}

func (u Usage) clone() Usage {
	copied := Usage{}
	for _, m := range metricOrder {
		if u.known(m) {
			copied.add(u, m)
		}
	}
	return copied
}

// mergeMetrics returns the union of a and b in metric order.
func mergeMetrics(a, b []string) []string {
	var merged []string
	for _, m := range metricOrder {
		if slices.Contains(a, m) || slices.Contains(b, m) {
			merged = append(merged, m)
		}
	}
	return merged
}

// UsageTotals is a participant's usage over the life of the conversation:
// across idle stops, resumes, process generations and Manager restarts,
// without the native conversation's history from before it. Usage holds
// the sum of every figure V1 knows; Incomplete the metrics with a
// contribution it does not know.
type UsageTotals struct {
	Usage      Usage    `bson:"usage" json:"usage"`
	Incomplete []string `bson:"incomplete,omitempty" json:"incomplete"`
}

func (t *UsageTotals) clone() *UsageTotals {
	if t == nil {
		return nil
	}
	return &UsageTotals{Usage: t.Usage.clone(), Incomplete: slices.Clone(t.Incomplete)}
}

// totals returns the participant's totals to add to. Absent ones are not
// an exact sum (usage_totals of an earlier release, or dropped by one on
// save): they start again incomplete in every metric.
func (a *Participant) totals() *UsageTotals {
	if a.Totals == nil {
		a.Totals = &UsageTotals{Incomplete: providerMetrics(a.Spec.Kind)}
	}
	return a.Totals
}

// addUsage adds the known figures of u and marks incomplete metrics.
func (a *Participant) addUsage(u Usage, incomplete []string) {
	totals := a.totals()
	for _, m := range metricOrder {
		if u.known(m) {
			totals.Usage.add(u, m)
		}
	}
	totals.Incomplete = mergeMetrics(totals.Incomplete, incomplete)
}

// usageTotals is the totals as the snapshot shows them: a Codex thread
// whose output was lost after its last applied figure owes what the lost
// stretch reported until a later figure of the thread is read.
func (a Participant) usageTotals() UsageTotals {
	totals := UsageTotals{Incomplete: providerMetrics(a.Spec.Kind)}
	if a.Totals != nil {
		totals = *a.Totals.clone()
	}
	if a.UsageMark != nil && a.UsageMark.Gap {
		totals.Incomplete = mergeMetrics(totals.Incomplete, providerMetrics(a.Spec.Kind))
	}
	if totals.Incomplete == nil {
		totals.Incomplete = []string{}
	}
	return totals
}

// usageLost records output of the current process that V1 could not apply
// (observationLost). Codex: the running sum read next covers it, so the
// totals owe it only until then, and the open turn's advance is unknown
// unless a later figure of the turn is read. Claude: a result the lost
// output held is gone; inside a turn its end decides (the turn ends
// without figures unless its own result is read), outside one the totals
// are incomplete for good.
func (a *Participant) usageLost() {
	switch {
	case a.Spec.Kind == agents.Codex:
		if a.UsageMark == nil {
			// Lost before any figure (or a new thread's start) was read:
			// there is no base, so what the lost stretch reported can never
			// be told; the next figure only becomes the base.
			a.UsageMark = &UsageMark{ThreadID: a.ConversationID, Generation: a.Generation}
		}
		a.UsageMark.Gap = true
		if a.State == AgentWorking && a.TurnUsage != nil {
			a.TurnUsage.Gap = true
		}
	case a.State != AgentWorking:
		a.addUsage(Usage{}, providerMetrics(a.Spec.Kind))
	}
}

// turnUsage is the usage of the turn closeTurn ends and the metrics it
// does not know, and adds a Claude result's to the totals (a Codex turn's
// advances are added as they are read). An end V1 concluded itself has no
// provider figures: what the provider reported for it after V1 last read
// is unknown. lost: the process ended or is being stopped, so for Codex the
// totals owe that until a later figure of the thread covers it (the repeat
// of a resumed process). A turn whose end was not observed (end_not_observed)
// is in output V1 reads on: the gap before it already owes what it lost,
// and a figure read since covers it.
func (r *runner) turnUsage(a *Participant, turn *turnObservation, native, lost bool) (*Usage, []string) {
	metrics := providerMetrics(a.Spec.Kind)
	if a.Spec.Kind == agents.Codex {
		if lost {
			a.usageLost()
		}
		if a.TurnUsage == nil {
			return nil, metrics // opened by a release without turn usage
		}
		incomplete := a.TurnUsage.Incomplete
		if a.TurnUsage.Gap || !native {
			incomplete = metrics
		}
		return a.TurnUsage.Usage.only(incomplete), incomplete
	}
	if !native {
		a.addUsage(Usage{}, metrics)
		return nil, metrics
	}
	usage := usageFromData(turn.Usage)
	if !usage.known(metricCost) && a.claudeCostFlat(turn) {
		zero := 0.0
		usage.CostUSD = &zero
	}
	a.claudeCostRead(turn)
	var incomplete []string
	for _, m := range metrics {
		if !usage.known(m) {
			incomplete = append(incomplete, m)
		}
	}
	a.addUsage(usage, incomplete)
	return usage.only(nil), incomplete
}
