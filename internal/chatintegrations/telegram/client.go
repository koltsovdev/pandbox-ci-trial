// Package telegram connects the Telegram Bot API to Pandbox conversations.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
)

const (
	botAPIOrigin       = "https://api.telegram.org"
	requestTimeout     = 10 * time.Second
	pollTimeoutSeconds = 25
	maxAPIResponse     = 16 << 20
)

const (
	chatPrivate         = "private"
	chatGroup           = "group"
	chatSupergroup      = "supergroup"
	memberCreator       = "creator"
	memberAdministrator = "administrator"
	memberRegular       = "member"
	memberRestricted    = "restricted"
)

var (
	errUnconfirmed          = errors.New("the request to Telegram was not confirmed")
	errMessageNotModified   = errors.New("the Telegram message already has the requested content")
	errMessageEditNotFound  = errors.New("the message to edit was not found in Telegram")
	errWizardEditTargetLost = errors.New("the Telegram wizard message is gone or its edit window has expired")
)

const notModifiedDescription = "Bad Request: message is not modified"
const editNotFoundDescription = "Bad Request: message to edit not found"

type apiRefusal struct{ code int }

func (e apiRefusal) Error() string { return fmt.Sprintf("Telegram refused the request (%d)", e.code) }

type chatMigrated struct{ to int64 }

func (chatMigrated) Error() string { return "the Telegram group migrated to a supergroup" }

type client struct {
	origin string
	token  string
	http   *http.Client
}

func newClient(token string) client {
	return client{origin: botAPIOrigin, token: token, http: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type user struct {
	ID                      int64  `json:"id"`
	IsBot                   bool   `json:"is_bot"`
	Username                string `json:"username"`
	CanReadAllGroupMessages bool   `json:"can_read_all_group_messages"`
}

type chat struct {
	ID    int64  `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

func (c chat) group() bool { return c.Type == chatGroup || c.Type == chatSupergroup }

type message struct {
	ID                int64           `json:"message_id"`
	Date              int64           `json:"date"`
	EditDate          int64           `json:"edit_date"`
	Chat              chat            `json:"chat"`
	From              *user           `json:"from"`
	SenderChat        *chat           `json:"sender_chat"`
	Text              string          `json:"text"`
	ThreadID          int64           `json:"message_thread_id"`
	IsTopic           bool            `json:"is_topic_message"`
	ReplyTo           *repliedMessage `json:"reply_to_message"`
	ExternalReply     *struct{}       `json:"external_reply"`
	Caption           string          `json:"caption"`
	MediaGroup        string          `json:"media_group_id"`
	Document          *document       `json:"document"`
	Photo             []photo         `json:"photo"`
	Animation         *document       `json:"animation"`
	MigrateToChatID   int64           `json:"migrate_to_chat_id"`
	MigrateFromChatID int64           `json:"migrate_from_chat_id"`
	Voice             *document       `json:"voice"`
	Video             *document       `json:"video"`
	VideoNote         *document       `json:"video_note"`
	Audio             *document       `json:"audio"`
	Sticker           *document       `json:"sticker"`
}

type repliedMessage struct {
	ID int64 `json:"message_id"`
}

type callbackQuery struct {
	ID              string   `json:"id"`
	From            user     `json:"from"`
	Message         *message `json:"message"`
	InlineMessageID string   `json:"inline_message_id"`
	Data            string   `json:"data"`
}

type chatMember struct {
	User            user   `json:"user"`
	Status          string `json:"status"`
	IsMember        bool   `json:"is_member"`
	CanSendMessages bool   `json:"can_send_messages"`
	CanPinMessages  bool   `json:"can_pin_messages"`
}

func (m chatMember) administrator() bool {
	return m.Status == memberCreator || m.Status == memberAdministrator
}

func (m chatMember) member() bool {
	return m.administrator() || m.Status == memberRegular || (m.Status == memberRestricted && m.IsMember)
}

type update struct {
	ID            int64          `json:"update_id"`
	Message       *message       `json:"message"`
	EditedMessage *message       `json:"edited_message"`
	Callback      *callbackQuery `json:"callback_query"`
	MyChatMember  *struct {
		Chat          chat       `json:"chat"`
		Date          int64      `json:"date"`
		NewChatMember chatMember `json:"new_chat_member"`
	} `json:"my_chat_member"`
	settled func()
}

type inlineButton struct {
	Text     string    `json:"text"`
	Data     string    `json:"callback_data,omitempty"`
	Style    string    `json:"style,omitempty"`
	Disabled *struct{} `json:"disabled,omitempty"`
}

type inlineKeyboard struct {
	Buttons [][]inlineButton `json:"inline_keyboard"`
}

type sendMessage struct {
	ChatID   int64             `json:"chat_id"`
	ThreadID int64             `json:"message_thread_id,omitempty"`
	Text     string            `json:"text"`
	Entities []agentTextEntity `json:"entities,omitempty"`
	Keyboard *inlineKeyboard   `json:"reply_markup,omitempty"`
	Preview  *linkPreview      `json:"link_preview_options,omitempty"`
	Reply    *replyParameters  `json:"reply_parameters,omitempty"`
}

type replyParameters struct {
	MessageID         int64 `json:"message_id"`
	AllowWithoutReply bool  `json:"allow_sending_without_reply,omitempty"`
}

type editMessage struct {
	ChatID    int64             `json:"chat_id"`
	MessageID int64             `json:"message_id"`
	Text      string            `json:"text,omitempty"`
	Entities  []agentTextEntity `json:"entities,omitempty"`
	Keyboard  *inlineKeyboard   `json:"reply_markup,omitempty"`
	Preview   *linkPreview      `json:"link_preview_options,omitempty"`
}

func (c client) edit(ctx context.Context, request editMessage) error {
	method := "editMessageText"
	if request.Text == "" && request.Keyboard != nil {
		method = "editMessageReplyMarkup"
	}
	var updated message
	err := c.call(ctx, method, request, &updated)
	if errors.Is(err, errMessageNotModified) {
		return nil
	}
	if err == nil && (updated.ID != request.MessageID || updated.Chat.ID != request.ChatID) {
		return errUnconfirmed
	}
	return err
}

type linkPreview struct {
	Disabled bool `json:"is_disabled"`
}

func (c client) updates(ctx context.Context, offset int64, limit, timeout int) ([]update, error) {
	ctx, trace := startVerificationTrace(ctx)
	var updates []update
	status, err := c.requestWithStatus(ctx, time.Duration(timeout)*time.Second+requestTimeout, "getUpdates", struct {
		Offset  int64    `json:"offset,omitempty"`
		Limit   int      `json:"limit"`
		Timeout int      `json:"timeout"`
		Types   []string `json:"allowed_updates"`
	}{offset, limit, timeout, []string{"message", "edited_message", "callback_query", "my_chat_member"}}, &updates)
	if err != nil {
		snapshot := trace.snapshot()
		return nil, pollRequestFailure{classifyVerificationFailure("get_updates", status, err, &snapshot), err}
	}
	return updates, nil
}

func (c client) member(ctx context.Context, chatID, userID int64) (chatMember, error) {
	var member chatMember
	err := c.call(ctx, "getChatMember", struct {
		ChatID int64 `json:"chat_id"`
		UserID int64 `json:"user_id"`
	}{chatID, userID}, &member)
	if err == nil && member.User.ID != userID {
		err = errUnconfirmed
	}
	return member, err
}

func (c client) administrators(ctx context.Context, chatID int64) ([]chatMember, error) {
	var admins []chatMember
	err := c.call(ctx, "getChatAdministrators", struct {
		ChatID int64 `json:"chat_id"`
	}{chatID}, &admins)
	return admins, err
}

func (c client) send(ctx context.Context, request sendMessage) (message, error) {
	var result message
	err := c.call(ctx, "sendMessage", request, &result)
	if err == nil && (result.ID <= 0 || result.Chat.ID != request.ChatID) {
		err = errUnconfirmed
	}
	return result, err
}

func (c client) answerCallback(ctx context.Context, id, text string) error {
	var acknowledged bool
	err := c.call(ctx, "answerCallbackQuery", struct {
		ID   string `json:"callback_query_id"`
		Text string `json:"text,omitempty"`
	}{id, text}, &acknowledged)
	if err == nil && !acknowledged {
		return errUnconfirmed
	}
	return err
}

func (c client) call(ctx context.Context, method string, input, result any) error {
	return c.request(ctx, requestTimeout, method, input, result)
}

func (c client) request(ctx context.Context, timeout time.Duration, method string, input, result any) error {
	status, err := c.requestWithStatus(ctx, timeout, method, input, result)
	return writeRequestError(method, status, err)
}

func (c client) requestWithStatus(ctx context.Context, timeout time.Duration, method string, input, result any) (int, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return 0, requestFailure("request_setup")
	}
	payload, isAgentText := input.(agentTextRequest)
	return c.postWithStatus(ctx, timeout, method, "application/json", bytes.NewReader(body), result, isAgentText && payload.Rich != nil)
}

func (c client) post(ctx context.Context, timeout time.Duration, method, contentType string, body io.Reader, result any, rich bool) error {
	status, err := c.postWithStatus(ctx, timeout, method, contentType, body, result, rich)
	return writeRequestError(method, status, err)
}

// writeFailure keeps only local operation and classification data. URL errors
// and provider bodies can contain credentials or user text.
type writeFailure struct {
	operation string
	class     requestFailure
	status    int
}

func (e writeFailure) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("Telegram %s was not confirmed (%s, HTTP %d)", e.operation, string(e.class), e.status)
	}
	return fmt.Sprintf("Telegram %s was not confirmed (%s)", e.operation, string(e.class))
}

func (writeFailure) Unwrap() error { return errUnconfirmed }

func writeRequestError(method string, status int, err error) error {
	if failure, unconfirmed := err.(requestFailure); unconfirmed {
		return writeFailure{operation: method, class: failure, status: status}
	}
	return err
}

func (c client) postWithStatus(ctx context.Context, timeout time.Duration, method, contentType string, body io.Reader, result any, rich bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+"/bot"+c.token+"/"+method, body)
	if err != nil {
		return 0, requestFailure("request_setup")
	}
	req.Header.Set("Content-Type", contentType)
	if err := delivery.CheckMutation(ctx); err != nil {
		return 0, err
	}
	response, err := c.http.Do(req)
	if err != nil {
		// url.Error includes the token-bearing URL. Never return it or the
		// provider's description, which can contain user data or credentials.
		return 0, transportFailure(err)
	}
	defer response.Body.Close()
	status := response.StatusCode
	var envelope struct {
		OK          *bool           `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter      int64  `json:"retry_after"`
			MigrateToChatID *int64 `json:"migrate_to_chat_id"`
		} `json:"parameters"`
	}
	if status >= 500 || status < 200 || status >= 300 && status < 400 {
		return status, requestFailure("upstream_status")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAPIResponse+1))
	if err != nil {
		failure := transportFailure(err)
		if failure == "transport" {
			failure = "response_read"
		}
		return status, failure
	}
	if len(data) > maxAPIResponse || json.Unmarshal(data, &envelope) != nil || envelope.OK == nil {
		return status, requestFailure("malformed_response")
	}
	if !*envelope.OK {
		if status != http.StatusOK && status != envelope.ErrorCode {
			return status, requestFailure("malformed_response")
		}
		if rich && len(envelope.Result) != 0 && !bytes.Equal(envelope.Result, []byte("null")) {
			return status, requestFailure("malformed_response")
		}
		switch {
		case rich && status == envelope.ErrorCode && richControlRefused(method, status, envelope.Description) &&
			envelope.Parameters.RetryAfter == 0 && !hasMigrationParameter(data):
			return status, errors.Join(apiRefusal{code: status}, errRichUnsupported)
		case rich && status == envelope.ErrorCode && richContentRefused(method, status, envelope.Description) &&
			envelope.Parameters.RetryAfter == 0 && !hasMigrationParameter(data):
			return status, errors.Join(apiRefusal{code: status}, errRichContentRefused)
		case status == http.StatusBadRequest && envelope.ErrorCode == status &&
			(len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null"))) &&
			envelope.Parameters.RetryAfter == 0 && !hasMigrationParameter(data) &&
			ordinaryTextRefused(method, envelope.Description):
			return status, errors.Join(apiRefusal{code: status}, errMessagePayloadRefused)
		case envelope.ErrorCode == http.StatusTooManyRequests:
			seconds := max(0, min(envelope.Parameters.RetryAfter, int64((1<<63-1)/time.Second)))
			return status, delivery.RateLimited{RetryAfter: time.Duration(seconds) * time.Second}
		case envelope.ErrorCode == http.StatusBadRequest && envelope.Parameters.MigrateToChatID != nil:
			return status, chatMigrated{to: *envelope.Parameters.MigrateToChatID}
		case (method == "editMessageText" || method == "editMessageReplyMarkup") && envelope.ErrorCode == http.StatusBadRequest:
			refusal := apiRefusal{code: envelope.ErrorCode}
			if (len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null"))) && !hasMigrationParameter(data) {
				switch {
				case messageNotModified(envelope.Description):
					return status, errMessageNotModified
				case envelope.Description == editNotFoundDescription && envelope.Parameters.RetryAfter == 0:
					return status, errors.Join(refusal, errMessageEditNotFound, errMessageEditUnavailable, errWizardEditTargetLost)
				case wizardEditTargetLost(envelope.Description):
					if messageEditUnavailable(envelope.Description) {
						return status, errors.Join(refusal, errMessageEditUnavailable, errWizardEditTargetLost)
					}
					return status, errors.Join(refusal, errWizardEditTargetLost)
				case messageEditUnavailable(envelope.Description):
					return status, errors.Join(refusal, errMessageEditUnavailable)
				}
			}
			return status, refusal
		case method == "sendDocument" && envelope.Parameters.MigrateToChatID == nil &&
			(len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null"))) &&
			documentPayloadRefused(envelope.ErrorCode, envelope.Description) && !hasMigrationParameter(data):
			return status, errors.Join(apiRefusal{code: envelope.ErrorCode}, errDocumentPayloadRefused)
		case envelope.ErrorCode >= 400 && envelope.ErrorCode < 500:
			return status, apiRefusal{code: envelope.ErrorCode}
		default:
			return status, requestFailure("malformed_response")
		}
	}
	if status != http.StatusOK || len(envelope.Result) == 0 || bytes.Equal(envelope.Result, []byte("null")) || json.Unmarshal(envelope.Result, result) != nil {
		return status, requestFailure("malformed_response")
	}
	return status, nil
}

// The Bot API also uses "message can't be edited" for other refusals.
// Replacement needs an exact not-found or expiry response on this target.
func wizardEditTargetLost(description string) bool {
	switch description {
	case editNotFoundDescription, "Bad Request: MESSAGE_EDIT_TIME_EXPIRED", "Bad Request: message edit time expired":
		return true
	default:
		return false
	}
}

func messageNotModified(description string) bool {
	return description == notModifiedDescription ||
		description == notModifiedDescription+": specified new message content and reply markup are exactly the same as a current content and reply markup of the message"
}

func hasMigrationParameter(data []byte) bool {
	// A null migration ID decodes to nil just like an absent field. It still
	// makes the response unsuitable as proof of a payload-only refusal.
	var response struct {
		Parameters map[string]json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return true
	}
	_, present := response.Parameters["migrate_to_chat_id"]
	return present
}
