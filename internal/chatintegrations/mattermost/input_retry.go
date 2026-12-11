package mattermost

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// Retry the same body and key until Pandbox settles the admission or the
// binding ends. A later refusal can settle an unknown attempt only when
// it proves that the conversation's stored key did not accept the input.
func (w *worker) sendRoomInput(parent context.Context, r *room, target commandTarget, request conversation.SendRequest, title string) error {
	var hadUnknown, toldRetry bool
	for delay := time.Second; parent.Err() == nil; delay = min(delay*2, 30*time.Second) {
		waitFor := delay
		ctx, cancel := context.WithTimeout(parent, inboundTimeout)
		err := w.checkCommandTarget(ctx, r, target)
		if errors.Is(err, errRoomAccessDenied) {
			cancel()
			return err
		}
		if err == nil {
			_, sendErr := w.service.deps.Conversations.SendMessage(ctx, request)
			definite := !hadUnknown
			if hadUnknown && (errors.Is(sendErr, conversation.ErrStopped) || errors.Is(sendErr, conversation.ErrNotFound)) {
				sendErr, definite = w.confirmStoppedInput(ctx, request, sendErr)
			}
			cancel()
			switch {
			case sendErr == nil:
				return nil
			case errors.Is(sendErr, conversation.ErrIdempotencyConflict):
				w.replyToCommand(w.ctx, target.post, "Pandbox already got another version of this message. Check its delivery.")
				return nil
			case errors.Is(sendErr, conversation.ErrInboxFull):
				w.notifyInputRetry(target.post, &toldRetry, "The inbox of "+title+" is full. The message is sent again when it has room.")
			default:
				if reason := chatintegrations.InputRefusal(sendErr); reason != "" {
					if definite {
						text := "Not delivered to " + title + ": " + reason + "."
						if hadUnknown {
							text = "Pandbox could not confirm this message’s outcome. The original room stopped."
						}
						w.replyToCommand(w.ctx, target.post, text)
						return nil
					}
				} else {
					hadUnknown = true
					w.notifyInputRetry(target.post, &toldRetry, "Pandbox has not confirmed this message to "+title+" yet. It is sent again until Pandbox answers.")
				}
			}
			if errors.Is(sendErr, conversation.ErrInboxFull) {
				waitFor = max(waitFor, 5*time.Second)
			}
		} else {
			cancel()
		}
		if !wait(parent, waitFor) {
			break
		}
	}
	return parent.Err()
}

func (w *worker) confirmStoppedInput(ctx context.Context, request conversation.SendRequest, refusal error) (error, bool) {
	conversations := w.service.deps.Conversations
	current, err := conversations.Get(ctx, request.OwnerID, request.ConversationID)
	if errors.Is(err, conversation.ErrNotFound) {
		return err, true
	}
	if err != nil || current.ID != request.ConversationID || !current.Status.Terminal() {
		return refusal, false
	}
	// A live runner can return ErrStopped before its command runs. With a
	// terminal record, SendMessage instead reads the key before refusing.
	_, err = conversations.SendMessage(ctx, request)
	return err, errors.Is(err, conversation.ErrStopped)
}

func (w *worker) notifyInputRetry(source post, told *bool, text string) {
	if !*told {
		*told = true
		w.replyToCommand(w.ctx, source, text)
	}
}
