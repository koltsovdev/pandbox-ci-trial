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

// chatFileStore reads workspace files. It also keeps the copies of exports
// that only the web conversation offers.
type chatFileStore interface {
	chatFileReader
	UploadFile(ctx context.Context, ownerID, sessionID, name string, content []byte) (string, error)
	ReadFile(ctx context.Context, ownerID, sessionID, name string) ([]byte, error)
}

// processTools is frozen with the generation's Create key. Codex uses the
// same groups again when the execution's handshake opens its thread.
type processTools struct {
	Messenger bool `bson:"messenger,omitempty"`
	ChatFiles bool `bson:"chat_files,omitempty"`
	Questions bool `bson:"questions,omitempty"`
	Merges    bool `bson:"merges,omitempty"` // only with Questions
}

func (t processTools) channel(paired bool) bool {
	return paired || t != (processTools{})
}

// nextTools selects the tools of the next start. The ready hint needs only
// the question setting and whether there will be any instructions. Once the
// channel is known, it can skip the remaining runtime checks.
func (r *runner) nextTools(role Role, forHint bool) processTools {
	if r.conv.ServiceControlled {
		return processTools{}
	}
	tools := processTools{Messenger: r.messengerTools(role), Questions: r.questionTools(role)}
	if !forHint || !tools.channel(r.conv.Paired()) {
		tools.ChatFiles = r.chatFileTools(role)
	}
	if !forHint && tools.Questions {
		tools.Merges = r.mergeTools()
	}
	return tools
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

// chatFileTools reports whether the next process of role gets the file tool.
func (r *runner) chatFileTools(role Role) bool {
	if role != Primary {
		return false
	}
	r.service.mu.Lock()
	files := r.service.chatFiles
	r.service.mu.Unlock()
	return files != nil && r.runtimeOffers(appRuntime.CapabilityChatFileExportV1)
}

// runtimeOffers reports whether a process may get the tool of an optional
// capability. Only a definite answer of the runtime hides it: a failure to
// ask must not cost the process its tool, because every request is checked
// again.
func (r *runner) runtimeOffers(capability string) bool {
	ctx, cancel := context.WithTimeout(r.ctx, lookupTimeout)
	defer cancel()
	active, err := r.service.executions.RuntimeHas(ctx, r.conv.OwnerID, r.conv.SessionID, capability)
	if errors.Is(err, execution.ErrUnsupportedRuntime) {
		return false
	}
	if err != nil {
		r.service.logger.Warn("conversation could not verify a runtime capability", "conversation_id", r.conv.ID, "capability", capability, "error", err)
		return true
	}
	return active
}
