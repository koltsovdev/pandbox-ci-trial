package mobilefeed

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

func series(e Event) ToolSeries {
	return ToolSeries{ToolID: str(e.Data, "tool_id"), Role: e.Role, Generation: e.Generation, ExecutionID: e.ExecutionID}
}

func (r *read) neighbour(e Event, before bool) (*Event, error) {
	s := series(e)
	if !s.Complete() {
		return nil, nil
	}
	// Any nearer match in a contiguous window is conclusive. At the
	// edge use the indexed neighbour, never assume the tool is unpaired.
	var nearest *Event
	local := false
	for _, candidate := range r.windowTools[s] {
		if candidate.Seq == e.Seq {
			local = true
		}
		if before && candidate.Seq < e.Seq && (nearest == nil || candidate.Seq > nearest.Seq) ||
			!before && candidate.Seq > e.Seq && (nearest == nil || candidate.Seq < nearest.Seq) {
			nearest = candidate
		}
	}
	if local && nearest != nil {
		return nearest, nil
	}
	return r.store.FeedToolNeighbour(r.ctx, r.budget, r.id, s, e.Seq, r.floor, r.through, before)
}

// tool resolves a start in a page or either half in changes. A result
// paired to an earlier start never occupies another slot in a page.
func (r *read) tool(e Event, changes bool) (*v.FeedItem, *v.FeedToolDetail, error) {
	if e.Type != c.EventAgentTool {
		return nil, nil, nil
	}
	var result *Event
	var missing string
	var reused *Event
	if !series(e).Complete() {
		missing = v.IncompleteLegacyScope
	}
	switch str(e.Data, "phase") {
	case "completed":
		result = &e
		prev, err := r.neighbour(e, true)
		if err != nil {
			return nil, nil, err
		}
		if prev != nil && str(prev.Data, "phase") == "started" {
			if !changes {
				return nil, nil, nil
			}
			return r.toolPair(*prev, result, nil, "")
		}
		if missing == "" {
			missing = v.IncompleteUnpairedResult
		}
	case "started":
		next, err := r.neighbour(e, false)
		if err != nil {
			return nil, nil, err
		}
		if next != nil {
			if str(next.Data, "phase") == "completed" {
				result = next
			} else {
				reused = next
				missing = v.IncompleteToolIDReused
			}
		}
	default:
		return nil, nil, nil
	}
	return r.toolPair(e, result, reused, missing)
}

var cardTool = regexp.MustCompile(`(^|[^[:alnum:]])(ask_user|close_question|request_merge)$`)
var cardSuccess = regexp.MustCompile(`^(Question #[0-9]+ is (open|closed)\.|Merge request (![0-9]+ is )?#[0-9]+(\.| is not watched))`)

func (r *read) toolPair(start Event, result, reused *Event, missing string) (*v.FeedItem, *v.FeedToolDetail, error) {
	i := row(start, v.FeedTool, "Tool call")
	i.Visibility = visibility(author(start), v.FeedShowTools)
	data := v.FeedToolData{Name: str(start.Data, "name"), StartedAt: stamp(start.Data["started_at"])}
	if str(start.Data, "phase") == "started" {
		if data.StartedAt == nil {
			data.StartedAt = &i.At
		}
		if series(start).Complete() {
			i.ID = fmt.Sprintf("t:%d", start.Seq)
		}
	}
	detail := v.FeedToolDetail{Schema: v.FeedSchema, ID: i.ID, OriginSeq: i.OriginSeq}
	// A completion may repeat only a short copy recovered from ActiveTools.
	// An explicitly empty full value still wins over a recovered value.
	take := func(e Event) {
		if input, ok := e.Data["input"].(string); ok {
			recovered := e.Data["input_recovered"] == true
			if !recovered || detail.Input == nil || detail.InputRecovered {
				detail.Input = &input
				detail.InputRecovered = recovered
			}
		}
		if output, ok := e.Data["output"].(string); ok {
			detail.Output = &output
			detail.OutputShortenedInStorage = nil
			shortened, known := e.Data["truncated_for_storage"].(bool)
			if known || e.Full {
				detail.OutputShortenedInStorage = &shortened
			}
		}
	}
	take(start)
	switch {
	case result != nil:
		revise(&i, *result)
		take(*result)
		if result.Seq != start.Seq && (start.TurnID == "" || start.TurnID != result.TurnID) {
			missing = v.IncompleteCrossTurn
		}
		d := result.Data
		data.Name = cmp.Or(str(d, "name"), data.Name)
		data.CompletedAt = cmp.Or(stamp(d["completed_at"]), &i.UpdatedAt)
		data.StartedAt = cmp.Or(stamp(d["started_at"]), data.StartedAt)
		data.DurationMS = number(d["duration_ms"])
		data.IsError = d["is_error"] == true
		if n := number(d["exit_code"]); n != nil {
			code := int(*n)
			data.ExitCode = &code
		}
		i.State = v.FeedToolCompleted
		if data.IsError || data.ExitCode != nil && *data.ExitCode != 0 {
			i.State = v.FeedToolFailed
		}
	case reused != nil:
		i.State = v.FeedToolEnded
		revise(&i, *reused)
	default:
		i.State = v.FeedToolOpen
		if missing == "" {
			end, reason, err := r.toolEnd(start)
			if err != nil {
				return nil, nil, err
			}
			if end != nil {
				revise(&i, *end)
				if reason == v.IncompleteOutputGap {
					missing = reason
				} else {
					i.State = v.FeedToolEnded
					data.EndedReason = reason
				}
			}
		}
	}
	data.Name = cmp.Or(data.Name, "Tool")
	if cardTool.MatchString(data.Name) && (i.State == v.FeedToolOpen || i.State == v.FeedToolCompleted && detail.Output != nil && cardSuccess.MatchString(*detail.Output)) {
		return nil, nil, nil
	}
	if missing != "" {
		i.Incomplete = &v.Incomplete{ReasonCode: missing}
	}
	if detail.Input != nil {
		data.InputPreview, data.InputTruncated = cut(*detail.Input, v.FeedToolInputPreviewBytes)
	}
	if detail.Output != nil {
		data.OutputPreview, data.OutputTruncated = cut(*detail.Output, v.FeedToolOutputPreviewBytes)
	}
	data.Summary = toolSummary(data)
	data.Description = toolDescription(data.Name, start)
	data.Action = toolAction(start)
	i.Data = data
	if i.State == v.FeedToolOpen {
		i.Liveness = r.liveness(start, missing == v.IncompleteOutputGap)
	}
	detail.Rev = i.Rev
	return &i, &detail, nil
}

func toolSummary(data v.FeedToolData) string {
	target := ""
	switch strings.ToLower(data.Name) {
	case "bash", "shell", "read", "write", "edit", "file_change", "grep", "glob", "web_search":
		s := strings.TrimSpace(data.InputPreview)
		if strings.HasPrefix(s, "{") {
			var args map[string]any
			if json.Unmarshal([]byte(s), &args) == nil {
				target = cmp.Or(str(args, "command"), str(args, "file_path"), str(args, "path"), str(args, "pattern"), str(args, "query"))
				if list, ok := args["command"].([]any); ok {
					parts := []string{}
					for _, arg := range list {
						if part, ok := arg.(string); ok {
							parts = append(parts, part)
						}
					}
					target = strings.Join(parts, " ")
				}
			}
		} else {
			target = s
		}
	}
	summary, _ := cut(strings.Join(strings.Fields(cmp.Or(target, data.Name)), " "), v.FeedToolSummaryBytes)
	return cmp.Or(summary, "Tool")
}

func (r *read) toolEnd(start Event) (*Event, string, error) {
	var first *Event
	var reason string
	through := r.through
	set := func(e *Event, why string) {
		if e != nil && (first == nil || first.Seq > e.Seq) {
			first, reason, through = e, why, e.Seq
		}
	}
	// Codex background shell commands can outlive the turn that started
	// them. The journal does not mark individual yielded calls.
	if start.Agent != "codex" && start.TurnID != "" {
		end, err := r.store.FeedTurnEvent(r.ctx, r.budget, r.id, scope(start), c.EventAgentTurn, "completed", start.Seq, through, false)
		if err != nil {
			return nil, "", err
		}
		set(end, v.FeedToolEndedTurn)
	}
	for _, kind := range []Closing{ClosingProcessEnded, ClosingNewProcess, ClosingConversationEnded} {
		after := start.Seq
		for after < through {
			end, err := r.store.FeedClosingEvent(r.ctx, r.budget, r.id, kind, start.Role, after, through)
			if err != nil {
				return nil, "", err
			}
			if end == nil {
				break
			}
			if kind == ClosingNewProcess && end.Generation <= start.Generation {
				after = end.Seq
				continue
			}
			switch kind {
			case ClosingProcessEnded:
				set(end, v.FeedToolEndedProcess)
			case ClosingNewProcess:
				set(end, v.FeedToolEndedGeneration)
			case ClosingConversationEnded:
				set(end, v.FeedToolEndedConversation)
			}
			break
		}
	}
	if first == nil {
		gap, err := r.store.FeedClosingEvent(r.ctx, r.budget, r.id, ClosingOutputGap, start.Role, start.Seq, through)
		if err != nil {
			return nil, "", err
		}
		set(gap, v.IncompleteOutputGap)
	}
	return first, reason, nil
}

// liveBudget bounds runner lookups across all scans for one response.
// Each scan caches its own successful lookup, including an absent runner.
type liveBudget struct {
	parent   context.Context // independent of the soft journal scan deadline
	lookup   func(context.Context, string, string) *c.Conversation
	attempts int
}

func (b *liveBudget) check(owner, id string) (*c.Conversation, bool) {
	if b.lookup == nil {
		return nil, true
	}
	if b.attempts >= maxLiveAttempts || b.parent.Err() != nil {
		return nil, false
	}
	b.attempts++
	ctx, cancel := context.WithTimeout(b.parent, liveCheckLimit)
	defer cancel()
	state := b.lookup(ctx, owner, id)
	return state, ctx.Err() == nil
}

func (r *read) liveness(e Event, outputGap bool) *v.FeedLiveness {
	// A lost completion can leave the tool in ActiveTools until the process exits.
	if outputGap {
		return &v.FeedLiveness{State: v.FeedLiveUnknown, CheckedThrough: r.through, ReasonCode: v.IncompleteOutputGap}
	}
	l := &v.FeedLiveness{State: v.FeedLiveUnknown, CheckedThrough: r.through}
	if !series(e).Complete() {
		return l
	}
	if r.live != nil {
		state, ok := r.live.check(r.owner, r.id)
		if !ok {
			// A busy runner may answer the next check in this same response.
			return l
		}
		r.state = state
		r.live = nil
	}
	if r.state == nil {
		l.ReasonCode = v.FeedLiveRunnerAbsent
		return l
	}
	if r.state.EventSeq > r.through {
		l.ReasonCode = v.FeedLiveStateAhead
		return l
	}
	a := r.state.Participant(e.Role)
	if r.state.EventSeq < r.through || a == nil || a.Stream == nil || a.Generation != e.Generation || a.ExecutionID != e.ExecutionID {
		return l
	}
	l.ReasonCode = v.FeedLiveNotListed
	if a.ToolsOverflow {
		l.ReasonCode = v.FeedLiveStateCrowded
	}
	for _, tool := range a.ActiveTools {
		if tool.ID != str(e.Data, "tool_id") || tool.TurnID != e.TurnID {
			continue
		}
		switch a.Stream.State {
		case c.StreamAttached:
			l.State, l.ReasonCode = v.FeedLiveRunning, ""
		case c.StreamReconnecting:
			since := a.Stream.Since.UTC()
			l.State, l.ReasonCode, l.ConnectionLostAt = v.FeedLiveReconnecting, "", &since
		}
		break
	}
	return l
}
