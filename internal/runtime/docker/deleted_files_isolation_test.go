package docker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	volumetypes "github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

type blockedRetainedVolumeEngine struct {
	*ownerStorageEngine
	blocked string
	refuse  bool
}

func (e *blockedRetainedVolumeEngine) VolumeRemove(ctx context.Context, name string, options client.VolumeRemoveOptions) (client.VolumeRemoveResult, error) {
	if name != e.blocked {
		return e.ownerStorageEngine.VolumeRemove(ctx, name, options)
	}
	if options.Force {
		return client.VolumeRemoveResult{}, errors.New("forced blocked volume removal")
	}
	if e.refuse {
		return client.VolumeRemoveResult{}, errors.New("volume is referenced by a recovery container")
	}
	return client.VolumeRemoveResult{}, nil
}

func TestBlockedRetentionManifestDoesNotPreventOtherCollection(t *testing.T) {
	for _, lowSpace := range []bool{false, true} {
		for _, blockedBy := range []string{"engine", "installation", "replaced", "referenced", "unconfirmed-removal"} {
			t.Run(blockedBy+map[bool]string{false: "/expired", true: "/low-space"}[lowSpace], func(t *testing.T) {
				runtime, engine, store, identity := deletedFileFixture(t)
				if err := runtime.Delete(t.Context(), identity); err != nil {
					t.Fatal(err)
				}
				valid := store.records[0]
				blocked := valid
				blocked.ID, blocked.SessionID = "blocked-container", "blocked-session"
				blocked.ImageID = "" // Capacity probing is a separate Docker boundary.
				blocked.DeletedAt = valid.DeletedAt.Add(-time.Hour)
				blocked.ExpiresAt = valid.ExpiresAt.Add(-time.Hour)
				name := strings.Repeat("c", 64)
				engine.volumes[name] = volumetypes.Volume{Name: name, CreatedAt: "2026-10-31T00:00:00Z", Driver: "local"}
				blocked.Volumes = []appRuntime.DisposableVolume{{Name: name, CreatedAt: engine.volumes[name].CreatedAt}}
				switch blockedBy {
				case "engine":
					blocked.EngineID = "other-engine"
				case "installation":
					blocked.InstallationID = "other-installation"
				case "replaced":
					blocked.Volumes[0].CreatedAt = "previous-generation"
				default:
					runtime.engine = &blockedRetainedVolumeEngine{ownerStorageEngine: engine, blocked: name, refuse: blockedBy == "referenced"}
				}
				store.records = []appRuntime.DeletedFiles{blocked, valid}
				var logs bytes.Buffer
				runtime.logger = slog.New(slog.NewJSONHandler(&logs, nil))
				now := valid.ExpiresAt
				if lowSpace {
					now = valid.DeletedAt.Add(time.Minute)
				}
				for range 3 {
					if err := runtime.CollectDeletedFiles(t.Context(), now, lowSpace); err == nil {
						t.Fatal("blocked manifest was not reported")
					}
					if len(store.records) != 1 || store.records[0].ID != blocked.ID || len(engine.volumes) != 1 {
						t.Fatalf("blocked record wedged unrelated collection: records=%+v volumes=%v", store.records, engine.volumes)
					}
					if _, ok := engine.volumes[name]; !ok {
						t.Fatal("blocked volume was removed")
					}
				}
				if blockedBy == "replaced" || blockedBy == "referenced" || blockedBy == "unconfirmed-removal" {
					if !strings.Contains(logs.String(), `"volume_id":"`+name+`"`) || !strings.Contains(logs.String(), `"failure_operation":"disposable_volume_`) {
						t.Fatalf("missing exact-volume diagnostics: %s", logs.String())
					}
				}
				if !strings.Contains(logs.String(), `"event":"sandbox_files_collection_blocked"`) || !strings.Contains(logs.String(), `"container_id":"blocked-container"`) {
					t.Fatalf("missing correlated blocked-manifest event: %s", logs.String())
				}
			})
		}
	}
}
