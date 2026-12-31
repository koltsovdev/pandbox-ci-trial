package conversation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	_ "golang.org/x/image/webp"
)

const (
	questionImagesBytes = 30 << 20
	// Leave time for numbering, saving the question and replying to the tool.
	questionImagesTimeout = 20 * time.Second
)

// QuestionImage describes a saved copy. The sandbox and digest locate it
// even after the agent replaces the original file or the question closes.
type QuestionImage struct {
	Caption string `bson:"caption" json:"caption"`
	Type    string `bson:"type" json:"type"`
	Width   int    `bson:"width" json:"width"`
	Height  int    `bson:"height" json:"height"`
	Size    int64  `bson:"size" json:"size"`
	SHA256  string `bson:"sha256" json:"-"`
}

type questionImagePreparation struct {
	role        Role
	generation  int
	executionID string
	sequence    uint64
	request     *questionRequestEvent
}

// prepareQuestionImages runs on the stream reader. The runner checks the
// request before any I/O and again in output and questionRequest.
func (r *runner) prepareQuestionImages(ctx context.Context, prep questionImagePreparation) bool {
	q := prep.request
	var roomID string
	var source chatFileSource
	if !r.postWait(ctx, func() {
		a, _, current := r.currentReader(prep.role, prep.generation, prep.executionID)
		if !current || prep.sequence <= a.Cursor || !q.DeadlineAt.After(r.service.now()) || a.peerBacklogFull() {
			return
		}
		if _, seen := a.peerOutcome(q.PeerRequestID); seen {
			return
		}
		if code, _ := r.questionRefusal(prep.role); code != "" || r.questionLimitRefusal() != "" {
			return
		}
		roomID = r.conv.ID
		source.ownerID, source.sessionID = r.conv.OwnerID, r.conv.SessionID
	}) {
		return false
	}
	if source.sessionID == "" {
		return true
	}
	ctx, cancel := context.WithDeadline(ctx, minTime(q.DeadlineAt.Add(-peerReplyTimeout), time.Now().Add(questionImagesTimeout)))
	defer cancel()
	s := r.service
	record, err := s.chatFileExecution(ctx, source.ownerID, source.sessionID, prep.executionID)
	if err != nil {
		q.refusal = s.questionImageFailure(roomID, 1, "The current workspace could not be verified.", err)
		return true
	}
	source.incarnation = record.RuntimeIncarnation
	remaining := int64(questionImagesBytes)
	// Earlier copies remain if a later image fails. Other cards can share them by digest.
	for i, input := range q.form.sources {
		source.relative = input.path
		saved, reason, err := s.copyQuestionImage(ctx, source, remaining)
		if err != nil {
			q.refusal = s.questionImageFailure(roomID, i+1, reason, err)
			return true
		}
		if reason != "" {
			q.refusal = invalidQuestion(fmt.Sprintf("Image %d: %s", i+1, reason))
			return true
		}
		saved.Caption = input.caption
		q.images = append(q.images, saved)
		remaining -= saved.Size
	}
	latest, err := s.chatFileExecution(ctx, source.ownerID, source.sessionID, prep.executionID)
	if err == nil && latest.RuntimeIncarnation != source.incarnation {
		err = errChatFileStaleProcess
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		q.refusal = s.questionImageFailure(roomID, len(q.images), "The current workspace could not be verified after copying the images.", err)
	}
	return true
}

func (s *Service) questionImageFailure(roomID string, number int, reason string, err error) execution.PeerDecision {
	// A wrapped storage error can include a private workspace path.
	cause := fmt.Errorf("%T", err)
	for _, known := range []error{context.Canceled, context.DeadlineExceeded, errChatFileStaleProcess, execution.ErrNotFound,
		appRuntime.ErrSandboxIdentityMismatch, session.ErrWorkspaceFileUnavailable, errChatFileCopy} {
		if errors.Is(err, known) {
			cause = known
			break
		}
	}
	s.logger.Warn("conversation could not prepare a question image", "conversation_id", roomID,
		"image_number", number, "reason", reason, "error", cause)
	decision := chatFileRefusal(cause)
	switch decision.Code {
	case "stale_process":
		reason += " The agent process or its sandbox was replaced."
	case "export_unavailable":
		reason += " Try again later."
	}
	decision.Message = fmt.Sprintf("No question was created. Image %d: %s", number, reason)
	return decision
}

func chatImageConfig(data []byte) (config image.Config, format, refusal string) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if !imageHasEnd(data, format) {
		return image.Config{}, "", "The image file is incomplete."
	}
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || (format != "png" && format != "jpeg" && format != "gif" && format != "webp") {
		return image.Config{}, "", "Use a PNG, JPEG, GIF or WebP image."
	}
	return cfg, format, ""
}

func (s *Service) copyQuestionImage(ctx context.Context, source chatFileSource, remaining int64) (QuestionImage, string, error) {
	oversized := fmt.Sprintf("The limit is %d MiB per image and %d MiB per question.", session.MaxUploadBytes>>20, questionImagesBytes>>20)
	if remaining <= 0 {
		return QuestionImage{}, oversized, nil
	}
	file, err := s.checkChatFile(ctx, source, min(remaining, session.MaxUploadBytes))
	switch {
	case errors.Is(err, appRuntime.ErrFileTooLarge):
		return QuestionImage{}, oversized, nil
	case errors.Is(err, appRuntime.ErrFileNotFound), errors.Is(err, appRuntime.ErrFileChanged):
		return QuestionImage{}, "The path does not name an available file in /workspace.", nil
	case err != nil:
		return QuestionImage{}, "The workspace file could not be read.", err
	}
	cfg, format, refusal := chatImageConfig(file.data)
	if refusal != "" {
		return QuestionImage{}, refusal, nil
	}
	files, _ := s.chatFileDependencies()
	ref := FileExportRef{SessionID: source.sessionID, SHA256: file.sha256}
	const saveFailed = "The image could not be saved."
	if files == nil {
		return QuestionImage{}, saveFailed, errChatFileCopy
	}
	if err := ctx.Err(); err != nil {
		return QuestionImage{}, saveFailed, err
	}
	if _, err := files.UploadFile(ctx, source.ownerID, source.sessionID, ref.copyName(), file.data); err != nil {
		return QuestionImage{}, saveFailed, err
	}
	if err := ctx.Err(); err != nil {
		return QuestionImage{}, saveFailed, err
	}
	return QuestionImage{Type: "image/" + format, Width: cfg.Width, Height: cfg.Height, Size: int64(len(file.data)), SHA256: file.sha256}, "", nil
}

// ReadQuestionImage serves only the verified saved copy of a retained question.
func (s *Service) ReadQuestionImage(ctx context.Context, ownerID, conversationID string, number int64, index int) (string, []byte, error) {
	c, err := s.loadStoredConversation(ctx, ownerID, conversationID)
	if err != nil {
		return "", nil, err
	}
	for _, q := range c.Questions {
		if q.Number != number || index < 0 || index >= len(q.Images) {
			continue
		}
		item := q.Images[index]
		ref := FileExportRef{SessionID: c.SessionID, SHA256: item.SHA256}
		data, err := s.ReadChatFileExport(ctx, ownerID, ref, item.Size)
		if errors.Is(err, ErrChatFileGone) {
			return "", nil, ErrNotFound
		}
		return item.Type, data, err
	}
	return "", nil, ErrNotFound
}
