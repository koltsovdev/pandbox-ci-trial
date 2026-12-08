package mattermost

import (
	"strings"
	"unicode/utf8"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type toolOutputCard struct {
	outputCard
	input, output string
}

// Code blocks keep shell syntax and tool results literal. Break embedded
// fences and mentions, and drop NUL before sending the attachment to JSONB.
var toolCodeText = strings.NewReplacer(
	"@", "@\u200b", "\x00", "", "```", "``\u200b`\u200b",
)

func toolCard(event conversation.Event, phase, name, input string) toolOutputCard {
	if name == "" {
		name = "tool"
	}
	card := toolOutputCard{outputCard: newOutputCard("🔧 "+name, cardInfo), input: input}
	card.Footer = "in progress"
	if phase == "completed" {
		card.Color, card.Footer = cardSuccess, chatintegrations.EventDuration(event)
		if card.Footer == "" {
			card.Footer = "duration unknown"
		}
		if event.Data["is_error"] == true {
			card.Color = cardError
		}
		card.output = toolCodeText.Replace(eventText(event, "output"))
	}
	return card
}

const (
	codeFenceStart = "```\n"
	codeFenceEnd   = "\n```"
)

// Fit whole fences inside the visible-text budget, even when the server
// limit requires abbreviating the content. Prefer keeping the input the
// start card already showed when there is still room for the result.
func (c toolOutputCard) fit(width int, keepInput bool) outputCard {
	card := c.outputCard
	// The terminal footer is fixed. Leave a few more runes for the
	// running clock to grow without changing the published input.
	footerWidth := utf8.RuneCountInString(card.Footer)
	if card.Color == cardInfo {
		footerWidth = max(footerWidth, utf8.RuneCountInString("in progress · 0:00:00"))
	}
	footerWidth = min(footerWidth, max(width-utf8.RuneCountInString(card.Title), 0))
	card.Footer = cutCardText(card.Footer, footerWidth)
	width -= footerWidth
	const fenceSize = len(codeFenceStart) + len(codeFenceEnd)
	const minBlock = fenceSize + 1
	blocks := 0
	if c.input != "" {
		blocks++
	}
	if c.output != "" {
		blocks++
	}
	card.Title = cutCardText(card.Title, max(width-blocks*minBlock, min(width, utf8.RuneCountInString("🔧 t"))))
	card.Fallback = card.Title
	width -= utf8.RuneCountInString(card.Title)
	if c.input != "" && width >= minBlock {
		available := width - fenceSize
		inputFits := keepInput && utf8.RuneCountInString(c.input) <= available
		if !inputFits && c.output != "" && width >= 2*minBlock+1 {
			payloadWidth := width - 2*fenceSize - 1
			available = min(payloadWidth-1, max(payloadWidth/2, payloadWidth-utf8.RuneCountInString(c.output)))
		}
		value := cutCardText(c.input, available)
		card.Text = codeFenceStart + value + codeFenceEnd
		width -= fenceSize + utf8.RuneCountInString(value)
	}
	if c.output != "" {
		if width > minBlock {
			card.Text += "\n" + codeFenceStart + cutCardText(c.output, width-fenceSize-1) + codeFenceEnd
		} else if card.Text != "" && width >= 2 {
			card.Text += "\n…"
		}
	}
	if card.Text == "" && blocks > 0 && width > 0 {
		card.Text = "…"
	}
	return card
}

// A start attachment has exactly one fenced input. Cards posted before the
// renderer changed can still be completed in place using their Input field.
func displayedToolInput(card outputCard) string {
	if input, ok := strings.CutPrefix(card.Text, codeFenceStart); ok {
		if input, _, ok := strings.Cut(input, codeFenceEnd); ok {
			return input
		}
	}
	for _, field := range card.Fields {
		if field.Title == "Input" {
			return field.Value
		}
	}
	return ""
}

func displayedToolName(card outputCard) string {
	if name, ok := strings.CutPrefix(card.Title, "🔧 "); ok {
		return name
	}
	if name, ok := strings.CutPrefix(card.Title, "Tool running · "); ok {
		return name
	}
	return ""
}
