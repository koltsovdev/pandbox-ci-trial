package session

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"
	"unicode"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// ErrWorkspaceFileUnavailable means the current workspace cannot resume file
// reads from this incarnation without operator intervention.
var ErrWorkspaceFileUnavailable = errors.New("workspace file access is unavailable")

const MaxWorkspaceFilePathBytes = 4096

// ValidWorkspaceFilePath accepts one clean relative file path. The runtime
// also opens it under a trusted root, regardless of how the path was checked.
func ValidWorkspaceFilePath(relative string) bool {
	if len(relative) > MaxWorkspaceFilePathBytes || relative == "." || !fs.ValidPath(relative) ||
		strings.Contains(relative, "\\") || strings.IndexFunc(relative, unicode.IsControl) >= 0 {
		return false
	}
	if len(relative) >= 2 && relative[1] == ':' && ((relative[0] >= 'A' && relative[0] <= 'Z') || (relative[0] >= 'a' && relative[0] <= 'z')) {
		return false
	}
	return validFileName(path.Base(relative))
}

// ReadWorkspaceFile uses only the owner's current workspace and asks the
// runtime bridge to prove it is the incarnation named by the caller.
func (s *Service) ReadWorkspaceFile(ctx context.Context, ownerID, id, incarnation, relative string, limit int64) ([]byte, error) {
	if !ValidWorkspaceFilePath(relative) || limit <= 0 || limit > MaxUploadBytes {
		return nil, ErrInvalidInput
	}
	if incarnation == "" {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	record, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return nil, err
	}
	if record.RuntimeIncarnation != incarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := workspaceFileState(record); err != nil {
		return nil, err
	}
	reader, ok := s.runtime.(appRuntime.WorkspaceFileReader)
	if !ok {
		return nil, appRuntime.ErrUnsupportedRuntime
	}
	content, err := reader.ReadWorkspaceFile(ctx, record.RuntimeIdentity(), relative, limit)
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > limit {
		return nil, appRuntime.ErrFileTooLarge
	}
	latest, err := s.Get(ctx, ownerID, id)
	if err != nil {
		return nil, err
	}
	if latest.ContainerID != record.ContainerID || latest.RuntimeIncarnation != incarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	if err := workspaceFileState(latest); err != nil {
		return nil, err
	}
	return content, nil
}

func workspaceFileState(record Record) error {
	switch {
	case record.Status == StateDeleted:
		return appRuntime.ErrFileNotFound
	case record.Status == StateIncompatible || record.RecoveryRequired():
		return ErrWorkspaceFileUnavailable
	case record.DeletionPhase != "" || (record.Status != StateReady && record.Status != StateRunning):
		return ErrInvalidInput
	default:
		return nil
	}
}
