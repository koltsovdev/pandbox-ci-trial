package telegram

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

var (
	errRichUnsupported    = errors.New("this Telegram Bot API does not support rich messages")
	errRichContentRefused = errors.New("rich message content was refused by Telegram")
)

type agentTextFormat uint8

const (
	agentTextRich agentTextFormat = iota
	agentTextOrdinary
)

type inputRichMessage struct {
	HTML                string `json:"html"`
	SkipEntityDetection bool   `json:"skip_entity_detection"`
}

// These exact responses come from older Bot API servers. A generic 404 or
// generic parse errors do not authorize a fallback to a second format.
func richControlRefused(method string, status int, description string) bool {
	switch method {
	case "sendRichMessage":
		return status == http.StatusNotFound && description == "Not Found: method not found"
	case "editMessageText":
		return status == http.StatusBadRequest && description == "Bad Request: message text is empty"
	default:
		return false
	}
}

// As with the unsupported-method fallback, use only definite provider
// responses. Other 400s can describe the chat or access to it.
func richContentRefused(method string, status int, description string) bool {
	if method != "sendRichMessage" && method != "editMessageText" || status != http.StatusBadRequest {
		return false
	}
	switch description {
	case "Bad Request: rich message must be non-empty",
		"Bad Request: can't parse rich message JSON object",
		"Bad Request: object expected as rich message":
		return true
	}
	const parseFailure = "Bad Request: can't parse rich message"
	return description == parseFailure || strings.HasPrefix(description, parseFailure+": ")
}

// attempt paces and authorizes each request separately. In particular, a 429
// on the ordinary attempt must not go back to making rich requests.
func tryAgentTextFormat(format agentTextFormat, contentFallback bool, attempt func(agentTextFormat) error) (agentTextFormat, error) {
	err := attempt(format)
	if format == agentTextRich && (errors.Is(err, errRichUnsupported) || contentFallback && agentTextPayloadRefused(err)) {
		format = agentTextOrdinary
		err = attempt(format)
	}
	return format, err
}

func agentTextPayloadRefused(err error) bool {
	if errors.Is(err, errRichContentRefused) || errors.Is(err, errMessagePayloadRefused) {
		return true
	}
	var refusal apiRefusal
	return errors.As(err, &refusal) && refusal.code == http.StatusRequestEntityTooLarge
}

type agentTextRequest struct {
	ChatID    int64             `json:"chat_id"`
	ThreadID  int64             `json:"message_thread_id,omitempty"`
	MessageID int64             `json:"message_id,omitempty"`
	Rich      *inputRichMessage `json:"rich_message,omitempty"`
	Text      string            `json:"text,omitempty"`
	Entities  []agentTextEntity `json:"entities,omitempty"`
	Preview   *linkPreview      `json:"link_preview_options,omitempty"`
}

func (request *agentTextRequest) setText(content agentTextRender, format agentTextFormat) {
	if format == agentTextRich {
		request.Rich = &inputRichMessage{HTML: content.rich, SkipEntityDetection: true}
		return
	}
	request.Text, request.Entities = content.plain, content.entities
	request.Preview = &linkPreview{Disabled: true}
}

func (c client) sendAgentText(ctx context.Context, chatID, threadID int64, content agentTextRender, format agentTextFormat) (message, error) {
	request := agentTextRequest{ChatID: chatID, ThreadID: threadID}
	request.setText(content, format)
	method := "sendRichMessage"
	if format == agentTextOrdinary {
		method = "sendMessage"
	}
	var posted message
	if err := c.call(ctx, method, request, &posted); err != nil {
		return message{}, err
	}
	if posted.ID <= 0 || posted.Chat.ID != chatID {
		return message{}, errUnconfirmed
	}
	return posted, nil
}

func (c client) editAgentText(ctx context.Context, chatID, messageID int64, content agentTextRender, format agentTextFormat) error {
	request := agentTextRequest{ChatID: chatID, MessageID: messageID}
	request.setText(content, format)
	var updated message
	err := c.call(ctx, "editMessageText", request, &updated)
	if errors.Is(err, errMessageNotModified) {
		return nil
	}
	if err == nil && (updated.ID != messageID || updated.Chat.ID != chatID) {
		return errUnconfirmed
	}
	return err
}

func (s *outputSink) createAgentText(ctx context.Context, content agentTextRender, format agentTextFormat, visiblePrefix, contentFallback bool) (message, agentTextFormat, delivery.Result) {
	if s.worker.richUnavailable.Load() {
		format = agentTextOrdinary
	}
	var posted message
	var result delivery.Result
	format, _ = tryAgentTextFormat(format, contentFallback && !content.possibleDuplicate, func(format agentTextFormat) error {
		result = s.writeRPC(ctx, visiblePrefix, content.possibleDuplicate, func(ctx context.Context) error {
			var err error
			posted, err = s.worker.client.sendAgentText(ctx, s.room.id, 0, content, format)
			return err
		})
		if errors.Is(result.Err, errRichUnsupported) {
			s.worker.richUnavailable.Store(true)
		}
		return result.Err
	})
	result.Permanent = result.Permanent || agentTextPayloadRefused(result.Err)
	return posted, format, result
}

func (s *outputSink) editAgentText(ctx context.Context, id int64, content agentTextRender, format agentTextFormat, contentFallback bool) (agentTextFormat, delivery.Result) {
	var result delivery.Result
	format, _ = tryAgentTextFormat(format, contentFallback, func(format agentTextFormat) error {
		result = s.writeRPC(ctx, false, false, func(ctx context.Context) error {
			return s.worker.client.editAgentText(ctx, s.room.id, id, content, format)
		})
		return result.Err
	})
	result.Permanent = result.Permanent || agentTextPayloadRefused(result.Err)
	return format, result
}

type textPartState uint8

const (
	textPartUnsent textPartState = iota
	textPartUncertain
	textPartDelivered
	textPartRefused
	textPartSettled
)

type textPart struct {
	state  textPartState
	result delivery.Result // terminal result, if any
}

func (p *textPart) terminal() bool {
	return p.state == textPartDelivered || p.state == textPartRefused || p.state == textPartSettled
}

func lostAgentTextTarget(result delivery.Result) bool {
	return result.Outcome == delivery.Refused &&
		(errors.Is(result.Err, errMessageEditUnavailable) || errors.Is(result.Err, errWizardEditTargetLost))
}

// Only the provider's exact missing-message response retires a known target
// after an uncertain edit. Other edit refusals keep the same target pending.
func (p *textPart) observeEdit(result delivery.Result, lost bool) delivery.Result {
	if lost && p.state == textPartUncertain && !errors.Is(result.Err, errMessageEditNotFound) {
		result.Outcome, result.Permanent = delivery.Unconfirmed, false
	}
	return p.observe(result, true)
}

func (p *textPart) observe(result delivery.Result, settleRefusal bool) delivery.Result {
	if p.terminal() {
		return p.result
	}
	switch {
	case result.Outcome == delivery.Delivered:
		p.state, p.result = textPartDelivered, result
	case result.Outcome == delivery.Skipped:
		p.state, p.result = textPartSettled, result
	case result.Outcome == delivery.Unconfirmed:
		p.state = textPartUncertain
	case result.Outcome == delivery.Refused && result.Permanent:
		// A definite rejection settles this RPC. When a previous write
		// remains uncertain, only a delivery acknowledgement resolves it.
		if p.state == textPartUncertain {
			result.Outcome, result.Permanent = delivery.Unconfirmed, false
		} else if settleRefusal {
			p.state, p.result = textPartRefused, result
		} else {
			// The same part will be tried as a standalone Thinking card.
			result.Permanent = false
		}
	}
	return result
}
