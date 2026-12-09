package mattermost

import (
	"context"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

const codeQuoteStart, codeQuoteEnd = "```\n", "\n```"

// Neutralize mentions and prevent the quoted input from closing a code fence.
var webQuoteText = strings.NewReplacer("@", "@\u200b", "`", "`\u200b", "\x00", "\uFFFD")

func (s *eventSender) postWebInput(ctx context.Context, event conversation.Event) eventResult {
	return s.postAnswer(ctx, answerIdentity{}, webQuoteText.Replace(event.WebInputText()),
		&answerThread{codeQuote: true, rootIdentity: answerIdentity{prefix: "Message from the web:\n"}})
}

func (s *eventSender) postSandboxMessage(ctx context.Context, event conversation.Event) eventResult {
	line := chatintegrations.SandboxMessageHeader(event)
	if line == "" {
		return nil
	}
	// Its continuations use its own thread. The neutral root has no agent
	// identity, anchor or reply route.
	return s.postAnswer(ctx, answerIdentity{}, line+": "+eventText(event, "text"), &answerThread{})
}
