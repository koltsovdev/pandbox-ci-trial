//go:build integration

package mongodb

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// putFixtureCatalog stores one complete catalog with its latest release.
func putFixtureCatalog(t *testing.T, store *Store, ctx context.Context, key tools.ComponentCatalogKey, release tools.ComponentRelease) {
	t.Helper()
	now := time.Now().UTC()
	value := tools.ComponentCatalog{ID: key.StorageID(), Key: key, Releases: []tools.ComponentRelease{release}, Complete: true, PublishedAt: &now,
		Latest:  &tools.ComponentLatest{Release: release, ObservedAt: now, ValidUntil: now.Add(time.Hour)},
		Refresh: tools.CatalogRefresh{Phase: tools.CatalogIdle, Continuation: tools.CatalogContinuation{Visited: []string{}, Releases: []tools.ComponentRelease{}}}}
	if _, err := store.database.Collection(ToolCatalogsCollection).ReplaceOne(ctx, bson.M{"_id": key.StorageID()}, value, options.Replace().SetUpsert(true)); err != nil {
		t.Fatal(err)
	}
}

// State-transition proof: a profile persisted as c17b628b leaves it is admitted
// by the candidate Worker while its service image is still unavailable.
//
// c17b628b saved the profile's desired target (UnitDesired, with the frozen
// service digest) and then returned in its service loop before publishing,
// because the image was not available (c17b628b
// tools/tool_unit_profiles.go:178,212-236). The row here is that state in real
// MongoDB: the same definition and exact digest, its tool unit ready, the
// target saved, no admitted release. The candidate Worker starts against it
// and, with every download of that image failing, publishes the same profile
// ID, revision and pin, with no edit and no Retry, and reports the image as
// not available. The owner's deployment is the actual c17b628b upgrade.
func TestPredecessorShapedPendingProfileIsAdmittedByTheCandidateWorker(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	seedOfflineRollbackCatalogs(t, ctx, store)
	now := time.Now().UTC().Truncate(time.Millisecond)
	base := artifact.LocalImage{EngineID: "fixture", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, fmt.Appendf(nil, `#!/bin/sh
case "$*" in
  'info --format {{json .}}') echo '{"ID":"fixture","OSType":"linux","Architecture":"amd64","NCPU":1,"CgroupVersion":"2"}' ;;
  'image inspect --format {{json .}} %s') echo '{"Id":"%s","Os":"linux","Architecture":"amd64"}' ;;
  'image inspect --format {{json .Config.Labels}} %s') echo '{"io.pandbox.tool-unit.abi":"fixture-abi","io.pandbox.runtime.contract":"fixture-runtime"}' ;;
  *) exit 1 ;;
esac
`, base.ImageID, base.ImageID, base.ImageID), 0o700); err != nil {
		t.Fatal(err)
	}
	builder := tools.BuildxBuilder{DockerBinary: docker, EngineID: base.EngineID}
	config := tools.ServiceConfig{Platform: base.Platform, BaseImage: base.ImageID,
		CatalogSources: tools.CatalogSourcesForEndpoints(rollbackCatalogEndpoint, rollbackCatalogEndpoint)}

	// The catalogs the target was frozen from: one tool and MongoDB 8.0.29.
	toolKey, serviceKey := config.ComponentKey("tools", "go"), config.ComponentKey("services", "mongo")
	putFixtureCatalog(t, store, ctx, toolKey, tools.ComponentRelease{Version: "1.24.6", Backend: "fixture:go", SourceIdentity: "fixture:go:1.24.6"})
	putFixtureCatalog(t, store, ctx, serviceKey, tools.ComponentRelease{Version: "8.0.29",
		IndexDigest: "sha256:" + strings.Repeat("8", 64), PlatformDigest: "sha256:" + strings.Repeat("9", 64)})
	catalogs := map[string]tools.ComponentCatalog{}
	for name, key := range map[string]tools.ComponentCatalogKey{"tools:go": toolKey, "services:mongo": serviceKey} {
		catalog, err := store.ReadComponentCatalog(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		catalogs[name] = catalog
	}
	definition := environment.Definition{
		Tools:    []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectExact, Version: "1.24.6"}}},
		Services: []environment.ServiceChoice{{ID: "mongo", Selector: environment.Selector{Kind: environment.SelectExact, Version: "8.0.29"}, MongoMode: "standalone"}}}
	profile := environment.Profile{ID: "owner-mongo-profile", OwnerID: "owner", Name: "Owner's MongoDB", Revision: 1,
		Definition: definition, CreatedAt: now, UpdatedAt: now}
	if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	target, jobs, err := builder.ToolUnitFixtureTarget(ctx, base.ImageID, definition, catalogs, now)
	if err != nil || len(jobs) != 1 || len(target.Services) != 1 {
		t.Fatalf("fixture target: %d jobs, %+v, %v", len(jobs), target.Services, err)
	}
	pin := target.Services[0]
	// Tools satisfied: the unit is installed, verified and published.
	for _, job := range jobs {
		digest := strings.Repeat("c", 64)
		install := job.Input.InstalledKey(digest)
		unit := artifact.ToolUnit{QueueKey: job.Key, InstallKey: install, AttemptID: "fixture-" + job.Input.Tool, EngineID: base.EngineID,
			Volume: "pandbox-pending-" + job.Input.Tool, ManifestSHA256: strings.Repeat("b", 64), Verification: job.Verification.Key(install),
			Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{job.Input.Tool}}}
		job.FrozenDigest, job.Published, job.Status, job.Stage, job.CreatedAt, job.UpdatedAt = digest, &unit, tools.ArtifactReady, "verified", now, now
		if job.ReadyUnit() == nil {
			t.Fatalf("the fixture unit is not ready: %+v", job)
		}
		if _, err := store.toolUnits().InsertOne(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	// The predecessor's own write: the desired target, then nothing more.
	if applied, err := store.SetToolCompositionDesired(ctx, profile, target, now); err != nil || !applied {
		t.Fatalf("save the desired target: %t %v", applied, err)
	}
	before, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.UnitDesired == nil || before.UnitReady != nil || before.DecideAdmission(time.Now()).State == environment.AdmissionAdmitted ||
		len(before.UnitDesired.Services) != 1 || before.UnitDesired.Services[0].Image != pin.Image {
		t.Fatalf("the row is not the predecessor's pending state: desired=%+v ready=%+v", before.UnitDesired, before.UnitReady)
	}

	// The service image stays unavailable: absent from the Engine, and every
	// download fails.
	var pulls atomic.Int32
	images := tools.ServiceImageResolver{
		EnsureCachedImage: func(context.Context, string, string) (string, error) {
			return "", &appRuntime.ProvisioningFault{Reason: appRuntime.ServiceImagePrefetchMissing, Cause: errors.New("not cached")}
		},
		EnsureImage: func(_ context.Context, image, _ string) (string, error) {
			if image == pin.Image {
				pulls.Add(1)
			}
			return "", &appRuntime.ProvisioningFault{Reason: "dependency_unavailable", RetryAfter: time.Minute, Cause: errors.New("registry unavailable")}
		},
	}
	worker, err := tools.NewWorker(store, nil, builder, tools.WorkerConfig{Service: config, UnitVolumes: true, PollEvery: 50 * time.Millisecond,
		Mise: tools.MiseAdapter{Command: tools.LocalMiseCommand{Binary: "false"}}, ServiceImages: images})
	if err != nil {
		t.Fatal(err)
	}
	workerCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = worker.Run(workerCtx) }()
	finish := sync.OnceFunc(func() { stop(); <-done })
	defer finish()

	deadline := time.Now().Add(15 * time.Second)
	for {
		admitted, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
		if err != nil {
			t.Fatal(err)
		}
		state, report, err := store.readWorkerObservation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		live := tools.LiveServiceImages(report, state, time.Now().UTC())
		// The pull counter shows the candidate tried the target digest; the
		// receipt needs that digest's failure itself, not an earlier
		// "pulling" row without a reason.
		failed := len(live) == 1 && live[0].Image == pin.Image && live[0].State == tools.ServiceImageWaiting &&
			live[0].ReasonCode == "service_registry_unavailable"
		if admitted.DecideAdmission(time.Now()).State == environment.AdmissionAdmitted && pulls.Load() > 0 && failed {
			ready := admitted.PublishedComposition()
			if admitted.ID != profile.ID || admitted.Revision != 1 || admitted.PendingDefinition != nil || admitted.RetryRequested ||
				admitted.Definition.Services[0].Selector.Version != "8.0.29" || ready == nil || len(ready.Services) != 1 || ready.Services[0] != pin {
				t.Fatalf("admitted, but not the same profile and pin: revision=%d retry=%t pending=%+v ready=%+v", admitted.Revision, admitted.RetryRequested, admitted.PendingDefinition, ready)
			}
			if live[0].Image != pin.Image || live[0].State == tools.ServiceImageAvailable || live[0].Reason == "" {
				t.Fatalf("the service image is not reported as unavailable: %+v", live[0])
			}
			t.Logf("PANDBOX_PENDING_SERVICE_ADMISSION_RECEIPT profile=%s revision=%d image=%s image_state=%s reason=%q downloads_failed=%d edit=none retry=none",
				admitted.ID, admitted.Revision, pin.Image, live[0].State, live[0].ReasonCode, pulls.Load())
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the candidate Worker did not admit the pending profile: admission=%+v ready=%+v pulls=%d images=%+v",
				admitted.DecideAdmission(time.Now()), admitted.UnitReady, pulls.Load(), live)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
