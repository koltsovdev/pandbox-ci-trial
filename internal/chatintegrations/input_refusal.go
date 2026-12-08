package chatintegrations

import (
	"errors"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

func InputRefusal(err error) string {
	switch {
	case errors.Is(err, conversation.ErrStopped), errors.Is(err, conversation.ErrUnavailable):
		return "the conversation is stopped"
	case errors.Is(err, conversation.ErrNotFound):
		return "the conversation no longer exists in Pandbox"
	case errors.Is(err, conversation.ErrMessageTooLarge):
		return "the message is too large for one input of the agent"
	case errors.Is(err, conversation.ErrUnsupportedCommand):
		return "/clear, /reset and /new are not supported"
	case errors.Is(err, conversation.ErrTurnNotCancelable):
		return "the running turn cannot be canceled separately"
	case errors.Is(err, conversation.ErrInvalidInput):
		return "the message request was refused"
	}
	return ""
}
