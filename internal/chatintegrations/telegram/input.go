package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	errInputRoomUnavailable = errors.New("could not read the Telegram input room")
	errTooManyAttachments   = errors.New("too many Telegram attachments")
)

type roomInput struct {
	link           Link
	generation     string
	request        *conversation.SendRequest
	route          inputRoute
	unconfirmed    bool
	preparingFiles bool
	transcribing   bool
	transcript     transcriptShown
	voiceKeyLogged bool
	retryDeadline  time.Time
	fileAllowance  time.Duration
	retryNotified  bool
}

func (input roomInput) deadline() time.Time {
	return input.retryDeadline.Add(input.fileAllowance)
}

func (w *worker) inputContext(input *roomInput, allowance time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(roomActionTimeout + allowance)
	if !input.retryDeadline.IsZero() && input.deadline().Before(deadline) {
		deadline = input.deadline()
	}
	return context.WithDeadline(w.ctx, deadline)
}

// The room lock covers resolution. Once prepared, retry the same request
// against the original conversation and generation, including after a lost ACK.
func (w *worker) sendInput(ctx context.Context, r *room, input *roomInput, first message, rest []message) error {
	link := input.link
	if input.request == nil {
		if !input.route.role.Valid() {
			route, err := w.routeInput(ctx, r, input, first, rest)
			if err != nil || !route.role.Valid() {
				return err
			}
			input.route = route
		}
		text := input.route.text
		var names []string
		key := fmt.Sprintf("telegram:%d:%d:message:%d", w.config.BotID, r.id, first.ID)
		var refusals []attachmentRefusal
		var transcript *voiceResult
		if first.hasFile() || first.MediaGroup != "" {
			input.preparingFiles = true
			if first.Chat.ID != link.ChatID {
				return errAttachmentSource
			}
			files, err := inputFiles(first, rest, w.bound.Load())
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			input.transcribing, err = w.transcribesVoice(ctx, input, first, rest)
			if err != nil {
				return err
			}
			var totalBytes int64
			for _, file := range files {
				if file.err == nil {
					totalBytes += fileBudgetSize(file.Size)
				}
			}
			allowance := fileTransferAllowance(totalBytes)
			if input.transcribing {
				allowance += voiceAllowance
			}
			input.fileAllowance = max(input.fileAllowance, allowance)
			var cancel context.CancelFunc
			ctx, cancel = w.inputContext(input, allowance)
			defer cancel()
			if input.transcribing {
				result, err := w.transcribeVoice(ctx, files[0], *input)
				if err != nil {
					return w.observeChatMigration(r.id, err)
				}
				transcript = &result
				text = voiceInputText(text, result)
				input.transcript = result.shown
			} else {
				names, refusals, err = w.uploadInputFiles(ctx, files, link, input.generation)
				if err != nil {
					return w.observeChatMigration(r.id, err)
				}
			}
			input.preparingFiles, input.transcribing = false, false
			if first.MediaGroup != "" {
				key = fmt.Sprintf("telegram:%d:%d:album:%s", w.config.BotID, r.id, first.MediaGroup)
			}
		}
		input.request = &conversation.SendRequest{
			OwnerID: w.owner, ConversationID: link.ConversationID, To: input.route.role,
			Text: text, Attachments: names, IdempotencyKey: key,
		}
		for _, refusal := range refusals {
			source := first
			source.ID = refusal.messageID
			w.replyToInput(ctx, r, source, *input, refusal.text)
		}
		if transcript != nil {
			w.replyWithTranscript(ctx, r, first, *input, *transcript)
		}
	}
	if strings.TrimSpace(input.request.Text) == "" && len(input.request.Attachments) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := w.pendingChatMigration(r.id); err != nil {
		return err
	}
	if err := w.authorize(ctx, link, input.generation); err != nil {
		w.holdForAccess(ctx, r, link, err)
		return err
	}
	accepted, err := w.service.deps.Conversations.SendMessage(ctx, *input.request)
	if input.unconfirmed && errors.Is(err, conversation.ErrStopped) {
		current, readErr := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
		switch {
		case errors.Is(readErr, conversation.ErrNotFound):
			err = readErr
		case readErr == nil && current.ID == link.ConversationID && current.Status.Terminal():
			// The service checks the stored key on a terminal record. Keep
			// the original body and generation through that last read-back.
			if err := w.authorize(ctx, link, input.generation); err != nil {
				return err
			}
			accepted, err = w.service.deps.Conversations.SendMessage(ctx, *input.request)
		default:
			err = errUnconfirmed
		}
	}
	if err != nil {
		if !inputRefused(err) && !errors.Is(err, conversation.ErrRecovering) &&
			!errors.Is(err, conversation.ErrInboxFull) && !errors.Is(err, conversation.ErrBacklog) {
			input.unconfirmed = true
		}
		return err
	}
	if reader := r.output.Reader; reader != nil && reader.Generation == input.generation && accepted.ID != "" &&
		reader.Data.register(accepted.ID, first.ID) {
		w.settleKnownDelivery(ctx, link, reader, accepted)
	}
	return nil
}

func inputRefused(err error) bool {
	return chatintegrations.InputRefusal(err) != "" || errors.Is(err, conversation.ErrIdempotencyConflict)
}

func (w *worker) inputNotice(r *room, text string) {
	ctx, cancel := context.WithTimeout(w.ctx, requestTimeout)
	defer cancel()
	w.say(ctx, r, text)
}

type inputAttachment struct {
	attachment
	err error
}

type attachmentRefusal struct {
	messageID int64
	text      string
}

func inputFiles(first message, rest []message, owner int64) ([]inputAttachment, error) {
	items := append([]message{first}, rest...)
	if !validAttachmentSources(first, rest, owner) {
		return nil, errAttachmentSource
	}
	if len(items) > conversation.MaxMessageAttachments {
		return nil, errTooManyAttachments
	}
	files := make([]inputAttachment, 0, len(items))
	for _, item := range items {
		file, err := item.attachment()
		files = append(files, inputAttachment{file, err})
	}
	return files, nil
}

func validAttachmentSources(first message, rest []message, owner int64) bool {
	for _, item := range append([]message{first}, rest...) {
		if item.Chat.ID != first.Chat.ID || item.Chat.Type != first.Chat.Type || item.ThreadID != first.ThreadID ||
			item.MediaGroup != first.MediaGroup || item.ID <= 0 || item.From == nil || item.From.ID != owner ||
			item.From.IsBot || item.SenderChat != nil {
			return false
		}
	}
	return true
}

func (w *worker) uploadInputFiles(ctx context.Context, files []inputAttachment, link Link, generation string) ([]string, []attachmentRefusal, error) {
	current, err := w.service.deps.Conversations.Get(ctx, w.owner, link.ConversationID)
	if err != nil && !errors.Is(err, conversation.ErrNotFound) {
		return nil, nil, errInputRoomUnavailable
	}
	if err != nil || current.ID != link.ConversationID || current.SessionID == "" || current.Status.Terminal() ||
		link.BotID != w.config.BotID || w.service.deps.Attachments == nil {
		return nil, nil, errAttachmentSource
	}
	authorize := func(ctx context.Context) error { return w.authorize(ctx, link, generation) }
	names := make([]string, 0, len(files))
	var refusals []attachmentRefusal
	for index, file := range files {
		err := file.err
		var name string
		if err == nil {
			name, err = w.uploadInputFile(ctx, current.SessionID, link.ChatID, file.attachment, authorize)
		}
		if err != nil {
			reason := attachmentRefusalText(index, file.attachment, err)
			if reason == "" {
				return nil, nil, err
			}
			refusals = append(refusals, attachmentRefusal{file.messageID, reason})
			continue
		}
		names = append(names, name)
	}
	if err := authorize(ctx); err != nil {
		return nil, nil, err
	}
	return names, refusals, nil
}

func attachmentRefusalText(index int, file attachment, err error) string {
	label := fmt.Sprintf("File %d", index+1)
	if file.name != "" {
		label = fmt.Sprintf("%q", splitText(safeAttachmentName(file.name), 180)[0])
	}
	switch {
	case errors.Is(err, errAttachmentSize):
		return label + " was not sent: it is larger than 10 MiB. Resend a smaller attachment or upload a smaller file in Pandbox."
	case errors.Is(err, errAttachmentSource):
		return label + " was not sent: Pandbox could not verify the Telegram file. Resend the attachment or upload it in Pandbox."
	}
	return ""
}

func (w *worker) uploadInputFile(ctx context.Context, sessionID string, chatID int64, file attachment, authorize func(context.Context) error) (string, error) {
	data, err := w.client.downloadAttachment(ctx, file, authorize)
	if err != nil {
		return "", err
	}
	if err := authorize(ctx); err != nil {
		return "", err
	}
	name := attachmentName(w.config.BotID, chatID, file.messageID, file.name)
	if _, err := w.service.deps.Attachments.UploadFile(ctx, w.owner, sessionID, name, data); err != nil {
		return "", err
	}
	return name, nil
}

func attachmentNotice(err error) string {
	if errors.Is(err, errTooManyAttachments) {
		return fmt.Sprintf("Pandbox could not send this post. A message can include at most %d files. Resend the attachments in smaller groups or upload them in Pandbox.", conversation.MaxMessageAttachments)
	}
	if errors.Is(err, errAttachmentSize) {
		return fmt.Sprintf("Pandbox could not send this post. Each file must be at most %d MiB. Resend a smaller attachment or upload a smaller file in Pandbox.", session.MaxUploadBytes/(1<<20))
	}
	if errors.Is(err, session.ErrInvalidInput) {
		return "Pandbox could not prepare the attachments because the sandbox cannot accept files right now. Your message was not sent to the agent. When the sandbox is ready, resend the attachment or upload it in Pandbox."
	}
	return "Pandbox could not prepare the attachments. Your post was not sent to the agent. Resend the attachment or upload it in Pandbox."
}
