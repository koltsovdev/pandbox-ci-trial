package docker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	volumetypes "github.com/moby/moby/api/types/volume"
)

func TestDeletedWorkspaceFilesSurviveRemovalUntilExpiry(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	tools := strings.Repeat("c", 64)
	extra := strings.Repeat("d", 64)
	for _, mount := range []containertypes.MountPoint{{Type: "volume", Name: tools, Destination: "/opt/pandbox/tools"}, {Type: "volume", Name: extra, Destination: "/other"}} {
		engine.mounts = append(engine.mounts, mount)
		engine.volumes[mount.Name] = volumetypes.Volume{Name: mount.Name, CreatedAt: "2026-10-31T00:00:00Z", Driver: "local"}
	}
	if err := runtime.Delete(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	if engine.removeOptions.RemoveVolumes || len(engine.volumes) != 2 || len(store.records) != 1 {
		t.Fatal("files removed with container or missing manifest")
	}
	manifest := store.records[0]
	if len(manifest.Volumes) != 2 || len(manifest.ImmediateVolumes) != 2 {
		t.Fatalf("unexpected recovery/cleanup scopes: %+v", manifest)
	}
	for _, name := range []string{tools, extra} {
		if _, exists := engine.volumes[name]; exists {
			t.Fatalf("non-file volume %s survived deletion", name)
		}
	}
	if manifest.SessionID != identity.SessionID || manifest.ExpiresAt.Sub(manifest.DeletedAt) != 24*time.Hour {
		t.Fatalf("manifest=%+v", manifest)
	}
	if err := runtime.CollectDeletedFiles(t.Context(), manifest.ExpiresAt.Add(-time.Second), false); err != nil {
		t.Fatal(err)
	}
	if len(engine.volumes) != 2 {
		t.Fatal("files removed before expiry")
	}
	if err := runtime.Delete(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	if !store.records[0].ExpiresAt.Equal(manifest.ExpiresAt) {
		t.Fatal("retry extended retention")
	}
	if err := runtime.CollectDeletedFiles(t.Context(), manifest.ExpiresAt, false); err != nil {
		t.Fatal(err)
	}
	if len(engine.volumes) != 0 || len(store.records) != 0 {
		t.Fatal("expired files were not collected")
	}
}
func TestRetentionRefusesContainerRemovalWithoutDurableManifest(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	store.failure = errors.New("storage unavailable")
	if err := runtime.Delete(t.Context(), identity); err == nil {
		t.Fatal("missing durable manifest accepted")
	}
	if engine.removed || len(engine.volumes) != 2 {
		t.Fatal("files deleted despite manifest failure")
	}
}

func TestImmediateVolumeCleanupRetriesAfterContainerRemoval(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	name := strings.Repeat("c", 64)
	engine.mounts = append(engine.mounts, containertypes.MountPoint{Type: "volume", Name: name, Destination: "/opt/pandbox/tools"})
	engine.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: "2026-10-31T00:00:00Z", Driver: "local"}
	runtime.engine = &blockedRetainedVolumeEngine{ownerStorageEngine: engine, blocked: name, refuse: true}
	if err := runtime.Delete(t.Context(), identity); err == nil || !engine.removed {
		t.Fatalf("blocked immediate cleanup did not retain retry authority: %v", err)
	}
	deadline := store.records[0].ExpiresAt
	runtime.engine = engine
	if err := runtime.Delete(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	if len(engine.volumes) != 2 || !store.records[0].ExpiresAt.Equal(deadline) {
		t.Fatal("retry removed recovery files or extended their deadline")
	}
	if _, exists := engine.volumes[name]; exists {
		t.Fatal("non-retained volume survived retry after container removal")
	}
}
func TestRetentionPreservesReferencedAndReplacedVolumes(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	if err := runtime.retainWorkspaceFiles(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	manifest := store.records[0]
	if err := runtime.CollectDeletedFiles(t.Context(), manifest.ExpiresAt, true); err != nil {
		t.Fatal(err)
	}
	if len(engine.volumes) != 2 {
		t.Fatal("referenced files removed")
	}
	engine.removed = true
	replaced := engine.volumes[manifest.Volumes[0].Name]
	replaced.CreatedAt = "new-generation"
	engine.volumes[replaced.Name] = replaced
	if err := runtime.CollectDeletedFiles(t.Context(), manifest.ExpiresAt, false); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CollectDeletedFiles(t.Context(), store.records[0].ExpiresAt, false); err == nil {
		t.Fatal("replaced volume accepted")
	}
	if len(engine.volumes) != 2 {
		t.Fatal("foreign volume removed")
	}
}
func TestLowSpaceCollectsOldestBeforeExpiry(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	if err := runtime.Delete(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	manifest := store.records[0]
	if err := runtime.CollectDeletedFiles(t.Context(), manifest.DeletedAt.Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	if len(engine.volumes) != 0 {
		t.Fatal("early collection did not release files")
	}
}

func (s *deletedFilesStore) ConfirmDeletedFiles(_ context.Context, id string, now time.Time) (appRuntime.DeletedFiles, error) {
	for index, record := range s.records {
		if record.ID == id {
			if !record.DeletionConfirmed {
				record.DeletionConfirmed = true
				record.DeletedAt = now
				record.ExpiresAt = now.Add(24 * time.Hour)
				s.records[index] = record
			}
			return record, nil
		}
	}
	return appRuntime.DeletedFiles{}, nil
}
func TestFailedContainerRemovalDoesNotSpendRecoveryWindow(t *testing.T) {
	runtime, engine, store, identity := deletedFileFixture(t)
	if err := runtime.retainWorkspaceFiles(t.Context(), identity); err != nil {
		t.Fatal(err)
	}
	prepared := store.records[0]
	engine.removed = true
	now := prepared.DeletedAt.Add(48 * time.Hour)
	if err := runtime.CollectDeletedFiles(t.Context(), now, false); err != nil {
		t.Fatal(err)
	}
	if len(engine.volumes) != 2 || !store.records[0].ExpiresAt.Equal(now.Add(24*time.Hour)) {
		t.Fatal("removal delay spent the recovery window")
	}
}
