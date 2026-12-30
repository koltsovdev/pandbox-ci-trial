package mobilefeed

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	c "github.com/koltsovdev/pandbox/internal/conversation"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Only named display fields cross the journal boundary. Nested documents
// arrive as bson.D from Mongo and as maps from freshly recorded events.
func object(value any) map[string]any {
	switch d := value.(type) {
	case map[string]any:
		return d
	case bson.D:
		out := make(map[string]any, len(d))
		for _, field := range d {
			out[field.Key] = field.Value
		}
		return out
	}
	return nil
}

func str(data map[string]any, key string) string {
	s, _ := data[key].(string)
	return s
}

func number(value any) *int64 {
	var n int64
	switch value := value.(type) {
	case int:
		n = int64(value)
	case int32:
		n = int64(value)
	case int64:
		n = value
	default:
		return nil
	}
	return &n
}

func stamp(value any) *time.Time {
	var t time.Time
	switch x := value.(type) {
	case time.Time:
		t = x
	case bson.DateTime:
		t = x.Time()
	case string:
		t, _ = time.Parse(time.RFC3339Nano, x)
	}
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func cut(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

func visibility(filters ...string) v.FeedVisibility { return v.FeedVisibility{AllOf: filters} }
func author(e Event) string {
	if e.Role == c.Primary || e.Role == c.Peer {
		return string(e.Role)
	}
	return v.FeedShowSystem
}

func row(e Event, kind, fallback string) v.FeedItem {
	i := v.FeedItem{ID: fmt.Sprintf("e:%d", e.Seq), Kind: kind, OriginSeq: e.Seq, Rev: e.Seq, At: e.At.UTC(), UpdatedAt: e.At.UTC(), Visibility: visibility(author(e)), FallbackText: fallback}
	if author(e) != v.FeedShowSystem {
		i.Role, i.Agent, i.Generation, i.TurnID = string(e.Role), e.Agent, e.Generation, e.TurnID
	}
	return i
}

func revise(i *v.FeedItem, e Event) {
	if e.Seq > i.Rev {
		i.Rev, i.UpdatedAt = e.Seq, e.At.UTC()
	}
}

// fitText accounts for the envelope and the actual JSON escape cost.
// Cuts are independent of the bytes remaining on a particular page.
func fitText(i *v.FeedItem, text *string, truncated *bool) {
	// Skip measuring small values even at the worst JSON escape cost.
	const (
		envelopeAllowance = 64 << 10
		maxEscapeBytes    = 6 // a JSON Unicode escape
	)
	if len(*text) < (v.FeedItemBytes-envelopeAllowance)/maxEscapeBytes {
		return
	}
	raw := *text
	*text = ""
	*truncated = true
	envelope, _ := json.Marshal(i)
	limit := v.FeedItemBytes - len(envelope)
	// Match encoding/json's string escaping in one pass over a large value.
	for index, ch := range raw {
		size := utf8.RuneLen(ch)
		switch ch {
		case '\n', '\r', '\t', '\b', '\f', '"', '\\':
			size = 2
		case '<', '>', '&', '\u2028', '\u2029':
			size = maxEscapeBytes
		default:
			if ch < 0x20 {
				size = maxEscapeBytes
			}
		}
		limit -= size
		if limit < 0 {
			*text = raw[:index]
			return
		}
	}
	*text, *truncated = raw, false
}

func (r *read) question(number int64) (*v.FeedItem, error) {
	if number <= 0 {
		return nil, nil
	}
	first, err := r.store.FeedQuestionEvent(r.ctx, r.budget, r.id, number, r.floor, r.through, false)
	if err != nil || first == nil {
		return nil, err
	}
	last, err := r.store.FeedQuestionEvent(r.ctx, r.budget, r.id, number, first.Seq, r.through, true)
	if err != nil {
		return nil, err
	}
	if last == nil {
		last = first
	}
	i := row(*first, v.FeedQuestion, "")
	i.ID = fmt.Sprintf("q:%d", number)
	revise(&i, *last)
	i.State = str(last.Data, "phase")
	data := v.FeedQuestionData{Number: number, CardKind: v.FeedCardQuestion, Answer: str(last.Data, "answer"),
		ChoiceLabel: str(last.Data, "choice_label"), CloseReason: str(last.Data, "close_reason")}
	if n := numberField(last.Data, "choice"); n > 0 {
		data.Choice = int(n)
	}
	name := "Question"
	if link := cmp.Or(str(last.Data, "merge_url"), str(first.Data, "merge_url")); link != "" {
		data.CardKind, name = v.FeedCardMergeRequest, "Merge request"
		if u, err := url.Parse(link); err == nil && u.Scheme == "https" && u.Hostname() != "" {
			clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
			data.URL = clean.String()
		}
	}
	data.Text, data.Truncated = cut(cmp.Or(str(last.Data, "question"), str(first.Data, "question")), v.FeedQuestionTextBytes)
	state := strings.ReplaceAll(v.Code(i.State), "_", " ")
	if data.CardKind == v.FeedCardMergeRequest {
		switch i.State {
		case "open":
			state = "open for review"
		case "checks":
			state = "awaiting checks"
		}
	}
	i.FallbackText = fmt.Sprintf("%s #%d %s", name, number, state)
	i.Data = data
	return &i, nil
}

func numberField(data map[string]any, key string) int64 {
	if n := number(data[key]); n != nil {
		return *n
	}
	return 0
}

func scope(e Event) TurnScope {
	return TurnScope{Role: e.Role, Generation: e.Generation, ExecutionID: e.ExecutionID, TurnID: e.TurnID}
}

func (r *read) plan(e Event) (*v.FeedItem, error) {
	turn := scope(e)
	var origin, last *Event
	if turn.TurnID != "" && turn.ExecutionID != "" && turn.Role != "" && turn.Generation > 0 {
		var err error
		origin, err = r.store.FeedTurnEvent(r.ctx, r.budget, r.id, turn, c.EventAgentTurn, "started", r.floor, e.Seq, false)
		if err != nil {
			return nil, err
		}
		if origin == nil {
			origin, err = r.store.FeedTurnEvent(r.ctx, r.budget, r.id, turn, c.EventAgentTodo, "", r.floor, e.Seq, false)
			if err != nil || origin == nil {
				return nil, err
			}
		}
		last, err = r.store.FeedTurnEvent(r.ctx, r.budget, r.id, turn, c.EventAgentTodo, "", origin.Seq-1, r.through, true)
		if err != nil || last == nil {
			return nil, err
		}
	} else if e.Type == c.EventAgentTodo {
		origin, last = &e, &e
	} else {
		return nil, nil
	}
	items, ok := last.PlanItems()
	if !ok {
		return nil, nil
	}
	steps := make([]v.FeedPlanStep, 0, len(items))
	for _, s := range items {
		steps = append(steps, v.FeedPlanStep{Text: s.Text, Status: s.Status})
	}
	i := row(*origin, v.FeedPlan, "Plan")
	revise(&i, *last)
	if origin.Type == c.EventAgentTurn {
		i.ID = fmt.Sprintf("p:%d", origin.Seq)
	} else {
		i.Incomplete = &v.Incomplete{ReasonCode: v.IncompleteTurnStartMissing}
	}
	i.Data = v.FeedPlanFrom(v.FeedPlanKey{Role: i.Role, Generation: i.Generation, TurnID: i.TurnID}, steps)
	return &i, nil
}

// single handles events that have no later revisions.
func single(e Event) *v.FeedItem {
	d := e.Data
	i := row(e, v.FeedNotice, "")
	notice := v.FeedNoticeData{ReasonCode: v.Code(str(d, "reason"))}
	switch e.ForConversations().Type {
	case c.EventAgentText, c.EventAgentReasoning:
		text := str(d, "text")
		if strings.TrimSpace(text) == "" {
			return nil
		}
		i.Kind, i.FallbackText = v.FeedAgentText, "Agent reply"
		if e.Type == c.EventAgentReasoning {
			i.Kind, i.FallbackText = v.FeedThinking, "Thinking"
		}
		data := &v.FeedTextData{Text: text, ShortenedInStorage: d["truncated_for_storage"] == true}
		i.Data = data
		fitText(&i, &data.Text, &data.Truncated)
		i.Data = *data
		return &i
	case c.EventAgentTurn:
		if str(d, "phase") != "completed" {
			return nil
		}
		i.Kind, i.State = v.FeedTurnOutcome, cmp.Or(v.Code(str(d, "status")), "unknown")
		i.FallbackText = "Turn " + i.State
		if i.State == "completed" {
			i.FallbackText = "Turn done"
		}
		data := v.FeedTurnOutcomeData{Status: i.State, ReasonCode: notice.ReasonCode, DurationMS: number(d["duration_ms"]), StartedAt: stamp(d["started_at"]), CompletedAt: stamp(d["completed_at"]), Model: str(d, "model"), Effort: str(d, "effort"), ServiceTier: str(d, "service_tier"), OutputGap: d["output_gap"] == true}
		if result := str(d, "local_command_result"); result != "" {
			data.LocalCommandResult = &result
			i.Data = &data
			fitText(&i, &result, &data.Truncated)
			data.Truncated = data.Truncated || d["truncated_for_storage"] == true
		}
		i.Data = data
		return &i
	case c.EventAgentFileExport:
		name, ok := session.AttachmentName(str(d, "name"))
		size := number(d["size"])
		if !ok || size == nil || *size < 0 || *size > session.MaxUploadBytes {
			return nil
		}
		i.Kind, i.FallbackText = v.FeedFileExport, "Exported file"
		i.Visibility = visibility(v.FeedShowSystem)
		data := v.FeedFileExportData{Name: name, Size: *size}
		if w, h := numberField(d, "width"), numberField(d, "height"); w > 0 && h > 0 {
			data.Width, data.Height = w, h
		}
		i.Data = data
		return &i
	case c.EventConversationStatus:
		switch str(d, "status") {
		case "active":
			if notice.ReasonCode != "" && notice.ReasonCode != "sandbox_ready" {
				return nil
			}
			notice.Code, i.FallbackText = v.FeedNoticeConversationReady, "Conversation ready"
		case "stopped":
			notice.Code, i.FallbackText = v.FeedNoticeConversationStopped, "Conversation stopped"
		case "failed":
			notice.Code, i.FallbackText = v.FeedNoticeConversationFailed, "Conversation failed"
		default:
			return nil
		}
	case c.EventConversationResumed:
		notice.Code, i.FallbackText = v.FeedNoticeConversationResumed, "Conversation resumed"
	case c.EventAgentStatus:
		switch {
		case notice.ReasonCode == "start_failed" || notice.ReasonCode == "agent_error":
			notice.Code, i.FallbackText = v.FeedNoticeAgentFailed, "Agent failed"
		case str(d, "state") == "exited":
			notice.Code, i.FallbackText = v.FeedNoticeAgentExited, "Agent exited"
		case str(d, "state") == "unavailable":
			notice.Code, i.FallbackText = v.FeedNoticeAgentUnavailable, "Agent unavailable"
		default:
			return nil
		}
	case c.EventAgentProcess:
		if e.Generation <= 1 {
			return nil
		}
		notice.Code, i.FallbackText = v.FeedNoticeAgentRestarted, "Agent restarted"
	case c.EventAgentCompact:
		notice.Code, i.FallbackText = v.FeedNoticeContextCompacted, "Context compacted"
	case c.EventAgentOutputGap:
		notice.Code, i.FallbackText = v.FeedNoticeOutputLost, "Agent output was lost"
	case c.EventAgentNotice:
		notice.Code, i.FallbackText = v.FeedNoticeAgentNotice, "System notice"
	case c.EventAgentMessenger:
		notice.Code, i.FallbackText = v.FeedNoticeAgentNotice, "Messenger settings changed"
	case c.EventOperationState:
		if str(d, "kind") != "cancel" {
			return nil
		}
		i.State = str(d, "state")
		switch i.State {
		case v.FeedCancelCompleted:
			i.FallbackText = "Turn canceled"
		case v.FeedCancelFailed:
			i.FallbackText = "Cancel failed"
		case v.FeedCancelUnknown:
			i.FallbackText = "Cancel outcome unknown"
		case v.FeedCancelNoop:
			i.FallbackText = "Nothing to cancel"
		default:
			return nil
		}
		notice.Code, notice.ReasonCode = v.FeedNoticeTurnCancel, v.Code(str(d, "state_reason"))
	case c.EventMessageRefused:
		notice.Code, i.FallbackText = v.FeedNoticeMessageRefused, "Message refused"
		notice.From, notice.To = v.Code(str(d, "from")), v.Code(str(d, "to"))
		notice.ReasonCode = v.Code(str(d, "code"))
	case c.EventSandboxMessageRefused:
		notice.Code, i.FallbackText = v.FeedNoticeSandboxRefused, "Message to another sandbox refused"
		notice.Sandbox, notice.ReasonCode = str(d, "sandbox"), v.Code(str(d, "code"))
	default:
		return nil
	}
	switch e.Type {
	case c.EventAgentCompact:
	case c.EventMessageRefused, c.EventSandboxMessageRefused:
		i.Visibility = visibility(v.FeedShowPeers)
	default:
		i.Visibility = visibility(v.FeedShowSystem)
	}
	i.Data = notice
	return &i
}
