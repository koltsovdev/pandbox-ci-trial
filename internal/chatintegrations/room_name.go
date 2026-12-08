package chatintegrations

import (
	"context"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

const UnnamedRoom = "this room"

type sandboxLookup interface {
	Get(context.Context, string, string) (session.Record, error)
}

// LookupRoomName reads the sandbox's display identity without delaying a
// status or delivery notice indefinitely if the sandbox store is unavailable.
func LookupRoomName(ctx context.Context, sandboxes sandboxLookup, owner, sandboxID string) string {
	if sandboxes == nil || sandboxID == "" {
		return UnnamedRoom
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	sandbox, err := sandboxes.Get(ctx, owner, sandboxID)
	if err != nil {
		return UnnamedRoom
	}
	return SandboxRoomName(sandbox)
}

func SandboxRoomName(sandbox session.Record) string {
	if sandbox.DisplayIdentity != nil {
		if name := strings.TrimSpace(sandbox.DisplayIdentity.Name); name != "" {
			return name
		}
	}
	return UnnamedRoom
}
