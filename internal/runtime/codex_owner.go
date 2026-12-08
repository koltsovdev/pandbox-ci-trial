package runtime

import (
	"context"
	"errors"
)

var ErrCodexOwnerHomeMissing = errors.New("owned Codex owner has no private home volume")

// CodexOwnerHome identifies storage, never credential contents. An adopted
// anonymous volume remains protected by the encrypted connection authority.
type CodexOwnerHome struct {
	EngineID       string  `json:"engine_id"`
	Volume         string  `json:"volume"`
	InstallationID string  `json:"installation_id"`
	Generation     string  `json:"generation"`
	CreatedAt      string  `json:"created_at"`
	AdoptedFrom    Sandbox `json:"adopted_from,omitempty"`
}

type CodexOwnerStorageRuntime interface {
	EnsureCodexOwnerHome(context.Context, string) (CodexOwnerHome, error)
	AdoptCodexOwnerHome(context.Context, Sandbox, string) (CodexOwnerHome, error)
	VerifyCodexOwnerHome(context.Context, CodexOwnerHome) error
	StopCodexOwner(context.Context, Sandbox) error
	DisposeCodexOwnerHome(context.Context, CodexOwnerHome) error
}

type RoleRuntimeImageVerifier interface {
	VerifyRoleRuntimeImage(context.Context, string, string) error
}
