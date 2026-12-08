package conversation

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const chatFileTool = "send_file_to_chat"

type chatFileReader interface {
	ReadWorkspaceFile(ctx context.Context, ownerID, sessionID, incarnation, relative string, limit int64) ([]byte, error)
}

// processTools is frozen with the generation's Create key. Codex uses the
// same groups again when the execution's handshake opens its thread.
type processTools struct {
	Messenger bool `bson:"messenger,omitempty"`
	ChatFiles bool `bson:"chat_files,omitempty"`
}

func (t processTools) channel(paired bool) bool {
	return paired || t.Messenger || t.ChatFiles
}

func (r *runner) startTools(role Role) processTools {
	if r.conv.ServiceControlled {
		return processTools{}
	}
	a := r.conv.Participant(role)
	if a.StartTools != nil {
		return *a.StartTools
	}
	messenger := r.messengerTools(role)
	if a.PendingStart != nil && a.PendingStart.Generation == a.Generation && !r.conv.Paired() {
		// In the legacy Solo start record only Messenger added instructions.
		_, messenger = a.PendingStart.Data["instructions"]
	}
	return processTools{Messenger: messenger}
}

func (r *runner) chatFileTools(role Role) bool {
	if role != Primary {
		return false
	}
	r.service.mu.Lock()
	reader, available := r.service.chatFiles, r.service.chatFileAvailable
	r.service.mu.Unlock()
	if reader == nil || available == nil || !available(r.conv.OwnerID) {
		return false
	}
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	active, err := r.service.executions.RuntimeHas(ctx, r.conv.OwnerID, r.conv.SessionID, appRuntime.CapabilityChatFileExportV1)
	if err != nil && !errors.Is(err, execution.ErrUnsupportedRuntime) {
		r.service.logger.Warn("conversation could not verify the chat file runtime capability", "conversation_id", r.conv.ID, "error", err)
	}
	return err == nil && active
}
