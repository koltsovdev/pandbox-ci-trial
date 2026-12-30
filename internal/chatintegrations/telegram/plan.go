package telegram

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

var errMessageEditUnavailable = errors.New("the Telegram message is unavailable for editing")

func messageEditUnavailable(description string) bool {
	return description == editNotFoundDescription ||
		description == "Bad Request: message can't be edited"
}

type planTurn struct {
	execution  string
	id         string
	generation int
}

type planPost struct {
	turn              planTurn
	id                int64
	digest            [sha256.Size]byte
	closed            bool
	afterGap          bool
	author            authorLine
	format            agentTextFormat
	writeSeq          uint64
	part              textPart
	possibleDuplicate bool
}

type planHistory struct {
	link  linkedRoom
	posts map[conversation.Role]planPost
}

func planTurnFor(conversationID string, event conversation.Event) (planTurn, bool) {
	if event.Agent != agents.Codex || (event.Role != conversation.Primary && event.Role != conversation.Peer) ||
		conversationID == "" || event.ConversationID != conversationID ||
		event.ExecutionID == "" || event.TurnID == "" || event.Generation < 1 {
		return planTurn{}, false
	}
	return planTurn{event.ExecutionID, event.TurnID, event.Generation}, true
}

// Keep at most one post per role on this exact link generation. Successive
// readers within a worker share it, so retries keep the edit by message ID.
func (s *outputSink) planStates() map[conversation.Role]planPost {
	if s.plans == nil {
		current := linkedRoom{s.link, s.generation}
		history := &s.room.plans
		if history.link != current || history.posts == nil {
			*history = planHistory{current, make(map[conversation.Role]planPost, 2)}
		}
		s.plans = history.posts
	}
	return s.plans
}

func (s *outputSink) observePlanTurn(conversationID string, event conversation.Event) {
	turn, ok := planTurnFor(conversationID, event)
	if !ok || conversationID != s.link.ConversationID {
		return
	}
	plans := s.planStates()
	state := plans[event.Role]
	if turn.generation < state.turn.generation {
		return
	}
	switch eventString(event, "phase") {
	case "started":
		if state.turn != turn {
			plans[event.Role] = planPost{turn: turn}
		}
	case "completed":
		if state.turn == (planTurn{}) || state.turn == turn || state.afterGap || turn.generation > state.turn.generation {
			plans[event.Role] = planPost{turn: turn, closed: true}
		}
	}
}

func (s *outputSink) observePlanGap() {
	plans := s.planStates()
	for role, state := range plans {
		state.afterGap = true
		plans[role] = state
	}
}

func (s *outputSink) sendPlan(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	ignored := delivery.Result{Outcome: delivery.Ignored}
	turn, ok := planTurnFor(current.ID, event)
	if !ok || current.ID != s.link.ConversationID {
		return ignored
	}
	items, ok := event.PlanItems()
	if !ok {
		return ignored
	}
	plans := s.planStates()
	state := plans[event.Role]
	if state.turn != turn {
		if turn.generation < state.turn.generation ||
			(state.turn != (planTurn{}) && !state.afterGap && turn.generation == state.turn.generation) {
			return ignored
		}
		state = planPost{turn: turn}
	}
	if state.closed {
		return ignored
	}
	state.afterGap = false
	plans[event.Role] = state
	if len(items) == 0 && state.id == 0 {
		return ignored
	}

	if state.writeSeq != event.Seq {
		state.writeSeq, state.part = event.Seq, textPart{}
		if state.id == 0 {
			state.author = s.worker.outputAuthorLine(current, event)
			state.format = agentTextRich
		}
	}
	content := renderPlan(state.author, items)
	digest := sha256.Sum256([]byte(content.plain))
	if state.id > 0 && digest == state.digest {
		return ignored
	}
	return s.writePlan(ctx, plans, event.Role, state, content, digest)
}

func (s *outputSink) writePlan(ctx context.Context, plans map[conversation.Role]planPost, role conversation.Role,
	state planPost, content agentTextRender, digest [sha256.Size]byte) delivery.Result {
	if state.part.terminal() {
		return state.part.result
	}
	var marked bool
	if state.id == 0 {
		marked = state.part.state == textPartUncertain || s.isRetainedHead(state.writeSeq)
		state.possibleDuplicate = marked
	}
	if state.possibleDuplicate {
		content = content.markPossibleDuplicate()
	}
	var result delivery.Result
	if state.id == 0 {
		var posted message
		posted, state.format, result = s.createAgentText(ctx, content, state.format, false, state.part.state == textPartUncertain)
		result = s.finishMarkedCreate(state.writeSeq, marked, result)
		result = state.part.observe(result, true)
		state.id = posted.ID
		if result.Outcome == delivery.Delivered {
			s.rememberAgentPost(posted.ID, role)
		}
	} else {
		state.format, result = s.editAgentText(ctx, state.id, content, state.format, state.part.state == textPartUncertain)
		lost := lostAgentTextTarget(result)
		result = state.part.observeEdit(result, lost)
		if lost && result.Outcome == delivery.Refused {
			state.closed = true
			plans[role] = state
			return delivery.Result{Outcome: delivery.Ignored}
		}
	}
	if result.Outcome == delivery.Delivered {
		state.digest = digest
		state.part = textPart{}
	}
	plans[role] = state
	return result
}

func planLine(item conversation.PlanItem) string {
	marker := "☐"
	switch item.Status {
	case conversation.PlanInProgress:
		marker = "◐"
	case conversation.PlanCompleted:
		marker = "☑"
	}
	text := strings.Join(strings.Fields(item.Text), " ")
	return marker + " " + cardPlainText.Replace(text)
}

func renderPlan(author authorLine, items []conversation.PlanItem) agentTextRender {
	const title = "Plan"
	available := deliveryTextLimit - textWidth(author.prefix()+title+"\n\n")
	body := titleAgentText(title).append(plainAgentText(renderPlanSteps(available, items)))
	return composeAgentText(body, string(author), agentTextBody{}, time.Time{})
}

// Fit whole literal steps in Telegram's budget, including an omitted-step
// count when necessary. The rich and ordinary payloads use the same rows.
func renderPlanSteps(limit int, items []conversation.PlanItem) string {
	if len(items) == 0 {
		return "Plan cleared"
	}
	type lineEnd struct{ bytes, width int }
	ends := []lineEnd{{}}
	var body strings.Builder
	for _, item := range items {
		line := planLine(item)
		if body.Len() != 0 {
			line = "\n" + line
		}
		width := ends[len(ends)-1].width + textWidth(line)
		if width > limit {
			break
		}
		body.WriteString(line)
		ends = append(ends, lineEnd{body.Len(), width})
	}
	shown := len(ends) - 1
	if shown == len(items) {
		return body.String()
	}
	for ; shown > 0; shown-- {
		hidden := "\n" + hiddenPlanSteps(len(items)-shown)
		end := ends[shown]
		if end.width+textWidth(hidden) <= limit {
			return body.String()[:end.bytes] + hidden
		}
	}
	return hiddenPlanSteps(len(items))
}

func hiddenPlanSteps(count int) string {
	if count == 1 {
		return "… 1 step hidden"
	}
	return fmt.Sprintf("… %d steps hidden", count)
}
