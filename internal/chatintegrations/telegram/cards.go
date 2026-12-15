package telegram

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type outputCard struct {
	title  string
	fields []cardField
}

type cardField struct {
	label string
	value string
}

func (c *outputCard) add(label, value string) {
	if value != "" {
		c.fields = append(c.fields, cardField{label, value})
	}
}

func turnCard(event conversation.Event) outputCard {
	title := "Turn outcome unknown"
	switch eventString(event, "status") {
	case "completed":
		title = "Done"
	case "failed":
		title = "Turn failed"
	case "interrupted":
		title = "Interrupted"
	case "lost":
		title = "Turn lost"
	}
	if eventString(event, "kind") == "background" {
		title += " · background turn"
	}
	card := outputCard{title: title}
	model, effort := chatintegrations.TurnSelectionLabels(event)
	card.add("Model", model)
	card.add("Effort", effort)
	if event.Agent == agents.Codex {
		tier := "unknown"
		switch eventString(event, "service_tier") {
		case conversation.ServiceTierFast:
			tier = "⚡ Fast"
		case "default":
			tier = "Default"
		}
		card.add("Service Tier", tier)
	}
	usage := chatintegrations.EventDocument(event.Data["usage"])
	incomplete := event.Data["usage_incomplete"]
	card.add("Input Total", chatintegrations.UsageFigure(usage, incomplete, "input_tokens", false))
	card.add("Output Total", chatintegrations.UsageFigure(usage, incomplete, "output_tokens", false))
	card.add("Cached Total", chatintegrations.UsageFigure(usage, incomplete, "cached_input_tokens", false))
	timing := chatintegrations.EventDuration(event)
	if timing == "" {
		timing = "unknown"
	}
	card.add("Execution time", timing)
	addAdditionalUsage(&card, usage, incomplete)
	failure := eventString(event, "failure")
	if failure == "" {
		failure = strings.ReplaceAll(eventString(event, "reason"), "_", " ")
	}
	card.add("", failure)
	if label, result := localCommandResult(event); result != "" {
		card.add(label, result)
	}
	return card
}

func localCommandResult(event conversation.Event) (string, string) {
	result := eventString(event, "local_command_result")
	if result == "" {
		return "", ""
	}
	label := "Command result"
	if command := eventString(event, "local_command"); command != "" {
		label += " · /" + command
	}
	if event.Data["truncated_for_storage"] == true {
		result += "…"
	}
	return label, result
}

func turnFooter(card outputCard) agentTextBody {
	var timing, selection, usage []cardField
	for _, field := range card.fields {
		switch field.label {
		case "Model":
			field.value = activityLine(field.value, 32)
			selection = append(selection, field)
		case "Effort", "Service Tier":
			field.value = activityLine(field.value, 16)
			selection = append(selection, field)
		case "Input Total", "Output Total", "Cached Total":
			usage = append(usage, field)
		case "Execution time":
			timing = append(timing, field)
		}
	}
	var footer agentBlockRenderer
	footer.writeBold(card.title)
	writeFooterFields(&footer, " · ", timing)
	writeFooterFields(&footer, "\n", selection)
	writeFooterFields(&footer, "\n", usage)
	return footer.body()
}

func writeFooterFields(footer *agentBlockRenderer, separator string, fields []cardField) {
	for _, field := range fields {
		footer.writeText(separator)
		footer.writeBold(field.label)
		footer.writeText(": " + field.value)
		separator = " · "
	}
}

func addAdditionalUsage(card *outputCard, usage map[string]any, incomplete any) {
	for _, field := range []struct{ key, label string }{
		{"cache_creation_input_tokens", "Cache creation tokens"}, {"reasoning_output_tokens", "Reasoning tokens"},
	} {
		if usage[field.key] != nil || chatintegrations.ContainsMetric(incomplete, field.key) {
			card.add(field.label, chatintegrations.UsageFigure(usage, incomplete, field.key, false))
		}
	}
	cost, ok := usage["cost_usd"].(float64)
	switch {
	case ok && cost >= 0 && !math.IsInf(cost, 0):
		value := strconv.FormatFloat(cost, 'f', -1, 64)
		if chatintegrations.ContainsMetric(incomplete, "cost_usd") {
			value = "≈" + value
		}
		card.add("Cost (USD)", value)
	case chatintegrations.ContainsMetric(incomplete, "cost_usd"):
		card.add("Cost (USD)", "unknown")
	}
}

func eventString(event conversation.Event, key string) string {
	value, _ := event.Data[key].(string)
	return value
}

// Cards carry only the bold title entity and no link preview. Keep @mentions inert.
var cardPlainText = strings.NewReplacer("@\u200b", "@\u200b", "@", "@\u200b", "\x00", "")

// cardAgentText is a card with a bold title. The prefix only reserves the
// author line's width.
func cardAgentText(prefix string, card outputCard) agentTextBody {
	title, fields := renderCard(prefix, card)
	return titledAgentBody(title, fields)
}

// renderCard returns the fitted title and the fields that follow it.
func renderCard(prefix string, card outputCard) (string, string) {
	var out strings.Builder
	available := deliveryTextLimit - textWidth(prefix)
	fields := slices.Clone(card.fields)
	// A long tool name cannot crowd out its own input and output.
	titleLimit := available
	if len(fields) != 0 {
		titleLimit /= 4
	}
	title := fitText(cardPlainText.Replace(card.title), titleLimit)
	available -= textWidth(title)
	widths := make([]int, 0, len(fields))
	for i := range fields {
		field := &fields[i]
		field.value = cardPlainText.Replace(field.value)
		widths = append(widths, textWidth(field.value))
		available -= textWidth(field.heading())
	}
	limit := cardFieldLimit(widths, available)
	for _, field := range fields {
		if value := fitText(field.value, limit); value != "" {
			out.WriteString(field.heading())
			out.WriteString(value)
		}
	}
	return title, out.String()
}

func (f cardField) heading() string {
	if f.label == "" {
		return "\n\n"
	}
	return "\n\n" + fitText(cardPlainText.Replace(f.label), 100) + ": "
}

func cardFieldLimit(widths []int, available int) int {
	slices.Sort(widths)
	for i, width := range widths {
		share := available / (len(widths) - i)
		if width > share {
			return share
		}
		available -= width
	}
	return textLimit
}

func fitText(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if textWidth(value) <= limit {
		return value
	}
	if limit == 1 {
		return "…"
	}
	return splitText(value, limit-1)[0] + "…"
}

func (s *outputSink) sendCard(ctx context.Context, current conversation.Conversation, event conversation.Event, card outputCard) delivery.Result {
	author := s.worker.outputAuthorLine(current, event)
	_, result := s.sendActivity(ctx, event.Role, &activityCard{
		body: cardAgentText(author.prefix(), card), author: string(author), format: agentTextOrdinary,
	})
	return result
}

func (c client) editCard(ctx context.Context, chatID, messageID int64, text string, entities ...agentTextEntity) error {
	return c.edit(ctx, editMessage{ChatID: chatID, MessageID: messageID, Text: text, Entities: entities, Preview: &linkPreview{Disabled: true}})
}
