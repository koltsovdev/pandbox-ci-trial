package conversation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

const (
	chatFileReadTimeout = 8 * time.Second
	chatFileReadSlots   = 4
)

var errChatFileStaleProcess = errors.New("the execution is no longer the current primary")

// chatFileSource is scoped by the Manager. Only the relative path comes from
// MCP. The sandbox and its incarnation come from the authorized execution.
type chatFileSource struct {
	ownerID, sessionID, incarnation, relative string
	copyName                                  string // set: read this saved copy instead
}

type checkedChatFile struct {
	data   []byte
	name   string
	sha256 string
}

// chatFileAuthority is evaluated on the runner before reading and before
// saving. The read itself runs on the stream reader so Stop and generation
// changes can proceed while the file is being read.
func (r *runner) chatFileAuthority(role Role, generation int, executionID string) bool {
	if role != Primary || r.fenced || r.ctx.Err() != nil || r.conv.Status != StatusActive || r.closing() {
		return false
	}
	a, _, ok := r.currentReader(role, generation, executionID)
	return ok && a.Ending == nil && a.StartTools != nil && a.StartTools.ChatFiles
}

// ChatFileDeliveryOpen reads just the persisted room fence. Stop saves its
// intent before returning, even when the sandbox still has work to drain.
func (s *Service) ChatFileDeliveryOpen(ctx context.Context, ownerID, id string) (bool, error) {
	return s.repository.ChatFileDeliveryOpen(ctx, ownerID, id)
}

func (s *Service) chatFileExecution(ctx context.Context, ownerID, sessionID, executionID string) (execution.Record, error) {
	record, err := s.executions.Lookup(ctx, ownerID, executionID)
	if err != nil {
		return execution.Record{}, err
	}
	if record.ID != executionID || record.OwnerID != ownerID || record.SessionID != sessionID ||
		record.RuntimeIncarnation == "" || record.Status != execution.StateRunning ||
		record.Agent == nil || record.Agent.Launcher != execution.PairLauncher {
		return execution.Record{}, errChatFileStaleProcess
	}
	return record, nil
}

// checkChatFile is used for both admission and delivery. Upload may only use
// these bytes after verifying the recorded size and digest.
func (s *Service) checkChatFile(ctx context.Context, source chatFileSource, limit int64) (checkedChatFile, error) {
	files, _ := s.chatFileDependencies()
	if files == nil {
		return checkedChatFile{}, errors.New("the workspace files are unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, chatFileReadTimeout)
	defer cancel()
	select {
	case s.chatFileSlots <- struct{}{}:
		defer func() { <-s.chatFileSlots }()
	case <-ctx.Done():
		return checkedChatFile{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return checkedChatFile{}, err
	}
	if limit <= 0 || limit > session.MaxUploadBytes {
		limit = session.MaxUploadBytes
	}
	var data []byte
	var err error
	if source.copyName != "" {
		data, err = files.ReadFile(ctx, source.ownerID, source.sessionID, source.copyName)
	} else {
		data, err = files.ReadWorkspaceFile(ctx, source.ownerID, source.sessionID, source.incarnation, source.relative, limit)
	}
	if err != nil {
		return checkedChatFile{}, err
	}
	if ctx.Err() != nil {
		return checkedChatFile{}, ctx.Err()
	}
	if int64(len(data)) > limit {
		return checkedChatFile{}, appRuntime.ErrFileTooLarge
	}
	digest := sha256.Sum256(data)
	return checkedChatFile{data: data, name: chatFileName(source.relative), sha256: hex.EncodeToString(digest[:])}, nil
}

func chatFileName(relative string) string {
	name := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == ':' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '_'
		}
		return r
	}, path.Base(relative)))
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}
