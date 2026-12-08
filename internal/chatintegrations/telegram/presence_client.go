package telegram

import (
	"context"
	"errors"
)

type statusMessageAddress struct {
	ChatID    int64 `json:"chat_id"`
	MessageID int64 `json:"message_id"`
}

func (c client) pinStatusMessage(ctx context.Context, address statusMessageAddress) error {
	if address.MessageID <= 0 {
		return errors.New("a Telegram status message ID is required")
	}
	return c.presenceAction(ctx, "pinChatMessage", struct {
		statusMessageAddress
		Quiet bool `json:"disable_notification"`
	}{address, true})
}

func (c client) unpinStatusMessage(ctx context.Context, address statusMessageAddress) error {
	if address.MessageID <= 0 {
		return errors.New("a Telegram status message ID is required")
	}
	return c.presenceAction(ctx, "unpinChatMessage", address)
}

func (c client) sendTyping(ctx context.Context, chatID int64) error {
	return c.presenceAction(ctx, "sendChatAction", struct {
		ChatID int64  `json:"chat_id"`
		Action string `json:"action"`
	}{chatID, "typing"})
}

func (c client) presenceAction(ctx context.Context, method string, input any) error {
	var acknowledged bool
	if err := c.call(ctx, method, input, &acknowledged); err != nil {
		return err
	}
	if !acknowledged {
		return errUnconfirmed
	}
	return nil
}
