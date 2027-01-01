package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const chatFileAdmissionTimeout = 14 * time.Second

var (
	ErrNoChatFileTarget        = errors.New("the room has no connected chat")
	ErrAmbiguousChatFileTarget = errors.New("the room has more than one connected chat")
	ErrChatFileGone            = errors.New("the workspace file is no longer available for delivery")
	errChatFileCopy            = errors.New("the copy of the file could not be saved")
	errChatFileTargetUnknown   = errors.New("the connected chat could not be determined")
)

// ChatFileTarget resolves the current integration, never a destination supplied
// by the tool. The provider can impose a smaller file limit, if known.
type ChatFileTarget func(ctx context.Context, ownerID, conversationID string) (FileExportRef, int64, error)

// webOnlyExportNotice tells the agent that no chat receives the file.
const webOnlyExportNotice = "The file is available only in the web conversation: no connected chat can receive it."

// SetChatFileExports installs the file store and the exact target resolver. The
// store alone offers the tool to new executions. Requests are refused as
// temporary until the resolver is installed.
func (s *Service) SetChatFileExports(files chatFileStore, target ChatFileTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chatFiles, s.chatFileTarget = files, target
}

func (s *Service) chatFileDependencies() (chatFileStore, ChatFileTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chatFiles, s.chatFileTarget
}

type chatFileRequest struct {
	Type          string    `json:"type"`
	PeerRequestID string    `json:"peer_request_id"`
	DeadlineAt    time.Time `json:"deadline_at"`
	Path          string    `json:"path"`
}

type chatFileAdmission struct {
	request  chatFileRequest
	decision execution.PeerDecision
	ref      *FileExportRef
	name     string
	size     int
	width    int
	height   int
}

func decodeChatFileRequest(data []byte) *chatFileAdmission {
	var request chatFileRequest
	if json.Unmarshal(data, &request) != nil || request.Type != execution.ChatFileRequestType || request.PeerRequestID == "" || len(request.PeerRequestID) > 64 {
		return nil
	}
	admission := &chatFileAdmission{request: request}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || !session.ValidWorkspaceFilePath(request.Path) {
		admission.decision = execution.PeerDecision{Code: "invalid_path", Message: "Supply only a file path relative to /workspace."}
	}
	return admission
}

func (r *runner) prepareChatFile(ctx context.Context, role Role, generation int, executionID string, event execution.Event, admission *chatFileAdmission) bool {
	var ownerID, roomID, sessionID string
	if !r.postWait(ctx, func() {
		if !r.chatFileAuthority(role, generation, executionID) || !admission.request.DeadlineAt.After(r.now()) {
			return
		}
		a := r.conv.Participant(role)
		if _, seen := a.peerOutcome(admission.request.PeerRequestID); seen || a.peerBacklogFull() || event.Sequence <= a.Cursor {
			return
		}
		ownerID, roomID, sessionID = r.conv.OwnerID, r.conv.ID, r.conv.SessionID
	}) {
		return false
	}
	if roomID != "" && admission.decision.Code == "" {
		r.service.readChatFileAdmission(ctx, ownerID, roomID, sessionID, executionID, admission)
	}
	return true
}

func (s *Service) readChatFileAdmission(parent context.Context, ownerID, roomID, sessionID, executionID string, admission *chatFileAdmission) {
	ctx, cancel := context.WithDeadline(parent, minTime(admission.request.DeadlineAt, time.Now().Add(chatFileAdmissionTimeout)))
	defer cancel()
	files, resolve := s.chatFileDependencies()
	if resolve == nil {
		admission.decision = chatFileRefusal(errChatFileTargetUnknown)
		return
	}
	ref, limit, err := resolve.orWebOnly(ctx, ownerID, roomID)
	if err != nil {
		admission.decision = chatFileRefusal(err)
		return
	}
	record, err := s.chatFileExecution(ctx, ownerID, sessionID, executionID)
	if err != nil {
		admission.decision = chatFileRefusal(err)
		return
	}
	file, err := s.checkChatFile(ctx, chatFileSource{ownerID: ownerID, sessionID: sessionID, incarnation: record.RuntimeIncarnation, relative: admission.request.Path}, limit)
	if err != nil {
		admission.decision = chatFileRefusal(err)
		return
	}
	current, latestLimit, err := resolve.orWebOnly(ctx, ownerID, roomID)
	if err != nil {
		admission.decision = chatFileRefusal(err)
		return
	}
	if current != ref {
		admission.decision = execution.PeerDecision{Code: "chat_changed", Message: "The connected chat changed while reading the file."}
		return
	}
	if latestLimit > 0 && int64(len(file.data)) > latestLimit {
		admission.decision = chatFileRefusal(appRuntime.ErrFileTooLarge)
		return
	}
	latest, err := s.chatFileExecution(ctx, ownerID, sessionID, executionID)
	if err != nil || latest.RuntimeIncarnation != record.RuntimeIncarnation {
		admission.decision = chatFileRefusal(errChatFileStaleProcess)
		return
	}
	ref.SessionID, ref.RuntimeIncarnation, ref.RelativePath, ref.SHA256 = sessionID, record.RuntimeIncarnation, admission.request.Path, file.sha256
	if ref.WebOnly() {
		if _, err := files.UploadFile(ctx, ownerID, sessionID, ref.copyName(), file.data); err != nil {
			s.logger.Warn("conversation could not save the copy of a shared file", "conversation_id", roomID, "error", err)
			admission.decision = chatFileRefusal(errChatFileCopy)
			return
		}
	}
	if ctx.Err() != nil {
		admission.decision = chatFileRefusal(ctx.Err())
		return
	}
	admission.ref, admission.name, admission.size = &ref, file.name, len(file.data)
	if cfg, _, refusal := chatImageConfig(file.data); refusal == "" {
		admission.width, admission.height = cfg.Width, cfg.Height
	}
}

// orWebOnly resolves the destination. A room without a usable chat has none,
// which is not an error: the web conversation still offers the file.
func (resolve ChatFileTarget) orWebOnly(ctx context.Context, ownerID, roomID string) (FileExportRef, int64, error) {
	ref, limit, err := resolve(ctx, ownerID, roomID)
	switch {
	case errors.Is(err, ErrNoChatFileTarget):
		return FileExportRef{}, 0, nil
	case err != nil:
		return FileExportRef{}, 0, err
	case !ref.HasDestination():
		return FileExportRef{}, 0, errChatFileTargetUnknown
	}
	return ref, limit, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func chatFileRefusal(err error) execution.PeerDecision {
	switch {
	case errors.Is(err, ErrAmbiguousChatFileTarget):
		return execution.PeerDecision{Code: "chat_ambiguous", Message: "More than one chat is connected to this room."}
	case errors.Is(err, appRuntime.ErrFileTooLarge):
		return execution.PeerDecision{Code: "file_too_large", Message: "The file exceeds the chat export size limit."}
	case errors.Is(err, appRuntime.ErrFileNotFound), errors.Is(err, appRuntime.ErrFileChanged):
		return execution.PeerDecision{Code: "file_unavailable", Message: "The path does not name an available regular workspace file."}
	case errors.Is(err, errChatFileStaleProcess), errors.Is(err, execution.ErrNotFound), errors.Is(err, appRuntime.ErrSandboxIdentityMismatch):
		return execution.PeerDecision{Code: "stale_process", Message: "This execution is no longer the current primary."}
	default:
		return execution.PeerDecision{Code: "export_unavailable", Message: "Pandbox could not verify the chat, read the file or save its copy. Try again later."}
	}
}

func (r *runner) admitChatFile(role Role, generation int, sequence uint64, a *Participant, admission *chatFileAdmission) {
	request := admission.request
	if !request.DeadlineAt.After(r.now()) || sequence <= a.Cursor {
		return
	}
	id := a.ExecutionID
	if decision, seen := a.peerOutcome(request.PeerRequestID); seen {
		r.afterSave(func() { r.replyPeer(role, id, request.PeerRequestID, decision) })
		return
	}
	decision := admission.decision
	switch {
	case !r.chatFileAuthority(role, generation, id):
		decision = chatFileRefusal(errChatFileStaleProcess)
	case a.peerBacklogFull():
		r.replyPeer(role, id, request.PeerRequestID, execution.PeerDecision{Code: "peer_busy", Message: "Too many requests are waiting for acknowledgement."})
		return
	case admission.ref != nil:
		exportID := peerMessageID(r.conv.ID, id, strconv.Itoa(generation)+"/"+request.PeerRequestID)
		data := map[string]any{"export_id": exportID, "name": admission.name, "size": admission.size}
		if admission.width > 0 && admission.height > 0 {
			data["width"], data["height"] = admission.width, admission.height
		}
		r.record(EventAgentFileExport, role, data)
		event := &r.unsent[len(r.unsent)-1]
		before := eventSize(*event)
		event.FileExport = admission.ref
		r.sizeOutbox(eventSize(*event) - before)
		decision = execution.PeerDecision{OK: true, MessageID: exportID}
		if admission.ref.WebOnly() {
			decision.Message = webOnlyExportNotice
		}
	case decision.Code == "":
		decision = chatFileRefusal(nil)
	}
	a.rememberPeer(request.PeerRequestID, sequence, decision)
	r.afterSave(func() { r.replyPeer(role, id, request.PeerRequestID, decision) })
}

// ReadChatFileExport verifies the immutable source again, or the saved copy of
// a web-only export. Only the verified buffer can go to the provider or the
// browser. The producing execution may have ended.
func (s *Service) ReadChatFileExport(ctx context.Context, ownerID string, ref FileExportRef, size int64) ([]byte, error) {
	source := chatFileSource{ownerID: ownerID, sessionID: ref.SessionID, incarnation: ref.RuntimeIncarnation, relative: ref.RelativePath}
	if ref.WebOnly() {
		source.copyName = ref.copyName()
	}
	file, err := s.checkChatFile(ctx, source, max(size, 1))
	switch {
	case errors.Is(err, session.ErrNotFound), errors.Is(err, session.ErrWorkspaceFileUnavailable), errors.Is(err, appRuntime.ErrSandboxContainerMissing), errors.Is(err, appRuntime.ErrSandboxIdentityMismatch),
		errors.Is(err, appRuntime.ErrFileNotFound), errors.Is(err, appRuntime.ErrFileChanged), errors.Is(err, appRuntime.ErrFileTooLarge):
		return nil, ErrChatFileGone
	case err != nil:
		return nil, err
	case int64(len(file.data)) != size || file.sha256 != ref.SHA256:
		return nil, ErrChatFileGone
	default:
		return file.data, nil
	}
}
