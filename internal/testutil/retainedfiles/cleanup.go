// Package retainedfiles releases only the exact retained volumes owned by an
// isolated real-Docker fixture. It never prunes shared Docker resources.
package retainedfiles

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/client"
)

func Register(t *testing.T, repository appRuntime.DeletedFilesRepository, installation string) {
	t.Helper()
	docker, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docker.Close() })
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		records, err := repository.ListDeletedFiles(ctx, installation)
		if err != nil {
			t.Errorf("list fixture retained files: %v", err)
			return
		}
		if len(records) == 0 {
			return
		}
		info, err := docker.Info(ctx, client.InfoOptions{})
		if err != nil {
			t.Errorf("identify fixture Docker engine: %v", err)
			return
		}
		for _, record := range records {
			if record.InstallationID != installation || record.EngineID != info.Info.ID {
				t.Errorf("fixture retention identity mismatch: %s", record.ID)
				continue
			}
			for _, ref := range slices.Concat(record.Volumes, record.ImmediateVolumes) {
				removeVolume(t, ctx, docker, ref)
			}
		}
	})
}

func removeVolume(t *testing.T, ctx context.Context, docker *client.Client, ref appRuntime.DisposableVolume) {
	t.Helper()
	volume, err := docker.VolumeInspect(ctx, ref.Name, client.VolumeInspectOptions{})
	if errdefs.IsNotFound(err) {
		return
	}
	if err != nil || volume.Volume.CreatedAt != ref.CreatedAt {
		t.Errorf("fixture volume identity unavailable or replaced: %s: %v", ref.Name, err)
		return
	}
	if _, err := docker.VolumeRemove(ctx, ref.Name, client.VolumeRemoveOptions{Force: false}); err != nil && !errdefs.IsNotFound(err) {
		t.Errorf("remove fixture retained volume %s: %v", ref.Name, err)
		return
	}
	if _, err := docker.VolumeInspect(ctx, ref.Name, client.VolumeInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Errorf("fixture retained volume still exists: %s: %v", ref.Name, err)
		return
	}
}
