package telegram

import (
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

type authorLine string

func (w *worker) outputAuthorLine(current conversation.Conversation, event conversation.Event) authorLine {
	return telegramAuthorLine(current, event, w.outputPresentation().AuthorDisplay)
}

func telegramAuthorLine(current conversation.Conversation, event conversation.Event, mode installation.ChatAuthorDisplay) authorLine {
	if mode != installation.ChatAuthorLine {
		return ""
	}
	return authorLine(chatintegrations.AuthorLabel(current, event))
}

func (line authorLine) prefix() string {
	if line == "" {
		return ""
	}
	return string(line) + "\n\n"
}

func (line authorLine) entities() []agentTextEntity {
	if line == "" {
		return nil
	}
	return []agentTextEntity{{Type: "bold", Length: textWidth(string(line))}}
}
