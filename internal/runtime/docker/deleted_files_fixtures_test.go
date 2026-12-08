package docker

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	volumetypes "github.com/moby/moby/api/types/volume"
)

type deletedFilesStore struct {
	records []appRuntime.DeletedFiles
	failure error
}

func (s *deletedFilesStore) RetainDeletedFiles(_ context.Context, v appRuntime.DeletedFiles) (appRuntime.DeletedFiles, error) {
	if s.failure != nil {
		return v, s.failure
	}
	for _, existing := range s.records {
		if existing.ID == v.ID {
			return existing, nil
		}
	}
	s.records = append(s.records, v)
	return v, nil
}
func (s *deletedFilesStore) ListDeletedFiles(context.Context, string) ([]appRuntime.DeletedFiles, error) {
	return slices.Clone(s.records), nil
}
func (s *deletedFilesStore) ForgetDeletedFiles(_ context.Context, id string) error {
	s.records = slices.DeleteFunc(s.records, func(v appRuntime.DeletedFiles) bool { return v.ID == id })
	return nil
}

func deletedFileFixture(t *testing.T) (*Runtime, *ownerStorageEngine, *deletedFilesStore, appRuntime.Sandbox) {
	t.Helper()
	engine, identity := newOwnerStorageEngine()
	engine.containerLabels[roleLabel] = appRuntime.RoleWorkspace
	identity.Role = appRuntime.RoleWorkspace
	engine.removeMakesMissing = true
	for index, path := range []string{"/workspace", "/home/sandbox"} {
		name := strings.Repeat(string(rune('a'+index)), 64)
		engine.mounts = append(engine.mounts, containertypes.MountPoint{Type: "volume", Name: name, Destination: path})
		engine.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: "2026-10-31T00:00:00Z", Driver: "local"}
	}
	store := &deletedFilesStore{}
	runtime := &Runtime{engine: engine, installationID: "test-installation", deletedFiles: store, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return runtime, engine, store, identity
}
