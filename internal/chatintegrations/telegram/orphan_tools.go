package telegram

import (
	"context"
	"fmt"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const orphanToolState = "ended without an outcome"

// endTools edits a copy of the card. A later result can still find the
// original invocation and replace its provisional state without counting it twice.
func (card *activityCard) endTools(ended func(runningTool) bool) bool {
	var active, orphaned []runningTool
	for _, tool := range card.running {
		if ended(tool) {
			orphaned = append(orphaned, tool)
		} else {
			active = append(active, tool)
		}
	}
	if len(orphaned) == 0 {
		return false
	}
	all := make([]runningTool, 0, len(card.orphaned)+len(orphaned))
	all = append(all, card.orphaned...)
	card.orphaned = append(all, orphaned...)
	card.running = active
	card.tools += len(orphaned)
	return true
}

func orphanToolRows(tools []runningTool, width int) []string {
	var lines []string
	for i, tool := range tools {
		line := tool.name + " · " + orphanToolState
		rest := len(tools) - i - 1
		if rest == 0 && textWidth(line)+1 <= width {
			return append(lines, line)
		}
		if rest > 0 && textWidth(line)+textWidth(orphanToolCount(rest))+2 <= width {
			lines = append(lines, line)
			width -= textWidth(line) + 1
			continue
		}
		if len(lines) == 0 && len(tools) == 1 {
			line = fitText(tool.name, width-textWidth(" · "+orphanToolState)-1)
			if line != "" {
				return []string{line + " · " + orphanToolState}
			}
		}
		remaining := orphanToolCount(len(tools) - i)
		if textWidth(remaining)+1 <= width {
			lines = append(lines, remaining)
		}
		break
	}
	return lines
}

func orphanToolCount(count int) string {
	if count == 1 {
		return "1 tool " + orphanToolState
	}
	return fmt.Sprintf("%d tools %s", count, orphanToolState)
}

func (s *outputSink) closeOrphanTools(ctx context.Context, event conversation.Event) delivery.Result {
	result := delivery.Result{Outcome: delivery.Ignored}
	history := s.activity()
	if len(history.tools) == 0 {
		return result
	}
	all := event.Type == conversation.EventConversationStatus &&
		conversation.Status(eventString(event, "status")).Terminal()
	if !all && (!event.Role.Valid() || isRoutineAgentStatus(event)) {
		return result
	}
	ended := func(tool runningTool) bool { return all || toolEndedByEvent(tool.key, event) }
	visited := make(map[*activityCard]bool)
	for _, key := range history.tools {
		if !all && !toolEndedByEvent(key, event) {
			continue
		}
		card, _ := history.placement.ToolAnchor(key)
		if card == nil || card.gone || visited[card] {
			continue
		}
		visited[card] = true
		next := *card
		if !next.endTools(ended) {
			continue
		}
		update := s.editActivity(ctx, card, next)
		if card.gone {
			continue
		}
		if update.Outcome != delivery.Delivered {
			update.PartiallyDelivered = result.Outcome == delivery.Delivered
			return update
		}
		result = update
	}
	return result
}

func toolEndedByEvent(key toolInvocation, event conversation.Event) bool {
	if key.Role != event.Role || key.Generation <= 0 {
		return false
	}
	generation := event.Generation
	if event.Type == conversation.EventAgentStatus {
		if recorded, ok := chatintegrations.EventInteger(event.Data["generation"]); ok && recorded > 0 {
			generation = max(generation, int(recorded))
		}
		switch eventString(event, "state") {
		case "exited", string(conversation.AgentIdle), string(conversation.AgentStopped):
			return generation == 0 || key.Generation < generation ||
				key.Generation == generation && (event.ExecutionID == "" || key.ExecutionID == event.ExecutionID)
		}
	}
	return key.Generation < generation
}
