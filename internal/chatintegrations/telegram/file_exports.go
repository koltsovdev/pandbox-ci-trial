package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"path"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	maxFileDeliveries   = 4
	filePreparationTime = 12 * time.Second
	fileCaptionLimit    = 1024
)

type Exports interface {
	ReadChatFileExport(context.Context, string, conversation.FileExportRef, int64) ([]byte, error)
	ChatFileDeliveryOpen(context.Context, string, string) (bool, error)
}

var (
	errFileRoomClosed         = errors.New("the conversation is closed to Telegram file delivery")
	errFileRoomUnknown        = errors.New("could not confirm the conversation for Telegram file delivery")
	errFileDeliveryBusy       = errors.New("file delivery to Telegram is busy")
	errFileReadTemporary      = errors.New("could not read the workspace file for Telegram")
	errEmptyFileExport        = errors.New("an empty file cannot be sent to Telegram")
	errFileExportSize         = errors.New("the workspace file exceeds the Telegram attachment limit")
	errDocumentPayloadRefused = errors.New("the document payload was refused by Telegram")
)

const fileWaitingNotice = "Pandbox is waiting to deliver a workspace file. You can still send messages. Later replies will follow this file."

type fileRefusal struct {
	seq  uint64
	text string
}

type filePublication struct {
	seq  uint64
	part textPart
}

func (s *Service) fileWorker(ownerID string) *worker {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.worker
	if w == nil || w.owner != ownerID || w.ctx.Err() != nil || w.bound.Load() <= 0 || s.deps.Exports == nil {
		return nil
	}
	return w
}

func (s *Service) CanOfferChatFileTool(ownerID string) bool {
	return s.fileWorker(ownerID) != nil
}

func (s *Service) ResolveChatFileTarget(ctx context.Context, ownerID, roomID string) (conversation.FileExportRef, int64, error) {
	w := s.fileWorker(ownerID)
	if w == nil {
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	}
	links, err := s.deps.Links.TelegramLinks(ctx, ownerID, w.config.BotID)
	if err != nil {
		return conversation.FileExportRef{}, 0, err
	}
	var target Link
	for _, link := range links {
		if link.OwnerID == ownerID && link.BotID == w.config.BotID && link.ConversationID == roomID {
			if target != (Link{}) {
				return conversation.FileExportRef{}, 0, conversation.ErrAmbiguousChatFileTarget
			}
			target = link
		}
	}
	return w.resolveFileLink(ctx, target)
}

func (w *worker) resolveFileLink(ctx context.Context, link Link) (conversation.FileExportRef, int64, error) {
	if link == (Link{}) {
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	}
	if err := w.access(ctx, link.ChatID, w.bound.Load()); err != nil {
		if errors.Is(err, errAccessDenied) {
			err = conversation.ErrNoChatFileTarget
		}
		return conversation.FileExportRef{}, 0, err
	}
	cp, err := w.service.deps.Links.TelegramCheckpoint(ctx, link)
	if err != nil && !errors.Is(err, delivery.ErrLinkChanged) {
		return conversation.FileExportRef{}, 0, err
	}
	if err != nil || !cp.Seeded || cp.Generation == "" || w.ctx.Err() != nil {
		return conversation.FileExportRef{}, 0, conversation.ErrNoChatFileTarget
	}
	return conversation.FileExportRef{Provider: credentials.TelegramKind, Instance: idString(w.config.BotID),
		ChannelID: idString(link.ChatID), LinkGeneration: cp.Generation}, session.MaxUploadBytes, nil
}

func (s *outputSink) sendFileExport(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	ref := event.FileExport
	if ref == nil || ref.Provider == "" || ref.Instance == "" || ref.ChannelID == "" || ref.LinkGeneration == "" {
		return delivery.Result{Outcome: delivery.Refused, Err: delivery.ErrUnsupported}
	}
	if ref.Provider != credentials.TelegramKind || ref.Instance != idString(s.worker.config.BotID) ||
		ref.LinkGeneration != s.generation {
		return delivery.Result{Outcome: delivery.Skipped}
	}
	if ref.ChannelID != idString(s.room.id) {
		from, err := s.worker.service.deps.Links.TelegramMigrationSource(ctx, s.link, s.generation)
		if errors.Is(err, delivery.ErrLinkChanged) {
			return delivery.Result{Outcome: delivery.Refused, Err: err}
		}
		if err != nil {
			return delivery.Result{Outcome: delivery.Deferred, Err: err}
		}
		if ref.ChannelID != idString(from) {
			return delivery.Result{Outcome: delivery.Skipped}
		}
	}
	name := eventString(event, "name")
	size, validSize := chatintegrations.EventInteger(event.Data["size"])
	if s.worker.service.deps.Exports == nil || event.Role != conversation.Primary || ref.SessionID != current.SessionID || current.SessionID == "" ||
		!session.ValidWorkspaceFilePath(name) || path.Base(name) != name || !validSize || size < 0 {
		return delivery.Result{Outcome: delivery.Refused, Err: delivery.ErrUnsupported}
	}
	if size > session.MaxUploadBytes {
		return fileExportResult(errFileExportSize)
	}
	pending := &s.activity().file
	if pending.seq != event.Seq {
		*pending = filePublication{seq: event.Seq}
	}
	if pending.part.terminal() {
		return pending.part.result
	}
	author := s.worker.outputAuthorLine(current, event)
	entities := author.entities()
	caption := fitText(author.prefix()+"Shared a file.", fileCaptionLimit-len(possibleDuplicatePrefix))
	marked := pending.part.state == textPartUncertain || s.isRetainedHead(event.Seq)
	if marked {
		caption = possibleDuplicatePrefix + caption
		entities = shiftDuplicateEntities(entities)
	}
	prepare := func(preparation context.Context) (delivery.PreparedWrite, error) {
		return s.prepareFileExport(preparation, ctx, *ref, name, caption, size, entities, event.Role)
	}
	write := s.room.pacer.WritePrepared
	preparation := ctx
	if marked {
		var cancel context.CancelFunc
		preparation, cancel = context.WithTimeout(ctx, filePreparationTime+requestTimeout)
		defer cancel()
		write = s.room.pacer.AttemptPrepared
	}
	err := write(preparation, prepare)
	result := fileExportResult(s.worker.observeChatMigration(s.room.id, err))
	if errors.Is(result.Err, conversation.ErrChatFileGone) {
		// The exact export cannot be retried. Keep the existing visible
		// missing-file notice, including after a lost provider reply.
		return result
	}
	if !result.Permanent || errors.Is(result.Err, errDocumentPayloadRefused) {
		result = s.finishMarkedCreate(event.Seq, marked, result)
	}
	return pending.part.observe(result, true)
}

func (s *outputSink) prepareFileExport(preparation, dispatch context.Context, ref conversation.FileExportRef, name, caption string, size int64, entities []agentTextEntity, role conversation.Role) (delivery.PreparedWrite, error) {
	var write delivery.PreparedWrite
	prepare, cancel := context.WithTimeout(preparation, filePreparationTime)
	defer cancel()
	if err := s.fileAuthority(prepare); err != nil {
		return write, err
	}
	if size == 0 {
		return write, errEmptyFileExport
	}
	slots := s.worker.service.fileSlots
	select {
	case slots <- struct{}{}:
		write.Release = func() { <-slots }
	default:
		return write, errFileDeliveryBusy
	}
	data, err := s.worker.service.deps.Exports.ReadChatFileExport(prepare, s.worker.owner, ref, size)
	if errors.Is(err, conversation.ErrChatFileGone) || err == nil && int64(len(data)) != size {
		return write, conversation.ErrChatFileGone
	}
	if err != nil || prepare.Err() != nil {
		return write, errFileReadTemporary
	}
	write.Send = func() error {
		return s.worker.botPacer.Attempt(preparation, s.fileAuthority, func(context.Context) error {
			posted, err := s.worker.client.sendDocument(dispatch, s.room.id, name, caption, data, entities...)
			if err == nil {
				s.rememberAgentPost(posted.ID, role)
			}
			return err
		})
	}
	return write, nil
}

func (s *outputSink) fileAuthority(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, requestTimeout)
	defer cancel()
	if err := s.worker.authorize(ctx, s.link, s.generation); err != nil {
		var migrated chatMigrated
		if errors.Is(err, errAccessDenied) || errors.Is(err, delivery.ErrLinkChanged) || errors.As(err, &migrated) {
			return err
		}
		return errFileRoomUnknown
	}
	open, err := s.worker.service.deps.Exports.ChatFileDeliveryOpen(ctx, s.worker.owner, s.link.ConversationID)
	if err != nil || ctx.Err() != nil {
		return errFileRoomUnknown
	}
	if !open {
		return errFileRoomClosed
	}
	return nil
}

func fileExportResult(err error) delivery.Result {
	switch {
	case errors.Is(err, errFileRoomClosed):
		return delivery.Result{Outcome: delivery.Skipped}
	case errors.Is(err, errFileRoomUnknown), errors.Is(err, errFileDeliveryBusy), errors.Is(err, errFileReadTemporary):
		return delivery.Result{Outcome: delivery.Deferred, Err: err}
	case fileRefusalText(err) != "":
		return delivery.Result{Outcome: delivery.Refused, Permanent: true, Err: err}
	}
	return writeResult(err)
}

func fileRefusalText(err error) string {
	var refusal apiRefusal
	switch {
	case errors.Is(err, conversation.ErrChatFileGone):
		return "The workspace file is no longer available for delivery."
	case errors.Is(err, errFileExportSize):
		return "Telegram refused the attachment because it exceeds its size limit."
	case errors.Is(err, errDocumentPayloadRefused) && errors.As(err, &refusal) && refusal.code == http.StatusRequestEntityTooLarge:
		return "Telegram refused the attachment because it exceeds its size limit."
	case errors.Is(err, errEmptyFileExport), errors.Is(err, errDocumentPayloadRefused):
		return "Telegram refused the attachment because the file is empty."
	default:
		return ""
	}
}

func (s *outputSink) NotifyDeferred(ctx context.Context, seq uint64, _ error) {
	if ctx.Err() != nil || s.deferredFileSeq != seq {
		return
	}
	history := s.activity()
	if history.fileWaiting == seq {
		return
	}
	history.fileWaiting = seq
	attempt, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if result := s.write(attempt, fileWaitingNotice, false); result.Outcome != delivery.Delivered && ctx.Err() == nil {
		s.worker.service.deps.Logger.Warn("Telegram file waiting notice was not confirmed", "event_seq", seq)
	}
}

func documentPayloadRefused(code int, description string) bool {
	switch code {
	case http.StatusRequestEntityTooLarge:
		return true
	case http.StatusBadRequest:
		// TDLib local file validation and Bot API sendDocument argument validation.
		return description == "Bad Request: file must be non-empty" ||
			description == "Bad Request: there is no document in the request"
	default:
		return false
	}
}

func (c client) sendDocument(ctx context.Context, chatID int64, name, caption string, data []byte, entities ...agentTextEntity) (message, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// These writes go only to bytes.Buffer.
	_ = form.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	_ = form.WriteField("caption", caption)
	if len(entities) != 0 {
		encoded, err := json.Marshal(entities)
		if err != nil {
			return message{}, err
		}
		_ = form.WriteField("caption_entities", string(encoded))
	}
	part, err := form.CreateFormFile("document", name)
	if err != nil {
		return message{}, errors.New("could not encode Telegram document")
	}
	_, _ = part.Write(data)
	_ = form.Close()
	var posted message
	timeout := requestTimeout + fileTransferAllowance(int64(len(data)))
	err = c.post(ctx, timeout, "sendDocument", form.FormDataContentType(), &body, &posted, false)
	if err == nil && (posted.ID <= 0 || posted.Chat.ID != chatID || posted.Document == nil || posted.Document.ID == "") {
		return message{}, errUnconfirmed
	}
	return posted, err
}
