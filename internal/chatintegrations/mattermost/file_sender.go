package mattermost

import (
	"context"
	"errors"
	"net/http"
	"path"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	maxConcurrentFileDeliveries = 4
	fileVerificationInterval    = 250 * time.Millisecond
	fileVerifyBudget            = 3 * time.Second
	filePrepareBudget           = 12 * time.Second
	fileDispatchCheckBudget     = 250 * time.Millisecond
	filePostAuthorityRetryMax   = 30 * time.Second
)

var (
	errFileRoomClosed      = errors.New("the conversation is closing")
	errFileRoomUnconfirmed = errors.New("conversation state could not be confirmed")
	errFileDeliveryBusy    = errors.New("file delivery capacity is in use")
	errFileReadPending     = errors.New("workspace is temporarily unavailable")
	errFileReadTimedOut    = errors.New("workspace file read timed out")
	errFileReadFailed      = errors.New("workspace file could not be read")
	errFileUploadsDisabled = errors.New("file uploads are disabled by Mattermost")
)

func (w *worker) fileRoomCheck(conversationID string) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, restRequestTimeout)
		defer cancel()
		open, err := w.service.deps.Conversations.ChatFileDeliveryOpen(ctx, w.owner, conversationID)
		if err != nil {
			return errFileRoomUnconfirmed
		}
		if !open {
			return errFileRoomClosed
		}
		return nil
	}
}

func (s *eventSender) checkFileAuthority(ctx context.Context) error {
	if s.checkFileRoom != nil {
		if err := s.checkFileRoom(ctx); err != nil {
			return err
		}
	}
	return s.checkLink(ctx)
}

func (s *eventSender) authorizeFileDispatch(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, fileDispatchCheckBudget)
	defer cancel()
	if s.checkFileLink == nil || s.checkFileRoom == nil {
		return errOutputSenderUnconfigured
	}
	if err := s.checkFileLink(ctx); err != nil {
		if errors.Is(err, delivery.ErrLinkChanged) || errors.Is(err, errRoomAccessDenied) {
			return err
		}
		return errFileRoomUnconfirmed
	}
	if err := s.checkFileRoom(ctx); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errFileRoomUnconfirmed
	}
	return nil
}

func (s *eventSender) writeFile(ctx context.Context, send func(context.Context) error) error {
	prepare := func(ctx context.Context) (delivery.PreparedWrite, error) {
		if err := s.checkFileAuthority(ctx); err != nil {
			return delivery.PreparedWrite{}, err
		}
		return delivery.PreparedWrite{
			Authorize: s.authorizeFileDispatch,
			Send:      func() error { return send(ctx) },
		}, nil
	}
	if isMarkedPost(ctx) {
		request, cancel := context.WithTimeout(ctx, restRequestTimeout)
		defer cancel()
		return s.pacer.AttemptPrepared(request, prepare)
	}
	for delay := outputAuthorityRetryInterval; ; delay = min(2*delay, filePostAuthorityRetryMax) {
		err := s.pacer.WritePrepared(ctx, prepare)
		if !errors.Is(err, errFileRoomUnconfirmed) {
			return err
		}
		// No request was sent by the failed check. Wait outside the turn
		// and keep the same file ID, pending post ID and retry deadline.
		if !wait(ctx, delay) {
			return ctx.Err()
		}
	}
}

type fileRefusal struct {
	sequence uint64
	message  string
}

func (s *eventSender) sendFileExport(ctx context.Context, room conversation.Conversation, event conversation.Event) delivery.Result {
	ref := event.FileExport
	if ref == nil || ref.Provider == "" || ref.Instance == "" || ref.LinkGeneration == "" || ref.ChannelID == "" {
		return delivery.Result{Outcome: delivery.Refused, Err: delivery.ErrUnsupported}
	}
	if ref.Provider != credentials.MattermostKind || ref.Instance != s.worker.scope.ID ||
		ref.ChannelID != s.channelID || ref.LinkGeneration != s.generation {
		return delivery.Result{Outcome: delivery.Skipped}
	}
	exports := s.worker.service.deps.Exports
	if exports == nil || s.checkLink == nil || s.pacer == nil {
		return delivery.Result{Outcome: delivery.Refused, Err: errOutputSenderUnconfigured}
	}
	name := eventText(event, "name")
	size := exportSize(event.Data["size"])
	if event.Role != conversation.Primary || ref.SessionID != room.SessionID || !session.ValidWorkspaceFilePath(name) ||
		path.Base(name) != name || size < 0 || size > session.MaxUploadBytes {
		return delivery.Result{Outcome: delivery.Refused, Err: delivery.ErrUnsupported}
	}
	if err := s.checkFileAuthority(ctx); err != nil {
		return s.fileUploadFailure(event.Seq, err)
	}
	var receipt *postReceipt
	if scope, ok := ctx.Value(replayWriteContextKey{}).(replayWriteScope); ok {
		var key deliveryWriteKey
		receipt, key = scope.receipt("create/" + scope.key.part)
		found, err := receipt.readback(ctx, s.worker.client, key, scope.writes.recovering, s.checkLink, validFilePostReceipt)
		if err != nil {
			return delivery.Result{Outcome: delivery.Unconfirmed, Err: err}
		}
		if found.ID != "" {
			return s.attachExport(ctx, room, event, found.FileIDs[0])
		}
		if receipt.uploadedFileID != "" {
			return s.attachExport(ctx, room, event, receipt.uploadedFileID)
		}
	}
	if s.filesDisabled {
		config, err := s.worker.client.clientConfig(ctx)
		if err != nil {
			return delivery.Result{Outcome: delivery.Deferred, Err: err}
		}
		s.filesDisabled = config.fileAttachmentsDisabled
		if s.filesDisabled {
			return delivery.Result{Outcome: delivery.Deferred, Err: errFileUploadsDisabled}
		}
	}
	uploaded, err := s.uploadExport(ctx, exports, *ref, name, size)
	if err != nil {
		return s.fileUploadFailure(event.Seq, err)
	}
	if uploaded.ChannelID != "" && uploaded.ChannelID != s.channelID {
		return delivery.Result{Outcome: delivery.Deferred, Err: errResponse}
	}
	if receipt != nil {
		receipt.uploadedFileID = uploaded.ID
	}
	return s.attachExport(ctx, room, event, uploaded.ID)
}

func (s *eventSender) uploadExport(ctx context.Context, exports ExportReader, ref conversation.FileExportRef, name string, size int64) (fileInfo, error) {
	var uploaded fileInfo
	err := s.pacer.WritePrepared(ctx, func(ctx context.Context) (delivery.PreparedWrite, error) {
		prepareCtx, cancel := context.WithTimeout(ctx, filePrepareBudget)
		defer cancel()
		if err := s.checkFileAuthority(prepareCtx); err != nil {
			return delivery.PreparedWrite{}, filePreparationFailure(err)
		}
		slots := s.worker.service.fileDeliveries
		select {
		case slots <- struct{}{}:
		default:
			return delivery.PreparedWrite{}, errFileDeliveryBusy
		}
		write := delivery.PreparedWrite{Authorize: s.authorizeFileDispatch, Release: func() { <-slots }}
		data, err := exports.ReadChatFileExport(prepareCtx, s.worker.owner, ref, size)
		if err != nil {
			return write, fileReadReason(err)
		}
		if err := s.checkFileAuthority(prepareCtx); err != nil {
			return write, filePreparationFailure(err)
		}
		if err := prepareCtx.Err(); err != nil {
			return write, filePreparationFailure(err)
		}
		write.Send = func() error {
			var err error
			uploaded, err = s.worker.client.uploadFile(ctx, s.channelID, name, data)
			return err
		}
		return write, nil
	})
	return uploaded, err
}

func filePreparationFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errFileReadTimedOut
	}
	return err
}

func (s *eventSender) fileUploadFailure(seq uint64, err error) delivery.Result {
	var status statusError
	switch {
	case errors.Is(err, conversation.ErrChatFileGone):
		return s.refuseFile(seq, "The workspace file is no longer available for delivery.")
	case errors.Is(err, statusError(http.StatusRequestEntityTooLarge)):
		return s.refuseFile(seq, "Mattermost refused the attachment because it exceeds its size limit.")
	// A file upload has no visible chat effect until an attachment post
	// references it. An uncertain upload can leave an orphan, but a retry
	// cannot duplicate a chat post.
	case postMayHaveSucceeded(err), errors.Is(err, errFileRoomUnconfirmed), errors.Is(err, errFileDeliveryBusy),
		errors.Is(err, errFileReadPending), errors.Is(err, errFileReadTimedOut), errors.Is(err, errFileReadFailed):
		return delivery.Result{Outcome: delivery.Deferred, Err: err}
	case errors.As(err, &status):
		switch status {
		case http.StatusUnauthorized, http.StatusTooManyRequests:
			// Invalid credentials hold the checkpoint on the authorization
			// path. The pacer normally handles a typed 429 before this point.
			return fileAuthorityResult(err)
		}
		// A bare 400 or upload-only 403 does not prove permanent loss.
		if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
			return delivery.Result{Outcome: delivery.Deferred, Err: status}
		}
	}
	return fileAuthorityResult(err)
}

func fileAuthorityResult(err error) delivery.Result {
	if errors.Is(err, errFileRoomClosed) {
		return delivery.Result{Outcome: delivery.Skipped}
	}
	return delivery.Result{Outcome: delivery.Refused, Err: err}
}

func fileReadReason(err error) error {
	switch {
	case errors.Is(err, conversation.ErrChatFileGone):
		return conversation.ErrChatFileGone
	case errors.Is(err, session.ErrInvalidInput):
		return errFileReadPending
	case errors.Is(err, context.DeadlineExceeded):
		return errFileReadTimedOut
	default:
		return errFileReadFailed
	}
}

func validFilePostReceipt(found post) bool {
	return len(found.FileIDs) == 1 && found.FileIDs[0] != ""
}

func (s *eventSender) attachExport(ctx context.Context, room conversation.Conversation, event conversation.Event, fileID string) delivery.Result {
	identity := s.worker.answerIdentity(room, event)
	result := s.createFilePost(ctx, post{Message: identity.prefix + "Shared a file.", Props: identity.props, FileIDs: []string{fileID}, authorFallback: identity.fallback})
	if result.outcome != deliveryConfirmed {
		return outputResult(result)
	}
	return s.confirmAttachedExport(ctx, result.post, fileID)
}

func (s *eventSender) confirmAttachedExport(ctx context.Context, saved post, fileID string) delivery.Result {
	if saved.ID == "" || saved.ChannelID != s.channelID ||
		!s.verifyFileAssociation(ctx, saved.ID, fileID) {
		return delivery.Result{Outcome: delivery.Unconfirmed, Err: errResponse}
	}
	return delivery.Result{Outcome: delivery.Delivered}
}

func (s *eventSender) verifyFileAssociation(parent context.Context, postID, fileID string) bool {
	ctx, cancel := context.WithTimeout(parent, fileVerifyBudget)
	defer cancel()
	for ctx.Err() == nil {
		info, err := s.worker.client.fileInfo(ctx, fileID)
		if err == nil && info.PostID != "" {
			return info.ID == fileID && info.PostID == postID && info.ChannelID == s.channelID
		}
		if !wait(ctx, fileVerificationInterval) {
			return false
		}
	}
	return false
}

func (s *eventSender) refuseFile(sequence uint64, message string) delivery.Result {
	s.fileRefusal = fileRefusal{sequence: sequence, message: message}
	return delivery.Result{Outcome: delivery.Refused, Permanent: true}
}

func exportSize(value any) int64 {
	switch n := value.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	default:
		return -1
	}
}
