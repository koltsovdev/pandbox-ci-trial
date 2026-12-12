//go:build integration

package mongodb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestEnvironmentProfileOwnerCASAndPublication(t *testing.T) {
	t.Run("APIConnectionsDurableAtomicCASAndProfileMetadata", runAPIConnectionsDurableAtomicCASAndProfileMetadata)
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	if err := store.Initialize(ctx); err != nil {
		t.Fatalf("repeated bootstrap: %v", err)
	}
	registryCheckedAt := time.Now().UTC()
	if err := store.PublishMiseRegistry(ctx, []tools.MiseRegistryEntry{{ID: "go", Backend: "core:go", Backends: []string{"core:go"}, Bins: []string{"go"}}}, registryCheckedAt); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishMiseRegistry(ctx, []tools.MiseRegistryEntry{{ID: "wrong", Backend: "core:wrong"}}, registryCheckedAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	registry, err := store.MiseRegistry(ctx)
	if err != nil || len(registry.Entries) != 1 || registry.Entries[0].ID != "go" {
		t.Fatalf("mise registry stale publication = %+v, %v", registry, err)
	}
	catalog, err := tools.NewCatalogService(store, tools.ServiceConfig{BaseImage: "sha256:base", Platform: "linux/amd64"})
	if err != nil {
		t.Fatal(err)
	}
	search, err := catalog.SearchMiseTools(ctx, "Go", 1, 20)
	if err != nil || len(search.Tools) != 1 || search.Tools[0].ID != "go" {
		t.Fatalf("mise registry = %+v,%v", search, err)
	}
	defaultProfile, err := store.EnvironmentProfile(ctx, "any-owner", environment.DefaultProfileID)
	if err != nil || defaultProfile.Name != "Default" || defaultProfile.Revision != 1 {
		t.Fatalf("default profile = %+v, %v", defaultProfile, err)
	}
	now := time.Now().UTC()
	profile := environment.Profile{ID: "profile-1", OwnerID: "owner-a", Name: "Chat Wars", Revision: 1, Definition: environment.DefaultDefinition(), CreatedAt: now, UpdatedAt: now}
	profile.Definition.ComponentOrder = []string{"tools:gitlab-cli", "tools:github-cli", "tools:codex", "tools:claude", "tools:python"}
	if err := store.CreateEnvironmentProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnvironmentProfile(ctx, "owner-b", profile.ID); !errors.Is(err, environment.ErrProfileNotFound) {
		t.Fatalf("cross-owner read = %v", err)
	}
	duplicate := profile
	duplicate.ID = "profile-2"
	if err := store.CreateEnvironmentProfile(ctx, duplicate); !errors.Is(err, environment.ErrProfileNameTaken) {
		t.Fatalf("duplicate active name = %v", err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, name := range []string{"First", "Second"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, updateErr := store.UpdateEnvironmentProfileCAS(ctx, profile.OwnerID, profile.ID, 1, name, profile.Definition, now.Add(time.Second))
			results <- updateErr
		}()
	}
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for updateErr := range results {
		switch {
		case updateErr == nil:
			successes++
		case errors.Is(updateErr, environment.ErrProfileConflict):
			conflicts++
		default:
			t.Fatalf("concurrent update: %v", updateErr)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("CAS results: success=%d conflict=%d", successes, conflicts)
	}
	updated, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
	if err != nil || updated.Revision != 2 || updated.Status != "preparing" {
		t.Fatalf("updated profile = %+v, %v", updated, err)
	}
	if !slices.Equal(updated.Definition.ComponentOrder, profile.Definition.ComponentOrder) {
		t.Fatalf("component order lost after persisted profile update: %v", updated.Definition.ComponentOrder)
	}
	workspaceImage := "sha256:" + strings.Repeat("a", 64)
	resolution := environment.Resolution{ResolvedAt: now, Platform: "linux/amd64", BaseImage: "sha256:base", BuildContract: environment.LegacyWorkspaceBuildContract, InstallerIdentity: "mise", BuildInputDigest: "lock", Tools: []environment.Tool{{ID: "go", Version: "1.19.13", Backend: "core:go", SourceIdentity: "go:1.19.13"}}, WorkspaceImage: workspaceImage, LocalImage: localTestImage(workspaceImage), Services: []environment.Service{}}
	resolution.WorkspaceBuildKey, resolution.EnvironmentFingerprint, err = resolution.Identity()
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := store.SetLegacyFixtureTarget(ctx, profile.ID, 1, resolution, now); err != nil || applied {
		t.Fatalf("stale desired = %t, %v", applied, err)
	}
	if applied, err := store.SetLegacyFixtureTarget(ctx, profile.ID, 2, resolution, now); err != nil || !applied {
		t.Fatalf("current desired = %t, %v", applied, err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, "stale", resolution, now); err == nil || applied {
		t.Fatalf("stale publication = %t, %v", applied, err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, resolution.EnvironmentFingerprint, resolution, now); err != nil || !applied {
		t.Fatalf("ready publication = %t, %v", applied, err)
	}
	renewed := resolution
	renewed.ResolvedAt = now.Add(time.Minute)
	renewed.ValidUntil = now.Add(2 * time.Hour)
	renewed.ObservedDesiredAt = &resolution.ResolvedAt
	renewed.ObservedDesiredFingerprint = resolution.EnvironmentFingerprint
	renewed.ObservedDesiredValidUntil = resolution.ValidUntil
	if applied, err := store.SetLegacyFixtureTarget(ctx, profile.ID, 2, renewed, renewed.ResolvedAt); err != nil || !applied {
		t.Fatalf("renew current desired: %t %v", applied, err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, renewed.EnvironmentFingerprint, renewed, renewed.ResolvedAt); err != nil || !applied {
		t.Fatalf("same-image discovery renewal = %t, %v", applied, err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, resolution.EnvironmentFingerprint, resolution, now); err != nil || applied {
		t.Fatalf("older discovery replaced renewed authority = %t, %v", applied, err)
	}
	renewedProfile, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
	if err != nil || renewedProfile.Ready == nil || renewedProfile.Ready.ValidUntil.UnixMilli() != renewed.ValidUntil.UnixMilli() {
		t.Fatalf("ready validity was not renewed: %+v, %v", renewedProfile.Ready, err)
	}
	accepted := session.Record{ID: "profile-session", OwnerID: profile.OwnerID, IdempotencyKey: "profile-session-key", RequestFingerprint: resolution.EnvironmentFingerprint, Status: session.StateProvisioning, SandboxImage: resolution.WorkspaceImage, ProfileID: profile.ID, ProfileRevision: 2, Environment: &resolution, Tools: []session.Tool{{Name: "go", Version: "1.19.13", RequestedVersion: "latest"}}, Capabilities: []string{}, Lifecycle: session.NewLifecycle("profile-session", now), CreatedAt: now, UpdatedAt: now}
	if inserted, outcome, err := store.InsertSessionIntentRecord(ctx, accepted, 2); err != nil || outcome != session.LifecycleApplied || inserted.Environment == nil || inserted.Tools[0].ArtifactKey != "" {
		t.Fatalf("profile session admission created a legacy artifact: %+v, %s, %v", inserted, outcome, err)
	}
	storedSession, err := store.SessionByID(ctx, accepted.ID)
	if err != nil || storedSession.Environment == nil || storedSession.Environment.EnvironmentFingerprint != resolution.EnvironmentFingerprint || storedSession.Tools[0].RequestedVersion != "latest" {
		t.Fatalf("frozen profile session was not durable: %+v, %v", storedSession, err)
	}

	t.Run("workspace_contract_refresh_preserves_profile_and_frozen_session", func(t *testing.T) {
		corrected := renewed
		corrected.ObservedDesiredAt = &renewed.ResolvedAt
		corrected.ObservedDesiredFingerprint = renewed.EnvironmentFingerprint
		corrected.ObservedDesiredValidUntil = renewed.ValidUntil
		corrected.InstallerIdentity = "corrected-installer"
		corrected.WorkspaceImage = ""
		corrected.LocalImage = artifact.LocalImage{}
		corrected.ResolvedAt = renewed.ResolvedAt.Add(time.Second)
		corrected.WorkspaceBuildKey, corrected.EnvironmentFingerprint, _ = corrected.Identity()
		if applied, err := store.SetLegacyFixtureTarget(ctx, profile.ID, 2, corrected, corrected.ResolvedAt); err != nil || !applied {
			t.Fatalf("refresh desired: %t %v", applied, err)
		}
		current, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
		if err != nil || current.Revision != 2 || current.ID != profile.ID || current.Ready.WorkspaceBuildKey != renewed.WorkspaceBuildKey {
			t.Fatalf("contract refresh replaced the stored release: %+v %v", current, err)
		}
		admitted, err := store.EnvironmentProfileForAdmission(ctx, profile.OwnerID, profile.ID)
		if err != nil || admitted.ReadyForCreate(corrected.ResolvedAt) {
			t.Fatalf("older release without a verified artifact remained admissible: %+v %v", admitted, err)
		}
		if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, renewed.EnvironmentFingerprint, renewed, renewed.ResolvedAt); err != nil || applied {
			t.Fatalf("late old publication: %t %v", applied, err)
		}
		corrected.WorkspaceImage = "sha256:" + strings.Repeat("b", 64)
		corrected.LocalImage = localTestImage(corrected.WorkspaceImage)
		if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, corrected.EnvironmentFingerprint, corrected, corrected.ResolvedAt); err != nil || !applied {
			t.Fatalf("corrected publication: %t %v", applied, err)
		}
		current, err = store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID)
		if err != nil || !current.ReadyForCreate(corrected.ResolvedAt) || current.Ready.WorkspaceImage != corrected.WorkspaceImage {
			t.Fatalf("corrected image unavailable on existing profile: %+v %v", current, err)
		}
		kept, err := store.SessionByID(ctx, accepted.ID)
		if err != nil || !reflect.DeepEqual(kept, storedSession) {
			t.Fatalf("refresh changed accepted Sandbox: %+v %v", kept, err)
		}
	})
	input := []byte(`{"config":"W3Rvb2xzXQ==","lock":"bG9jaw=="}`)
	inputHash := sha256.Sum256(input)
	queued := resolution
	queued.WorkspaceImage = ""
	queued.LocalImage = artifact.LocalImage{}
	queued.BuildInputDigest = hex.EncodeToString(inputHash[:])
	queued.WorkspaceBuildKey, queued.EnvironmentFingerprint, err = queued.Identity()
	if err != nil {
		t.Fatal(err)
	}
	artifact := tools.Artifact{Kind: tools.ArtifactWorkspaceEnvironment, BuildKey: queued.WorkspaceBuildKey, Environment: &queued, BuildInput: input, BuildInputDigest: queued.BuildInputDigest, Platform: queued.Platform, BaseImage: queued.BaseImage, Priority: 60, Status: tools.ArtifactQueued}
	storedArtifact, inserted, err := store.EnsureArtifact(ctx, artifact, 2)
	if err != nil || !inserted || storedArtifact.Kind != tools.ArtifactWorkspaceEnvironment || storedArtifact.Tool != "" {
		t.Fatalf("workspace artifact admission = %+v, %t, %v", storedArtifact, inserted, err)
	}
	changed := profile.Definition
	changed.Tools = append([]environment.ToolChoice(nil), changed.Tools...)
	changed.Tools[0].Selector = environment.Selector{Kind: environment.SelectExact, Version: "0.157.1"}
	updated, err = store.UpdateEnvironmentProfileCAS(ctx, profile.OwnerID, profile.ID, 2, "Renamed", changed, now.Add(2*time.Second))
	if err != nil || updated.Status != "preparing" || updated.PendingDefinition == nil || updated.Ready == nil || updated.Desired != nil {
		t.Fatalf("definition edit = %+v, %v", updated, err)
	}
	if !slices.Equal(updated.Definition.ComponentOrder, profile.Definition.ComponentOrder) {
		t.Fatalf("component order lost after definition edit: %v", updated.Definition.ComponentOrder)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 2, resolution.EnvironmentFingerprint, resolution, now); err != nil || applied {
		t.Fatalf("late ready publication = %t, %v", applied, err)
	}
	for _, attempt := range []struct {
		name, owner, id string
		revision        int64
	}{
		{name: "another owner", owner: "owner-b", id: profile.ID, revision: 3},
		{name: "unreviewed revision", owner: profile.OwnerID, id: profile.ID, revision: 2},
		{name: "Default", owner: profile.OwnerID, id: environment.DefaultProfileID, revision: 1},
	} {
		t.Run("archive rejects "+attempt.name, func(t *testing.T) {
			if err := store.ArchiveEnvironmentProfileCAS(ctx, attempt.owner, attempt.id, attempt.revision, now); !errors.Is(err, environment.ErrProfileConflict) {
				t.Fatalf("unauthorized/unreviewed archive = %v", err)
			}
		})
	}
	if err := store.ArchiveEnvironmentProfileCAS(ctx, profile.OwnerID, profile.ID, 3, now); err != nil {
		t.Fatal(err)
	}
	if applied, err := store.PublishLegacyFixture(ctx, profile.ID, 3, resolution.EnvironmentFingerprint, resolution, now.Add(3*time.Second)); err != nil || applied {
		t.Fatalf("archived profile accepted late worker publication = %t, %v", applied, err)
	}
	preserved, err := store.SessionByID(ctx, accepted.ID)
	if err != nil || !reflect.DeepEqual(preserved, storedSession) {
		t.Fatalf("archiving changed the accepted sandbox's frozen binding: %+v, %v", preserved, err)
	}
	if keptArtifact, err := store.Artifact(ctx, storedArtifact.BuildKey); err != nil || keptArtifact.BuildKey != storedArtifact.BuildKey || keptArtifact.Status != storedArtifact.Status || keptArtifact.BuildInputDigest != storedArtifact.BuildInputDigest {
		t.Fatalf("archiving removed a shared artifact: %+v, %v", keptArtifact, err)
	}
	if _, err := store.EnvironmentProfile(ctx, profile.OwnerID, profile.ID); !errors.Is(err, environment.ErrProfileNotFound) {
		t.Fatalf("archived profile read = %v", err)
	}
	if err := store.CreateEnvironmentProfile(ctx, duplicate); err != nil {
		t.Fatalf("reuse archived name: %v", err)
	}
	failedObservation, err := store.EnvironmentProfile(ctx, duplicate.OwnerID, duplicate.ID)
	if err != nil {
		t.Fatal(err)
	}
	if applied, err := store.failLegacyFixtureResolution(ctx, failedObservation, "unavailable version", now); err != nil || !applied {
		t.Fatalf("mark failed profile: applied=%t err=%v", applied, err)
	}
	projected, err := store.ProjectEnvironmentProfiles(ctx, []environment.Profile{func() environment.Profile {
		p, _ := store.EnvironmentProfile(ctx, duplicate.OwnerID, duplicate.ID)
		return p
	}()}, tools.ServiceConfig{}, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestEnvironmentRetryCAS(ctx, duplicate.OwnerID, duplicate.ID, 1, projected[0].Preparation.Identity, tools.ServiceConfig{}, now.Add(time.Minute)); err != nil {
		t.Fatalf("retry profile: %v", err)
	}
	pending, err := store.ListDesiredEnvironmentProfiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seenRetry := false
	for _, candidate := range pending {
		if candidate.ID == duplicate.ID {
			seenRetry = candidate.RetryRequested && candidate.RetrySequence == 1
		}
	}
	if !seenRetry {
		t.Fatal("worker projection lost explicit retry intent")
	}

	t.Run("failure_correlation_uses_current_active_desired", func(t *testing.T) {
		wanted := map[string]string{"log-first": "own-fingerprint-1", "log-second": "own-fingerprint-2"}
		var records []any
		for i, id := range []string{"log-first", "log-second", "log-moved", "log-archived"} {
			desired := resolution
			desired.WorkspaceBuildKey = "shared-log-build"
			desired.EnvironmentFingerprint = wanted[id]
			if id == "log-moved" {
				desired.WorkspaceBuildKey = "other-build"
			}
			records = append(records, environment.Profile{
				ID: id, OwnerID: "log-owner", Name: id, Revision: int64(i + 1), Definition: environment.DefaultDefinition(),
				Active: id != "log-archived", Status: "preparing", CreatedAt: now, UpdatedAt: now,
				Desired: &desired, Ready: &environment.Resolution{WorkspaceBuildKey: "shared-log-build"},
			})
		}
		if _, err := store.profileCollection().InsertMany(ctx, records); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		err := store.VisitActiveEnvironmentProfilesByWorkspaceBuild(ctx, "shared-log-build", func(p environment.Profile) {
			if p.Name != "" || p.Revision == 0 || p.Desired == nil || p.Ready != nil {
				t.Fatalf("unexpected projection: %+v", p)
			}
			got[p.ID] = p.Desired.EnvironmentFingerprint
		})
		if err != nil || !reflect.DeepEqual(got, wanted) {
			t.Fatalf("linked profiles = %v, %v", got, err)
		}
	})
}
