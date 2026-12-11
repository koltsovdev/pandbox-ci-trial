//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"

	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/tools"
	"github.com/pquerna/otp/totp"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestSandboxDisplayIdentityAdmission(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()

	var wait sync.WaitGroup
	errorsByRequest := make([]error, 40)
	records := make([]session.Record, 40)
	for index := range 40 {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			id := fmt.Sprintf("concurrent-%02d", index)
			record := session.Record{ID: id, OwnerID: "concurrent-owner", Capabilities: []string{}, IdempotencyKey: id, RequestFingerprint: strings.Repeat("b", 64), Status: session.StateProvisioning, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
			stored, outcome, insertErr := store.InsertSessionIntentRecord(ctx, record, 0)
			if insertErr == nil && outcome != session.LifecycleApplied {
				insertErr = fmt.Errorf("outcome %s", outcome)
			}
			records[index], errorsByRequest[index] = stored, insertErr
		}(index)
	}
	wait.Wait()
	accepted, limited := 0, 0
	names, colors, slots := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for index, insertErr := range errorsByRequest {
		if insertErr != nil {
			var limit *session.SandboxLimitError
			if !errors.As(insertErr, &limit) {
				t.Fatalf("create %d: %v", index, insertErr)
			}
			limited++
			continue
		}
		accepted++
		record := records[index]
		if record.DisplayIdentity == nil || record.NamespaceSlot == nil || names[record.DisplayIdentity.Name] || colors[record.DisplayIdentity.ColorKey] || slots[*record.NamespaceSlot] {
			t.Fatalf("duplicate or missing identity: %+v", record)
		}
		names[record.DisplayIdentity.Name], colors[record.DisplayIdentity.ColorKey], slots[*record.NamespaceSlot] = true, true, true
	}
	if accepted != session.SandboxLimit || limited != 8 {
		t.Fatalf("accepted=%d limited=%d", accepted, limited)
	}
	otherID := "independent-owner"
	other, outcome, err := store.InsertSessionIntentRecord(ctx, session.Record{ID: otherID, OwnerID: "other-owner", Capabilities: []string{}, IdempotencyKey: otherID, RequestFingerprint: strings.Repeat("e", 64), Status: session.StateProvisioning, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle(otherID, now), CreatedAt: now, UpdatedAt: now}, 0)
	if err != nil || outcome != session.LifecycleApplied || other.DisplayIdentity == nil || other.NamespaceSlot == nil || *other.NamespaceSlot != 0 {
		t.Fatalf("independent owner assignment = %+v, %s, %v", other, outcome, err)
	}
	var acceptedRecord session.Record
	for _, record := range records {
		if record.ID != "" {
			acceptedRecord = record
			break
		}
	}
	if acceptedRecord.ID == "" {
		t.Fatal("no accepted record available for idempotency check")
	}
	retryInput := acceptedRecord
	retryInput.DisplayIdentity, retryInput.NamespaceSlot = nil, nil
	retried, outcome, err := store.InsertSessionIntentRecord(ctx, retryInput, 0)
	if err != nil || outcome != session.LifecycleConflict || retried.ID != acceptedRecord.ID {
		t.Fatalf("full-capacity idempotent retry = %+v, %s, %v", retried, outcome, err)
	}

	deleted := session.StateDeleted
	lifecycle := acceptedRecord.Lifecycle
	lifecycle.NextAttemptAt = nil
	clean := false
	reachable := false
	result, outcome, err := store.CommitSessionLifecycle(ctx, acceptedRecord.ID, lifecycle.Revision, lifecycle.OwnerGeneration, lifecycle.Provision.OperationID, session.LifecyclePatch{
		Status: &deleted, CleanupPending: &clean, RuntimeReachable: &reachable,
		ReleaseNamespace: true, Lifecycle: lifecycle,
	}, time.Now().UTC())
	if err != nil || outcome != session.LifecycleApplied || result.NamespaceSlot != nil || result.DisplayIdentity == nil {
		t.Fatalf("confirmed deletion did not atomically release slot: %+v, %s, %v", result, outcome, err)
	}
	replacementID := "replacement-after-delete"
	replacement, outcome, err := store.InsertSessionIntentRecord(ctx, session.Record{ID: replacementID, OwnerID: "concurrent-owner", Capabilities: []string{}, IdempotencyKey: replacementID, RequestFingerprint: strings.Repeat("c", 64), Status: session.StateProvisioning, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle(replacementID, now), CreatedAt: now, UpdatedAt: now}, 0)
	if err != nil || outcome != session.LifecycleApplied || replacement.NamespaceSlot == nil {
		t.Fatalf("replacement after confirmed delete = %+v, %s, %v", replacement, outcome, err)
	}
}

func TestSandboxPIDHistoryIsBucketedAndScoped(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	base := time.Date(2026, 9, 15, 12, 0, 1, 0, time.UTC)
	limit := int64(512)
	sample := observability.PIDSample{
		InstallationID: "installation", SandboxID: "sandbox", ContainerID: "container",
		RuntimeIncarnation: "runtime-a", ObservedBucket: base.Truncate(observability.PIDSampleInterval),
		ObservedAt: base, PIDsCurrent: 10, PIDsMax: &limit, ExpiresAt: base.Add(observability.PIDHistoryWindow),
	}
	if err := store.UpsertSandboxPIDSample(ctx, sample); err != nil {
		t.Fatal(err)
	}
	duplicate := sample
	duplicate.ObservedAt = base.Add(time.Second)
	duplicate.PIDsCurrent = 99
	if err := store.UpsertSandboxPIDSample(ctx, duplicate); err != nil {
		t.Fatal(err)
	}
	otherIncarnation := sample
	otherIncarnation.RuntimeIncarnation = "runtime-b"
	otherIncarnation.ObservedAt = base.Add(2 * time.Second)
	otherIncarnation.PIDsCurrent = 11
	if err := store.UpsertSandboxPIDSample(ctx, otherIncarnation); err != nil {
		t.Fatal(err)
	}
	otherSandbox := sample
	otherSandbox.SandboxID = "other"
	if err := store.UpsertSandboxPIDSample(ctx, otherSandbox); err != nil {
		t.Fatal(err)
	}
	samples, err := store.ListSandboxPIDSamples(ctx, "sandbox", base.Add(-time.Second), observability.PIDHistoryMaxItems)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || samples[0].PIDsCurrent != 10 || samples[1].PIDsCurrent != 11 {
		t.Fatalf("bucketed samples = %+v, want original sample and new incarnation", samples)
	}
	latest, found, err := store.LatestSandboxPIDSample(ctx, "sandbox")
	if err != nil || !found || latest.RuntimeIncarnation != "runtime-b" {
		t.Fatalf("latest sample = (%+v, %v, %v)", latest, found, err)
	}
}

func TestAuthFactorsAreSingleUseAcrossConcurrentBackends(t *testing.T) {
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
	cipher, err := cryptoutil.NewAEAD(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	serviceA, _ := auth.NewServiceWithCipher(store, cipher)
	serviceB, _ := auth.NewServiceWithCipher(store, cipher)
	bootstrap, err := serviceA.Bootstrap(ctx, "concurrent-owner")
	if err != nil {
		t.Fatal(err)
	}

	var setupResults [2]auth.LoginResult
	var setupErrors [2]error
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i, service := range []*auth.Service{serviceA, serviceB} {
		wait.Add(1)
		go func(index int, candidate *auth.Service) {
			defer wait.Done()
			<-start
			setupResults[index], setupErrors[index] = candidate.Login(ctx, bootstrap.Username, bootstrap.TemporaryPassword)
		}(i, service)
	}
	close(start)
	wait.Wait()
	winner := exactlyOneAuthSuccess(t, setupErrors)
	login, err := serviceA.SetInitialPassword(ctx, setupResults[winner].GrantToken, "correct horse battery staple", "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "/", nil)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: login.Token})
	principal, err := serviceA.AuthenticatePrincipal(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	setup, err := serviceA.BeginMFASetup(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	code, _ := totp.GenerateCode(setup.ManualKey, time.Now())
	activation, err := serviceA.ConfirmMFASetup(ctx, principal, code)
	if err != nil {
		t.Fatal(err)
	}

	challenge, err := serviceA.Login(ctx, bootstrap.Username, "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	code, _ = totp.GenerateCode(setup.ManualKey, time.Now().Add(30*time.Second))
	factorErrors := concurrentFactor(t, ctx, serviceA, serviceB, challenge.GrantToken, code)
	exactlyOneAuthSuccess(t, factorErrors)

	challenge, err = serviceA.Login(ctx, bootstrap.Username, "correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	recoveryErrors := concurrentFactor(t, ctx, serviceA, serviceB, challenge.GrantToken, activation.RecoveryCodes[0])
	exactlyOneAuthSuccess(t, recoveryErrors)
}

func concurrentFactor(t *testing.T, ctx context.Context, a, b *auth.Service, grant, factor string) [2]error {
	t.Helper()
	var results [2]error
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i, service := range []*auth.Service{a, b} {
		wait.Add(1)
		go func(index int, candidate *auth.Service) {
			defer wait.Done()
			<-start
			_, results[index] = candidate.CompleteLoginMFA(ctx, grant, factor)
		}(i, service)
	}
	close(start)
	wait.Wait()
	return results
}

func exactlyOneAuthSuccess(t *testing.T, values [2]error) int {
	t.Helper()
	winner, successes := -1, 0
	for i, err := range values {
		if err == nil {
			winner, successes = i, successes+1
		}
	}
	if successes != 1 {
		t.Fatalf("auth race successes=%d errors=%v", successes, values)
	}
	return winner
}

func TestArtifactQueueAdmissionIsAtomicAcrossConcurrentRequests(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		_ = store.Close(closeCtx)
	})
	if _, err := store.InstallationID(ctx); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	errorsByRequest := make([]error, 2)
	var wait sync.WaitGroup
	for index := range errorsByRequest {
		index := index
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			key := strings.Repeat(string(rune('a'+index)), 64)
			_, _, errorsByRequest[index] = store.EnsureArtifact(ctx, tools.Artifact{BuildKey: key, Tool: "codex", Version: fmt.Sprintf("0.15%d.0", index), SourceIdentity: "source-" + key, SourceURL: "https://example.invalid/" + key + ".tgz", Integrity: "sha512-" + key, Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("c", 64), RecipeRevision: "r1", Priority: 100, Status: tools.ArtifactQueued}, 1)
		}()
	}
	close(start)
	wait.Wait()
	successes, capacity := 0, 0
	for _, err := range errorsByRequest {
		if err == nil {
			successes++
		} else if errors.Is(err, tools.ErrPreparationCapacity) {
			capacity++
		} else {
			t.Fatalf("unexpected admission error: %v", err)
		}
	}
	if successes != 1 || capacity != 1 {
		t.Fatalf("admission results: successes=%d capacity=%d errors=%v", successes, capacity, errorsByRequest)
	}
}

func TestArtifactRecoveryKeepsFrozenInputAndFencesStalePublication(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	artifact := tools.Artifact{BuildKey: strings.Repeat("a", 64), Tool: "codex", Version: "0.153.1", SourceIdentity: "npm:0.153.1", SourceURL: "https://example.invalid/codex.tgz", Integrity: "sha512-source", Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Priority: 100, Status: tools.ArtifactQueued}
	if _, _, err := store.EnsureArtifact(ctx, artifact, 1); err != nil {
		t.Fatal(err)
	}
	input, inputDigest := []byte(`{"frozen":true}`), strings.Repeat("c", 64)
	freezeLegacyImageFixture(t, ctx, store, artifact.BuildKey, input, inputDigest)
	first, ok, err := store.claimLegacyImageFixture(ctx, "worker-a", time.Minute)
	if err != nil || !ok {
		t.Fatalf("first claim = %+v, %t, %v", first, ok, err)
	}
	// worker-a stops renewing: its lease runs out, whatever the runner's speed.
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": first.BuildKey}, bson.M{"$set": bson.M{"lease_expires_at": time.Unix(0, 0).UTC()}}); err != nil {
		t.Fatal(err)
	}
	second, ok, err := store.claimLegacyImageFixture(ctx, "worker-b", time.Minute)
	if err != nil || !ok || second.Generation <= first.Generation || string(second.BuildInput) != string(input) || second.BuildInputDigest != inputDigest {
		t.Fatalf("recovery claim lost immutable input or generation fence: first=%+v second=%+v ok=%t err=%v", first, second, ok, err)
	}
	image := "sha256:" + strings.Repeat("d", 64)
	verified := tools.CapabilityResult{Status: tools.CapabilityVerified}
	proofBytes, err := json.Marshal(tools.ArtifactEvidence{
		SchemaVersion: tools.CapabilityEvidenceVersion, LocalImage: localTestImage(image), Image: image,
		BuildKey: second.BuildKey, Platform: second.Platform, BaseImage: second.BaseImage, RecipeRevision: second.RecipeRevision,
		SourceIdentity: second.SourceIdentity, SourceIntegrity: second.Integrity, BuildInputDigest: second.BuildInputDigest,
		Tool: second.Tool, Version: second.Version, ProbeProfile: tools.CodexProbeProfileV3,
		Codex: &tools.CodexCapabilityReport{ManagedExec: verified, PlainTUI: verified, AppServer: verified, AuthOwner: tools.CapabilityResult{Status: tools.CapabilityUnsupported, ReasonCode: "owner_contract_mismatch"}, Observer: tools.CapabilityResult{Status: tools.CapabilityProbeError, ReasonCode: "observer_probe_unavailable"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	proof := string(proofBytes)
	if committed, err := store.CompleteArtifact(ctx, first.BuildKey, "worker-a", first.Generation, image, proof); err != nil || committed {
		t.Fatalf("stale worker publication = %t, %v", committed, err)
	}
	mismatchedProof := strings.Replace(proof, `"version":"0.153.1"`, `"version":"0.999.0"`, 1)
	if committed, err := store.CompleteArtifact(ctx, second.BuildKey, "worker-b", second.Generation, image, mismatchedProof); err != nil || committed {
		t.Fatalf("mismatched capability publication = %t, %v", committed, err)
	}
	if committed, err := store.CompleteArtifact(ctx, second.BuildKey, "worker-b", second.Generation, image, proof); err != nil || !committed {
		t.Fatalf("recovered worker publication = %t, %v", committed, err)
	}
	ready, err := store.Artifact(ctx, artifact.BuildKey)
	if err != nil || ready.Status != tools.ArtifactReady || ready.Image != image || ready.BuildInputDigest != inputDigest || ready.ProbeProfile != tools.CodexProbeProfileV3 || ready.CodexCapabilities == nil || ready.CodexCapabilities.PlainTUI.Status != tools.CapabilityVerified || ready.CodexCapabilities.AuthOwner.Status != tools.CapabilityUnsupported || ready.CodexCapabilities.Observer.Status != tools.CapabilityProbeError {
		t.Fatalf("recovered artifact = %+v, %v", ready, err)
	}
}

func TestArtifactFailureBudgetAndLegacyRetryRefusalPreserveGeneration(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	artifact := tools.Artifact{BuildKey: strings.Repeat("9", 64), Tool: "codex", Version: "9.9.9", SourceIdentity: "npm:9.9.9", SourceURL: "https://example.invalid/codex.tgz", Integrity: "sha512-nine", Platform: "linux/amd64", BaseImage: "sha256:" + strings.Repeat("b", 64), RecipeRevision: tools.CurrentRecipeRevision, Priority: 10, Status: tools.ArtifactQueued}
	if _, _, err := store.EnsureArtifact(ctx, artifact, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": artifact.BuildKey}, bson.M{"$set": bson.M{"generation": int64(9)}}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.claimLegacyImageFixture(ctx, "worker", time.Minute)
	if err != nil || !ok || claimed.Generation != 10 {
		t.Fatalf("claim=%+v ok=%t err=%v", claimed, ok, err)
	}
	infra := tools.Failure{Class: tools.FailureInfrastructure, Code: "docker_unavailable", Stage: "materializing", Message: "Docker unavailable"}
	if applied, err := store.RecordArtifactFailure(ctx, artifact.BuildKey, "worker", claimed.Generation, infra); err != nil || !applied {
		t.Fatalf("infrastructure failure=%t %v", applied, err)
	}
	queued, _ := store.Artifact(ctx, artifact.BuildKey)
	if queued.Status != tools.ArtifactQueued || queued.BuildFailureCount != 0 || queued.InfrastructureRetries != 1 {
		t.Fatalf("infrastructure failure consumed build budget: %+v", queued)
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": artifact.BuildKey}, bson.M{"$set": bson.M{"next_attempt_at": time.Unix(0, 0)}}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err = store.claimLegacyImageFixture(ctx, "worker", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	permanent := tools.Failure{Class: tools.FailureIntegrity, Code: "checksum_mismatch", Stage: "verify", Message: "source integrity mismatch"}
	if applied, err := store.RecordArtifactFailure(ctx, artifact.BuildKey, "worker", claimed.Generation, permanent); err != nil || !applied {
		t.Fatalf("permanent failure=%t %v", applied, err)
	}
	if _, err := store.RetryArtifact(ctx, artifact.BuildKey, claimed.Generation, "retry-1", 2); !errors.Is(err, tools.ErrLegacyImageRetry) {
		t.Fatalf("legacy retry before cleanup=%v", err)
	}
	if applied, err := store.CompleteArtifactCleanup(ctx, artifact.BuildKey, claimed.Generation); err != nil || !applied {
		t.Fatalf("cleanup=%t %v", applied, err)
	}
	artifacts := store.database.Collection(ToolArtifactsCollection)
	query := bson.M{"_id": artifact.BuildKey}
	if _, err := artifacts.UpdateByID(ctx, artifact.BuildKey, bson.M{"$set": bson.M{"updated_at": time.Now().Add(-2 * tools.ArtifactRetryCooldown)}}); err != nil {
		t.Fatal(err)
	}
	if _, acquired, err := store.AcquirePreparationSlot(ctx, "unit-worker", time.Minute); err != nil || !acquired {
		t.Fatalf("reserve unrelated work: acquired=%t err=%v", acquired, err)
	}
	pool := store.database.Collection(ToolWorkerStateCollection)
	poolQuery := bson.M{"_id": tools.WorkerStateID}
	read := func(collection *mongo.Collection, filter bson.M) bson.Raw {
		t.Helper()
		row, err := collection.FindOne(ctx, filter).Raw()
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	before, poolBefore := read(artifacts, query), read(pool, poolQuery)
	if _, err := store.RetryArtifact(ctx, artifact.BuildKey, claimed.Generation, "retry-1", 2); !errors.Is(err, tools.ErrLegacyImageRetry) {
		t.Fatalf("ordinary failed legacy image was not refused after cleanup and cooldown: %v", err)
	}
	if !bytes.Equal(before, read(artifacts, query)) || !bytes.Equal(poolBefore, read(pool, poolQuery)) {
		t.Fatal("refused Retry changed the legacy artifact, its admission or the preparation slot")
	}
	queuedFixture := toolWorkerCrashArtifact("fresh-legacy-claim-refusal")
	if _, inserted, err := store.EnsureArtifact(ctx, queuedFixture, 2); err != nil || !inserted {
		t.Fatalf("seed fresh predecessor work: inserted=%t err=%v", inserted, err)
	}
	queuedQuery := bson.M{"_id": queuedFixture.BuildKey}
	queuedBefore := read(artifacts, queuedQuery)
	if _, started, err := store.ClaimArtifact(ctx, "legacy-worker", time.Minute); err != nil || started {
		t.Fatalf("fresh legacy claim ran without an exact recovery reservation: %t %v", started, err)
	}
	if !bytes.Equal(queuedBefore, read(artifacts, queuedQuery)) {
		t.Fatal("the candidate changed fresh predecessor work during discovery")
	}
	receipt := tools.RetryReceipt{OperationID: "previous-retry", ExpectedGeneration: claimed.Generation, AppliedGeneration: claimed.Generation, CreatedAt: time.Now().UTC()}
	if _, err := artifacts.UpdateByID(ctx, artifact.BuildKey, bson.M{"$set": bson.M{"retry_receipt": receipt}}); err != nil {
		t.Fatal(err)
	}
	before = read(artifacts, query)
	again, err := store.RetryArtifact(ctx, artifact.BuildKey, claimed.Generation, receipt.OperationID, 2)
	if err != nil || again.RetryReceipt == nil || again.RetryReceipt.OperationID != receipt.OperationID || again.Generation != claimed.Generation {
		t.Fatalf("historical Retry receipt was not replayed: %+v %v", again, err)
	}
	if _, err := store.RetryArtifact(ctx, artifact.BuildKey, claimed.Generation-1, receipt.OperationID, 2); !errors.Is(err, tools.ErrRetryConflict) {
		t.Fatalf("receipt accepted a different generation: %v", err)
	}
	if !bytes.Equal(before, read(artifacts, query)) || !bytes.Equal(poolBefore, read(pool, poolQuery)) {
		t.Fatal("receipt reads changed the artifact or the preparation slot")
	}
	lateImage := "sha256:" + strings.Repeat("1", 64)
	lateEvidence, err := json.Marshal(tools.ArtifactEvidence{
		SchemaVersion: tools.CapabilityEvidenceVersion, LocalImage: localTestImage(lateImage), Image: lateImage,
		BuildKey: artifact.BuildKey, Platform: artifact.Platform, BaseImage: artifact.BaseImage, RecipeRevision: artifact.RecipeRevision,
		SourceIdentity: artifact.SourceIdentity, SourceIntegrity: artifact.Integrity, Tool: artifact.Tool, Version: artifact.Version,
		ProbeProfile: tools.CodexProbeProfileV3, Codex: &tools.CodexCapabilityReport{
			ManagedExec: tools.CapabilityResult{Status: tools.CapabilityVerified}, PlainTUI: tools.CapabilityResult{Status: tools.CapabilityVerified},
			AppServer: tools.CapabilityResult{Status: tools.CapabilityVerified}, AuthOwner: tools.CapabilityResult{Status: tools.CapabilityVerified},
			Observer: tools.CapabilityResult{Status: tools.CapabilityVerified},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if committed, err := store.CompleteArtifact(ctx, artifact.BuildKey, "worker", claimed.Generation, lateImage, string(lateEvidence)); err != nil || committed {
		t.Fatalf("late completion=%t %v", committed, err)
	}
}

const integrationDatabasePrefix = "pandbox_integration_test_"

type actualIndex struct {
	Name               string `bson:"name"`
	Key                bson.D `bson:"key"`
	Unique             bool   `bson:"unique,omitempty"`
	Sparse             bool   `bson:"sparse,omitempty"`
	ExpireAfterSeconds *int32 `bson:"expireAfterSeconds,omitempty"`
}

type expectedIndex struct {
	name   string
	keys   []string
	values []int32
	unique bool
	ttl    bool
	sparse bool
}

func TestStoreCreatesSchemaAndPersistsAcrossReconnect(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })

	precreateCollectionsWithoutValidators(t, ctx, uri, databaseName)

	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	currentStore := store
	t.Cleanup(func() {
		if currentStore == nil {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_ = currentStore.Close(cleanupCtx)
	})
	database := store.database
	installationID, err := store.InstallationID(ctx)
	if err != nil || len(installationID) != 32 {
		t.Fatalf("installation ID = %q, %v", installationID, err)
	}
	quota, err := store.LoadOutputPolicy(ctx, auth.OwnerID, installation.DefaultExecutionOutputStorageLimit)
	if err != nil || quota.Requested != 1<<30 {
		t.Fatalf("default output quota: %+v %v", quota, err)
	}
	quota.Revision++
	quota.LedgerRevision++
	quota.Requested = 2 << 30
	quota.Effective = 2 << 30
	quota.Grants["retained-sandbox"] = installation.OutputGrant{Sandbox: appRuntime.Sandbox{SessionID: "retained-sandbox", ContainerID: "immutable-container"}, Pending: &installation.OutputAllocation{ID: "unacknowledged-allocation", Sequence: quota.LedgerRevision, Bytes: installation.OutputAllocationUnit}}
	if err = store.SaveOutputPolicy(ctx, quota, quota.LedgerRevision-1); err != nil {
		t.Fatal(err)
	}
	if err = store.SaveOutputPolicy(ctx, quota, quota.LedgerRevision-1); !errors.Is(err, installation.ErrOutputPolicyConflict) {
		t.Fatalf("stale output policy accepted: %v", err)
	}
	firstGrant, acquired, err := store.AcquireManagerLock(ctx, "11111111111111111111111111111111", time.Minute)
	if err != nil || !acquired || firstGrant.Generation == 0 || firstGrant.Revision != 1 || firstGrant.ValidFor <= 0 {
		t.Fatalf("first manager lock acquire = %t, %v", acquired, err)
	}
	if _, acquired, err := store.AcquireManagerLock(ctx, "22222222222222222222222222222222", time.Minute); err != nil || acquired {
		t.Fatalf("second manager lock acquire = %t, %v, want rejected", acquired, err)
	}
	if _, err := database.Collection(ManagerLocksCollection).UpdateOne(ctx, bson.M{"_id": "manager"}, bson.M{"$set": bson.M{"expires_at": time.Unix(0, 0).UTC()}}); err != nil {
		t.Fatalf("expire manager lock: %v", err)
	}
	if _, acquired, err := store.RenewManagerLock(ctx, "11111111111111111111111111111111", time.Minute); err != nil || acquired {
		t.Fatalf("expired manager lock renewal = %t, %v, want rejected", acquired, err)
	}
	secondGrant, acquired, err := store.AcquireManagerLock(ctx, "22222222222222222222222222222222", time.Minute)
	if err != nil || !acquired || secondGrant.Generation <= firstGrant.Generation || secondGrant.Revision != 1 {
		t.Fatalf("expired manager lock takeover = %t, %v", acquired, err)
	}
	if err := store.ReleaseManagerLock(ctx, "22222222222222222222222222222222"); err != nil {
		t.Fatalf("release manager lock: %v", err)
	}
	if _, acquired, err := store.AcquireManagerLock(ctx, "33333333333333333333333333333333", time.Minute); err != nil || !acquired {
		t.Fatalf("manager lock acquire after release = %t, %v", acquired, err)
	}
	var storedOwner struct {
		SessionVersion int64 `bson:"session_version"`
	}
	if err := database.Collection(OwnersCollection).FindOne(ctx, bson.M{"_id": "owner"}).Decode(&storedOwner); err != nil || storedOwner.SessionVersion != 1 {
		t.Fatalf("current owner record = %+v, %v", storedOwner, err)
	}
	var storedSession struct {
		SessionVersion int64 `bson:"session_version"`
	}
	if err := database.Collection(WebSessionsCollection).FindOne(ctx, bson.M{"_id": "browser-session"}).Decode(&storedSession); err != nil || storedSession.SessionVersion != 1 {
		t.Fatalf("current browser session record = %+v, %v", storedSession, err)
	}
	assertIndexContract(t, ctx, database)

	credential := credentials.Record{ID: "codex:default", OwnerID: "owner", Kind: "codex", Name: "default", Ciphertext: []byte{1, 2, 3}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := store.UpsertCredential(ctx, credential); err != nil {
		t.Fatalf("upsert credential revision: %v", err)
	}
	if deleted, err := store.DeleteCredentialVersion(ctx, credential.OwnerID, credential.ID, []byte{9}); err != nil || deleted {
		t.Fatalf("delete mismatched credential revision = %t, %v", deleted, err)
	}
	if deleted, err := store.DeleteCredentialVersion(ctx, credential.OwnerID, credential.ID, credential.Ciphertext); err != nil || !deleted {
		t.Fatalf("delete current credential revision = %t, %v", deleted, err)
	}
	lifecycle := credentials.Record{ID: "codex:connection", OwnerID: "owner", Kind: "codex", Name: "connection", Ciphertext: []byte{4, 5, 6}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if inserted, err := store.InsertCredential(ctx, lifecycle); err != nil || !inserted {
		t.Fatalf("insert lifecycle credential = %t, %v", inserted, err)
	}
	if inserted, err := store.InsertCredential(ctx, lifecycle); err != nil || inserted {
		t.Fatalf("duplicate lifecycle insert = %t, %v", inserted, err)
	}
	replacement := lifecycle
	replacement.Ciphertext = []byte{7, 8, 9}
	replacement.UpdatedAt = replacement.UpdatedAt.Add(time.Second)
	if replaced, err := store.ReplaceCredentialVersion(ctx, replacement, []byte{0}); err != nil || replaced {
		t.Fatalf("stale lifecycle CAS = %t, %v", replaced, err)
	}
	if replaced, err := store.ReplaceCredentialVersion(ctx, replacement, lifecycle.Ciphertext); err != nil || !replaced {
		t.Fatalf("current lifecycle CAS = %t, %v", replaced, err)
	}

	sessions := database.Collection(SessionsCollection)
	invalidStatus := validSessionDocument("invalid-status", "invalid-status")
	invalidStatus["status"] = "closing"
	if _, err := sessions.InsertOne(ctx, invalidStatus); err == nil {
		t.Fatal("insert session with non-canonical status succeeded, want validation error")
	}
	for _, id := range []string{"missing-idempotency-1", "missing-idempotency-2"} {
		document := validSessionDocument(id, id)
		delete(document, "idempotency_key")
		if _, err := sessions.InsertOne(ctx, document); err == nil {
			t.Errorf("insert session %q without idempotency_key succeeded, want validation error", id)
		}
	}
	valid := validSessionDocument("valid", "create-valid")
	valid["status"] = "checking_close"
	if _, err := sessions.InsertOne(ctx, valid); err != nil {
		t.Fatalf("insert session with canonical fields: %v", err)
	}
	emptySandbox := validSessionDocument("empty", "create-empty")
	delete(emptySandbox, "repository_id")
	emptySandbox["capabilities"] = bson.A{}
	if _, err := sessions.InsertOne(ctx, emptySandbox); err != nil {
		t.Fatalf("insert empty sandbox without repository: %v", err)
	}

	intentNow := time.Now().UTC()
	intentRecord := session.Record{ID: "lifecycle-intent", OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: "lifecycle-intent-key", RequestFingerprint: strings.Repeat("a", 64), Status: session.StateProvisioning, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("lifecycle-intent", intentNow), CreatedAt: intentNow, UpdatedAt: intentNow}
	if outcome, insertErr := store.InsertSessionIntent(ctx, intentRecord, 0); insertErr != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert lifecycle intent = %s, %v", outcome, insertErr)
	}
	if outcome, insertErr := store.InsertSessionIntent(ctx, intentRecord, 0); insertErr != nil || outcome != session.LifecycleConflict {
		t.Fatalf("duplicate lifecycle intent = %s, %v", outcome, insertErr)
	}
	claimed, outcome, claimErr := store.ClaimSessionLifecycle(ctx, intentRecord.ID, 1, 7, intentNow)
	if claimErr != nil || outcome != session.LifecycleApplied || claimed.Lifecycle.OwnerGeneration != 7 || claimed.Lifecycle.Revision != 2 {
		t.Fatalf("claim lifecycle = %+v, %s, %v", claimed.Lifecycle, outcome, claimErr)
	}
	resolved := claimed.Lifecycle.Clone()
	resolved.Provision.Step = session.StepEnsureWorkspace
	resolved.Provision.Spec = session.FrozenProvisionSpec{
		Version:         1,
		BaseImage:       "sha256:base",
		Tools:           []session.Tool{},
		SecurityProfile: "pandbox-runtime-v1:default-sandbox",
		Fingerprint:     strings.Repeat("b", 64),
	}
	emptyTools := []session.Tool{}
	resolvedRecord, outcome, commitErr := store.CommitSessionLifecycle(ctx, claimed.ID, claimed.Lifecycle.Revision, 7, resolved.Provision.OperationID, session.LifecyclePatch{
		SandboxImage: &resolved.Provision.Spec.BaseImage,
		Tools:        &emptyTools,
		Lifecycle:    resolved,
	}, intentNow)
	if commitErr != nil || outcome != session.LifecycleApplied || resolvedRecord.Lifecycle.Provision.Step != session.StepEnsureWorkspace || resolvedRecord.Tools == nil {
		t.Fatalf("persist tool-less resolved specification = %+v, %s, %v", resolvedRecord, outcome, commitErr)
	}
	profileLifecycle := resolvedRecord.Lifecycle.Clone()
	profileLifecycle.Provision.Step = session.StepMaterializeWorkspace
	profile := appRuntime.ProcessProfile{
		Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("c", 64), User: "sandbox",
		UID: 1000, GID: 1000, Groups: []uint32{}, Home: "/home/sandbox", Shell: "/bin/bash",
		Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8",
	}
	profileRecord, outcome, commitErr := store.CommitSessionLifecycle(ctx, resolvedRecord.ID, resolvedRecord.Lifecycle.Revision, 7, profileLifecycle.Provision.OperationID, session.LifecyclePatch{
		RuntimeProfile: &profile,
		Lifecycle:      profileLifecycle,
	}, intentNow)
	if commitErr != nil || outcome != session.LifecycleApplied || profileRecord.RuntimeProfile == nil || profileRecord.RuntimeProfile.Groups == nil || len(profileRecord.RuntimeProfile.Groups) != 0 {
		t.Fatalf("persist process profile with empty groups = %+v, %s, %v", profileRecord.RuntimeProfile, outcome, commitErr)
	}
	claimed = profileRecord
	statusReady := session.StateReady
	advanced := claimed.Lifecycle
	advanced.Provision.Step = session.StepComplete
	advanced.NextAttemptAt = nil
	if _, outcome, commitErr := store.CommitSessionLifecycle(ctx, claimed.ID, 1, 7, advanced.Provision.OperationID, session.LifecyclePatch{Status: &statusReady, Lifecycle: advanced}, intentNow); commitErr != nil || outcome != session.LifecycleConflict {
		t.Fatalf("stale lifecycle commit = %s, %v", outcome, commitErr)
	}
	committed, outcome, commitErr := store.CommitSessionLifecycle(ctx, claimed.ID, claimed.Lifecycle.Revision, 7, advanced.Provision.OperationID, session.LifecyclePatch{Status: &statusReady, Lifecycle: advanced}, intentNow)
	if commitErr != nil || outcome != session.LifecycleApplied || committed.Status != session.StateReady || committed.Lifecycle.Provision.Step != session.StepComplete || committed.Lifecycle.Revision != claimed.Lifecycle.Revision+1 {
		t.Fatalf("atomic lifecycle commit = %+v, %s, %v", committed, outcome, commitErr)
	}
	deleteLifecycle := committed.Lifecycle.Clone()
	deleteLifecycle.Delete = &session.DeleteLifecycle{OperationID: "delete-active", Step: session.StepInspectClose}
	statusChecking := session.StateCheckingClose
	activeDelete, outcome, commitErr := store.CommitSessionLifecycle(ctx, committed.ID, committed.Lifecycle.Revision, 7, committed.Lifecycle.Provision.OperationID, session.LifecyclePatch{Status: &statusChecking, Lifecycle: deleteLifecycle}, intentNow)
	if commitErr != nil || outcome != session.LifecycleApplied || activeDelete.Lifecycle.Delete == nil || activeDelete.Lifecycle.Delete.Force {
		t.Fatalf("activate non-force deletion = %+v, %s, %v", activeDelete, outcome, commitErr)
	}
	if outcome, requestErr := store.RequestSessionDeletion(ctx, activeDelete.ID, "delete-active", true, intentNow.Add(time.Second)); requestErr != nil || outcome != session.LifecycleApplied {
		t.Fatalf("strengthen active deletion = %s, %v", outcome, requestErr)
	}
	strengthened, loadErr := store.SessionByID(ctx, activeDelete.ID)
	if loadErr != nil || strengthened.Lifecycle.Delete == nil || !strengthened.Lifecycle.Delete.Force || strengthened.Lifecycle.Revision <= activeDelete.Lifecycle.Revision {
		t.Fatalf("strengthened active deletion = %+v, %v", strengthened.Lifecycle, loadErr)
	}
	if outcome, requestErr := store.RequestSessionDeletion(ctx, strengthened.ID, "delete-active", true, intentNow.Add(2*time.Second)); requestErr != nil || outcome != session.LifecycleConflict {
		t.Fatalf("idempotent active delete retry = %s, %v", outcome, requestErr)
	}
	afterRetry, loadErr := store.SessionByID(ctx, strengthened.ID)
	if loadErr != nil || afterRetry.Lifecycle.Revision != strengthened.Lifecycle.Revision {
		t.Fatalf("idempotent delete retry changed revision: before=%d after=%d err=%v", strengthened.Lifecycle.Revision, afterRetry.Lifecycle.Revision, loadErr)
	}
	failed := session.Record{ID: "failed-cleanup", OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: "failed-cleanup", RequestFingerprint: strings.Repeat("c", 64), Status: session.StateFailed, CleanupPending: true, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle("failed-cleanup", intentNow), CreatedAt: intentNow, UpdatedAt: intentNow}
	op := failed.Lifecycle.Provision.OperationID
	failed.Lifecycle.Provision.Step = session.StepFailed
	failed.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: op, Force: true, Step: session.StepConfirmDeleted}
	if outcome, err := store.InsertSessionIntent(ctx, failed, 0); err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert failed cleanup: %s, %v", outcome, err)
	}
	claimed, outcome, err = store.ClaimSessionLifecycle(ctx, failed.ID, failed.Lifecycle.Revision, 7, intentNow)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("claim failed cleanup: %s, %v", outcome, err)
	}
	closeAt := intentNow.Add(10 * time.Second).Truncate(time.Millisecond)
	if outcome, err := store.RequestSessionDeletion(ctx, failed.ID, op, true, closeAt); err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("attach close to the cleanup cursor: %s, %v", outcome, err)
	}
	if _, outcome, err := store.CommitSessionLifecycle(ctx, failed.ID, claimed.Lifecycle.Revision, 7, op, session.LifecyclePatch{Lifecycle: claimed.Lifecycle}, closeAt); err != nil || outcome != session.LifecycleConflict {
		t.Fatalf("stale cleanup commit: %s, %v", outcome, err)
	}
	attached, err := store.SessionByID(ctx, failed.ID)
	if err != nil || attached.Lifecycle.PendingDelete != nil || attached.Lifecycle.Delete == nil ||
		attached.Lifecycle.Delete.OperationID != op || attached.Lifecycle.Delete.Step != session.StepConfirmDeleted ||
		!attached.Lifecycle.Delete.RequestedAt.Equal(closeAt) || attached.Lifecycle.NextAttemptAt == nil || !attached.Lifecycle.NextAttemptAt.Equal(closeAt) {
		t.Fatalf("close did not preserve the cleanup cursor: %+v, %v", attached.Lifecycle, err)
	}
	for _, test := range []struct {
		id     string
		status session.State
		force  bool
		want   session.LifecycleWriteOutcome
	}{
		{id: "failed-needs-force", status: session.StateFailed, force: false, want: session.LifecycleForceRequired},
		{id: "provisioning-needs-force", status: session.StateProvisioning, force: false, want: session.LifecycleConflict},
		{id: "provisioning-force", status: session.StateProvisioning, force: true, want: session.LifecycleApplied},
	} {
		record := session.Record{ID: test.id, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: test.id, RequestFingerprint: strings.Repeat("c", 64), Status: test.status, SandboxImage: "sha256:base", Lifecycle: session.NewLifecycle(test.id, intentNow), CreatedAt: intentNow, UpdatedAt: intentNow}
		if outcome, insertErr := store.InsertSessionIntent(ctx, record, 0); insertErr != nil || outcome != session.LifecycleApplied {
			t.Fatalf("insert %s = %s, %v", test.id, outcome, insertErr)
		}
		before, _ := store.SessionByID(ctx, test.id)
		outcome, requestErr := store.RequestSessionDeletion(ctx, test.id, "delete-"+test.id, test.force, intentNow)
		if requestErr != nil || outcome != test.want {
			t.Fatalf("delete acceptance %s = %s, %v; want %s", test.id, outcome, requestErr, test.want)
		}
		after, _ := store.SessionByID(ctx, test.id)
		if outcome != session.LifecycleApplied && (after.Lifecycle.Revision != before.Lifecycle.Revision || after.Lifecycle.PendingDelete != nil) {
			t.Fatalf("rejected delete mutated %s: before=%+v after=%+v", test.id, before.Lifecycle, after.Lifecycle)
		}
	}

	executions := database.Collection(ExecutionsCollection)
	if _, err := executions.InsertOne(ctx, bson.M{
		"_id": "missing-idempotency", "session_id": "valid", "status": "queued",
	}); err == nil {
		t.Fatal("insert execution without idempotency_key succeeded, want validation error")
	}
	if _, err := executions.InsertOne(ctx, bson.M{
		"_id": "valid", "owner_id": "owner", "session_id": "valid", "status": "queued", "idempotency_key": "run-valid",
		"argv": bson.A{"true"}, "working_dir": "/workspace/repo", "environment": bson.A{}, "created_at": time.Now().UTC(),
	}); err != nil {
		t.Fatalf("insert execution with canonical fields: %v", err)
	}

	terminals := database.Collection(TerminalsCollection)
	terminalRecord := terminal.Record{
		ID: "terminal-valid", OwnerID: "owner", SessionID: "valid", Generation: 1,
		OperationID: "open-terminal-valid", RequestFingerprint: strings.Repeat("a", 64), Title: "Codex", LaunchKind: "codex",
		Argv: []string{"codex"}, WorkingDir: "/workspace/repo", Environment: []string{}, State: terminal.StateStarting,
		RuntimeIncarnation: "runtime-valid", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("b", 64),
		ControllerEpoch: 0, EarliestCursor: 1, LatestCursor: 0,
		Columns: 120, Rows: 32,
		CreatedAt: time.Now().UTC(),
	}
	if inserted, err := store.InsertTerminal(ctx, terminalRecord); err != nil || !inserted {
		t.Fatalf("insert terminal = %t, %v", inserted, err)
	}
	secondActive := terminalRecord
	secondActive.ID = "terminal-second"
	secondActive.OperationID = "open-terminal-second"
	secondActive.RequestFingerprint = strings.Repeat("b", 64)
	secondActive.Title = "Terminal"
	secondActive.LaunchKind = "terminal"
	if _, err := terminals.InsertOne(ctx, secondActive); err != nil {
		t.Fatalf("insert second active terminal: %v", err)
	}
	for index := 0; index < 2; index++ {
		ended := terminalRecord
		ended.ID = fmt.Sprintf("terminal-ended-%d", index)
		ended.OperationID = fmt.Sprintf("open-terminal-ended-%d", index)
		ended.RequestFingerprint = strings.Repeat(fmt.Sprint(index+2), 64)
		ended.Title = fmt.Sprintf("Ended %d", index)
		ended.State = terminal.StateEnded
		ended.CreatedAt = terminalRecord.CreatedAt.Add(time.Duration(index+1) * time.Second)
		if _, err := terminals.InsertOne(ctx, ended); err != nil {
			t.Fatalf("insert ended terminal %d: %v", index, err)
		}
	}
	transitionedTerminal, err := store.TransitionTerminal(ctx, terminalRecord.ID, terminal.StateStarting, terminal.StateRunning, map[string]any{"started_at": time.Now().UTC()})
	if err != nil || !transitionedTerminal {
		t.Fatalf("terminal starting -> running = %t, %v", transitionedTerminal, err)
	}
	listedTerminals, err := store.ListTerminals(ctx, terminalRecord.SessionID)
	if err != nil || len(listedTerminals) != 4 {
		t.Fatalf("terminals = %+v, %v", listedTerminals, err)
	}
	firstPage, nextTerminal, err := store.ListTerminalsPage(ctx, "owner", terminalRecord.SessionID, "", 1, false)
	if err != nil || len(firstPage) != 3 || firstPage[0].State == terminal.StateEnded || firstPage[1].State == terminal.StateEnded || firstPage[2].State != terminal.StateEnded || nextTerminal == "" {
		t.Fatalf("first terminal page = %+v next=%q err=%v", firstPage, nextTerminal, err)
	}
	secondPage, finalCursor, err := store.ListTerminalsPage(ctx, "owner", terminalRecord.SessionID, nextTerminal, 1, false)
	if err != nil || len(secondPage) != 1 || secondPage[0].State != terminal.StateEnded || secondPage[0].ID == firstPage[2].ID || finalCursor != "" {
		t.Fatalf("second terminal page = %+v next=%q err=%v", secondPage, finalCursor, err)
	}
	if _, err := terminals.InsertOne(ctx, bson.M{
		"_id": "terminal-invalid", "owner_id": "owner", "session_id": "empty", "generation": 1,
		"operation_id": "open-terminal-invalid", "state": "disconnected", "controller_epoch": 0,
		"earliest_cursor": 1, "latest_cursor": 0, "output_truncated": false, "created_at": time.Now().UTC(),
	}); err == nil {
		t.Fatal("insert terminal with non-canonical state succeeded, want validation error")
	}

	owners := database.Collection(OwnersCollection)
	markerTime := time.Now().UTC()
	if _, err := owners.InsertOne(ctx, bson.M{
		"_id": "restart", "username": "restart-marker", "password_hash": "marker",
		"setup_state": "active", "session_version": int64(1),
		"created_at": markerTime, "updated_at": markerTime,
	}); err != nil {
		t.Fatalf("insert persistence marker: %v", err)
	}
	if err := store.Close(ctx); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	currentStore = nil

	store, err = Open(ctx, uri)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	currentStore = store
	database = store.database
	reopenedInstallationID, err := store.InstallationID(ctx)
	if err != nil || reopenedInstallationID != installationID {
		t.Fatalf("installation ID after reconnect = %q, %v, want %q", reopenedInstallationID, err, installationID)
	}
	restoredQuota, err := store.LoadOutputPolicy(ctx, auth.OwnerID, installation.DefaultExecutionOutputStorageLimit)
	if err != nil || restoredQuota.Requested != 2<<30 || restoredQuota.Grants["retained-sandbox"].Pending == nil || restoredQuota.Grants["retained-sandbox"].Pending.ID != "unacknowledged-allocation" {
		t.Fatalf("quota/uncertain grant lost on reconnect: %+v %v", restoredQuota, err)
	}
	foreignQuota, err := store.LoadOutputPolicy(ctx, "other-owner", installation.DefaultExecutionOutputStorageLimit)
	if err != nil || foreignQuota.Requested != 1<<30 || len(foreignQuota.Grants) != 0 {
		t.Fatalf("quota owner isolation failed: %+v %v", foreignQuota, err)
	}
	count, err := database.Collection(OwnersCollection).CountDocuments(ctx, bson.M{
		"_id": "restart", "username": "restart-marker",
	})
	if err != nil {
		t.Fatalf("count marker after reconnect: %v", err)
	}
	if count != 1 {
		t.Fatalf("marker count after reconnect = %d, want 1", count)
	}
}

func validSessionDocument(id, idempotencyKey string) bson.M {
	now := time.Now().UTC()
	lifecycle := session.NewLifecycle(id, now)
	lifecycle.Provision.Step = session.StepObserveReady
	slot := int(id[0]) % session.SandboxLimit
	identity := session.DisplayIdentity{
		Name:           session.DisplayNames()[slot],
		ColorKey:       session.DisplayPalette()[slot].ColorKey,
		PaletteVersion: session.DisplayPalette()[slot].PaletteVersion,
	}
	return bson.M{"_id": id, "owner_id": "owner", "repository_id": "group/project", "capabilities": bson.A{"gitlab", "codex"},
		"status":              "ready",
		"request_fingerprint": strings.Repeat("f", 64),
		"sandbox_image":       "pandbox-sandbox-base:test", "idempotency_key": idempotencyKey, "display_identity": identity, "namespace_slot": slot, "lifecycle": lifecycle, "created_at": now, "updated_at": now}
}

func dropIntegrationDatabase(t *testing.T, uri, databaseName string) {
	t.Helper()
	if !strings.HasPrefix(databaseName, integrationDatabasePrefix) {
		t.Errorf("refusing to drop unsafe integration database %q", databaseName)
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Errorf("connect for integration cleanup: %v", err)
		return
	}
	defer func() {
		disconnectCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_ = client.Disconnect(disconnectCtx)
	}()
	if err := client.Database(databaseName).Drop(cleanupCtx); err != nil {
		t.Errorf("drop integration database %q: %v", databaseName, err)
	}
}

func isolatedIntegrationURI(t *testing.T, baseURI string) (string, string) {
	t.Helper()
	parsed, err := url.Parse(baseURI)
	if err != nil {
		t.Fatalf("parse MONGO_TEST_URI: %v", err)
	}
	if parsed.Scheme != "mongodb" && parsed.Scheme != "mongodb+srv" {
		t.Fatalf("MONGO_TEST_URI scheme = %q, want mongodb or mongodb+srv", parsed.Scheme)
	}
	databaseName := integrationDatabasePrefix + bson.NewObjectID().Hex()
	parsed.Path = "/" + databaseName
	parsed.RawPath = ""
	return parsed.String(), databaseName
}

func precreateCollectionsWithoutValidators(t *testing.T, ctx context.Context, uri, databaseName string) {
	t.Helper()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect for fixture setup: %v", err)
	}
	defer func() {
		disconnectCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := client.Disconnect(disconnectCtx); err != nil {
			t.Errorf("disconnect fixture client: %v", err)
		}
	}()
	database := client.Database(databaseName)
	for _, name := range []string{SessionsCollection, TerminalsCollection, ExecutionsCollection, OwnersCollection, WebSessionsCollection} {
		if err := database.CreateCollection(ctx, name); err != nil {
			t.Fatalf("precreate %s without validator: %v", name, err)
		}
	}
	now := time.Now().UTC()
	if _, err := database.Collection(OwnersCollection).InsertOne(ctx, bson.M{"_id": "owner", "username": "owner", "password_hash": "hash", "setup_state": "active", "session_version": int64(1), "created_at": now, "updated_at": now}); err != nil {
		t.Fatalf("insert current owner: %v", err)
	}
	if _, err := database.Collection(WebSessionsCollection).InsertOne(ctx, bson.M{"_id": "browser-session", "owner_id": "owner", "token_hash": "hash", "session_version": int64(1), "created_at": now, "expires_at": now.Add(time.Hour)}); err != nil {
		t.Fatalf("insert current browser session: %v", err)
	}
}

func assertIndexContract(t *testing.T, ctx context.Context, database *mongo.Database) {
	t.Helper()
	want := map[string][]expectedIndex{
		OwnersCollection: {
			{name: "username_unique", keys: []string{"username"}, values: []int32{1}, unique: true},
		},
		WebSessionsCollection: {
			{name: "token_hash_unique", keys: []string{"token_hash"}, values: []int32{1}, unique: true},
			{name: "expires_at_ttl", keys: []string{"expires_at"}, values: []int32{1}, ttl: true},
		},
		ServiceTokensCollection: {
			{name: "name_unique", keys: []string{"name"}, values: []int32{1}, unique: true},
			{name: "token_hash_unique", keys: []string{"token_hash"}, values: []int32{1}, unique: true},
		},
		CredentialsCollection: {
			{name: "kind_name_unique", keys: []string{"kind", "name"}, values: []int32{1, 1}, unique: true},
		},
		SessionsCollection: {
			{name: "idempotency_key_unique", keys: []string{"idempotency_key"}, values: []int32{1}, unique: true},
			{name: "owner_namespace_slot_unique", keys: []string{"owner_id", "namespace_slot"}, values: []int32{1, 1}, unique: true},
			{name: "owner_display_name_unique", keys: []string{"owner_id", "display_identity.name"}, values: []int32{1, 1}, unique: true},
			{name: "owner_display_color_unique", keys: []string{"owner_id", "display_identity.color_key"}, values: []int32{1, 1}, unique: true},
			{name: "owner_status_created_at", keys: []string{"owner_id", "status", "created_at"}, values: []int32{1, 1, -1}},
			{name: "lifecycle_due", keys: []string{"lifecycle.next_attempt_at", "_id"}, values: []int32{1, 1}},
			{name: "owner_tool_history", keys: []string{"owner_id", "first_ready_at", "tools.name", "tools.version"}, values: []int32{1, -1, 1, 1}},
			{name: "owner_repository_work_history", keys: []string{"owner_id", "repository_id", "first_work_ready_at"}, values: []int32{1, 1, -1}},
			{name: "owner_profile_release_history", keys: []string{"owner_id", "profile_id", "release_id", "created_at"}, values: []int32{1, 1, 1, -1}},
		},
		TerminalsCollection: {
			{name: "session_operation_unique", keys: []string{"session_id", "operation_id"}, values: []int32{1, 1}, unique: true},
			{name: "owner_session_terminal_list", keys: []string{"owner_id", "session_id", "created_at", "_id"}, values: []int32{1, 1, 1, 1}},
			{name: "terminal_incomplete_state", keys: []string{"state", "session_id"}, values: []int32{1, 1}},
		},
		ExecutionsCollection: {
			{name: claudeWindowIndex, keys: []string{"owner_id", "agent.model", "created_at", "_id"}, values: []int32{1, 1, -1, -1}},
			{name: "session_idempotency_unique", keys: []string{"session_id", "idempotency_key"}, values: []int32{1, 1}, unique: true},
			{name: "session_status_created_at", keys: []string{"session_id", "status", "created_at"}, values: []int32{1, 1, -1}},
			{name: "owner_session_execution_page", keys: []string{"owner_id", "session_id", "created_at", "_id"}, values: []int32{1, 1, -1, -1}},
		},
		ResourceSamplesCollection: {
			{name: "captured_at", keys: []string{"captured_at"}, values: []int32{1}},
			{name: "expires_at_ttl", keys: []string{"expires_at"}, values: []int32{1}, ttl: true},
		},
		CoarseResourceSamplesCollection: {
			{name: "captured_at", keys: []string{"captured_at"}, values: []int32{1}},
			{name: "expires_at_ttl", keys: []string{"expires_at"}, values: []int32{1}, ttl: true},
		},
		StatisticsComputeCollection: {
			{name: "coarse_captured_at", keys: []string{"coarse", "captured_at"}, values: []int32{1, 1}},
			{name: "expires_at_ttl", keys: []string{"expires_at"}, values: []int32{1}, ttl: true},
		},
		StatisticsDiskCollection: {
			{name: "stream_captured_at", keys: []string{"stream", "captured_at"}, values: []int32{1, 1}},
			{name: "stream_failed_captured_at", keys: []string{"stream", "failed", "captured_at"}, values: []int32{1, 1, 1}},
			{name: "expires_at_ttl", keys: []string{"expires_at"}, values: []int32{1}, ttl: true},
		},
		SandboxPIDSamplesCollection: {
			{name: "sandbox_observed_at", keys: []string{"sandbox_id", "observed_at"}, values: []int32{1, -1}},
			{name: "sandbox_incarnation_bucket_unique", keys: []string{"sandbox_id", "runtime_incarnation", "observed_bucket"}, values: []int32{1, 1, 1}, unique: true},
			{name: "expires_at_ttl", keys: []string{"expires_at"}, values: []int32{1}, ttl: true},
		},
		ToolArtifactsCollection: {
			{name: "artifact_claim", keys: []string{"status", "priority", "created_at"}, values: []int32{1, -1, 1}},
			{name: "artifact_capability_retry", keys: []string{"status", "recipe_revision", "capability_retry_pending", "capability_retry_next_attempt_at"}, values: []int32{1, 1, 1, 1}},
			{name: "artifact_cleanup", keys: []string{"status", "cleanup_pending", "cleanup_next_attempt_at", "created_at", "_id"}, values: []int32{1, 1, 1, 1, 1}},
			{name: "artifact_lease", keys: []string{"lease_expires_at"}, values: []int32{1}},
			{name: "active_artifact_slot_unique", keys: []string{"admission_slot"}, values: []int32{1}, unique: true},
		},
		ConversationsCollection: {
			{name: "owner_idempotency_unique", keys: []string{"owner_id", "idempotency_key"}, values: []int32{1, 1}, unique: true},
			{name: "conversation_status", keys: []string{"status"}, values: []int32{1}},
			{name: "open_session_unique", keys: []string{"open_session"}, values: []int32{1}, unique: true},
			{name: "launch_session_unique", keys: []string{"launch_session"}, values: []int32{1}, unique: true},
			{name: "session_status", keys: []string{"session_id", "status"}, values: []int32{1, 1}},
			{name: "session_conversation_history", keys: []string{"session_id", "owner_id", "created_at", "_id"}, values: []int32{1, 1, -1, -1}},
			{name: "stopped_at_order", keys: []string{"stopped_at", "_id"}, values: []int32{1, 1}},
			{name: "messages_removed", keys: []string{"messages_removed_at"}, values: []int32{1}},
		},
		ConversationMessagesCollection: {
			{name: "conversation_key_unique", keys: []string{"conversation_id", "idempotency_key"}, values: []int32{1, 1}, unique: true},
			{name: "conversation", keys: []string{"conversation_id"}, values: []int32{1}},
		},
		ConversationEventsCollection: {
			{name: "conversation_seq_unique", keys: []string{"conversation_id", "seq"}, values: []int32{1, 1}, unique: true},
			{name: "at_order", keys: []string{"at", "_id"}, values: []int32{1, 1}},
		},
		ConversationRetentionCollection: {
			{name: "kind_order", keys: []string{"kind", "_id"}, values: []int32{1, 1}},
		},
		RecentConfigurationsCollection: {
			{name: "owner_succeeded_at", keys: []string{"owner_id", "succeeded_at", "conversation_id"}, values: []int32{1, -1, -1}},
		},
	}

	for collectionName, expected := range want {
		cursor, err := database.Collection(collectionName).Indexes().List(ctx)
		if err != nil {
			t.Fatalf("list indexes for %s: %v", collectionName, err)
		}
		var actual []actualIndex
		if err := cursor.All(ctx, &actual); err != nil {
			t.Fatalf("decode indexes for %s: %v", collectionName, err)
		}
		if len(actual) != len(expected)+1 {
			t.Errorf("%s index count = %d, want %d including _id", collectionName, len(actual), len(expected)+1)
		}
		byName := make(map[string]actualIndex, len(actual))
		for _, index := range actual {
			byName[index.Name] = index
		}
		for _, expectedIndex := range expected {
			index, ok := byName[expectedIndex.name]
			if !ok {
				t.Errorf("%s missing index %q", collectionName, expectedIndex.name)
				continue
			}
			if index.Unique != expectedIndex.unique {
				t.Errorf("%s.%s unique = %t, want %t", collectionName, index.Name, index.Unique, expectedIndex.unique)
			}
			if index.Sparse != expectedIndex.sparse {
				t.Errorf("%s.%s sparse = %t, want %t", collectionName, index.Name, index.Sparse, expectedIndex.sparse)
			}
			if expectedIndex.ttl && (index.ExpireAfterSeconds == nil || *index.ExpireAfterSeconds != 0) {
				t.Errorf("%s.%s expireAfterSeconds = %v, want 0", collectionName, index.Name, index.ExpireAfterSeconds)
			}
			if err := compareIndexKeys(index.Key, expectedIndex); err != nil {
				t.Errorf("%s.%s: %v", collectionName, index.Name, err)
			}
		}
	}
}

func compareIndexKeys(actual bson.D, expected expectedIndex) error {
	if len(actual) != len(expected.keys) {
		return fmt.Errorf("key count = %d, want %d", len(actual), len(expected.keys))
	}
	for index, element := range actual {
		if element.Key != expected.keys[index] {
			return fmt.Errorf("key[%d] = %q, want %q", index, element.Key, expected.keys[index])
		}
		value, ok := element.Value.(int32)
		if !ok || value != expected.values[index] {
			return fmt.Errorf("key[%d] value = %#v, want %d", index, element.Value, expected.values[index])
		}
	}
	return nil
}

func TestTerminalOpenAcceptanceAndRejectionShareUniqueBoundary(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	if err := store.Initialize(ctx); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	accepted := terminal.Record{
		ID: "accepted", OwnerID: "owner", SessionID: "session", Generation: 1,
		OperationID: "shared-operation", RequestFingerprint: strings.Repeat("a", 64),
		Title: "Terminal", LaunchKind: "terminal", Argv: []string{"/bin/bash", "-i"},
		WorkingDir: "/workspace/repo", Environment: []string{}, Columns: 80, Rows: 24,
		RuntimeIncarnation: "incarnation", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("b", 64),
		State: terminal.StateStarting, DisplayState: terminal.DisplayRestoring, CreatedAt: now,
	}
	rejected := accepted
	rejected.ID = "rejected"
	rejected.OpenOutcome = terminal.OpenOutcomeRejectedBeforeAcceptance
	rejected.OpenErrorCode = "runtime_contract_mismatch"
	rejected.OpenErrorMessage = "The sandbox runtime does not match the current terminal contract"
	rejected.State = terminal.StateEnded
	rejected.EndReason = terminal.EndStartFailed
	rejected.EndedAt, rejected.ClosedAt = &now, &now

	type insertResult struct {
		inserted bool
		err      error
	}
	results := make(chan insertResult, 2)
	for _, record := range []terminal.Record{accepted, rejected} {
		record := record
		go func() {
			inserted, insertErr := store.InsertTerminal(ctx, record)
			results <- insertResult{inserted: inserted, err: insertErr}
		}()
	}
	winners := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.inserted {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("durable open outcome winners = %d, want 1", winners)
	}
	committed, err := store.TerminalByOperation(ctx, "session", "shared-operation")
	if err != nil {
		t.Fatal(err)
	}
	visible, err := store.ListTerminals(ctx, "session")
	if err != nil {
		t.Fatal(err)
	}
	if committed.RejectedBeforeAcceptance() && len(visible) != 0 {
		t.Fatalf("rejection receipt leaked into terminal inventory: %+v", visible)
	}
	if committed.RejectedBeforeAcceptance() && committed.OpenErrorCode != rejected.OpenErrorCode {
		t.Fatalf("rejection reason was not preserved: %+v", committed)
	}
	if !committed.RejectedBeforeAcceptance() && (len(visible) != 1 || visible[0].ID != committed.ID) {
		t.Fatalf("accepted terminal missing from inventory: committed=%+v visible=%+v", committed, visible)
	}

	profile := appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("c", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8"}
	sessionStore := &terminalOpenBoundarySessionStore{profile: profile}
	sessions, err := session.NewService(sessionStore, &terminalOpenBoundarySandboxRuntime{}, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	runtime := &terminalOpenBoundaryAgentRuntime{identity: appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(),
		InstallationID: "installation", SessionID: "service-session", Role: appRuntime.RoleWorkspace, Incarnation: "incarnation",
		Capabilities: appRuntime.CurrentCapabilities(),
		VTProfile:    appRuntime.VTProfileV1, ProcessProfile: &profile,
	}}
	boundaryStore := &terminalOpenBoundaryRepository{Repository: store}
	service, err := terminal.NewService(ctx, boundaryStore, sessions, runtime, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Shutdown)
	request := terminal.OpenRequest{OwnerID: "owner", SessionID: "service-session", OperationID: "late-rejection", Title: "Terminal", LaunchKind: "terminal"}
	if _, err := service.Open(ctx, request); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("initial late rejection error = %v, want unknown deadline", err)
	}
	sessionStore.reachable.Store(true)
	for attempt := 0; attempt < 2; attempt++ {
		rejected, err := service.Open(ctx, request)
		if !terminal.IsOpenRejectedBeforeAcceptance(err) || !rejected.RejectedBeforeAcceptance() || rejected.OpenErrorCode != "terminal_conflict" || runtime.sends.Load() != 0 {
			t.Fatalf("attempt %d result=%+v sends=%d err=%v, want persisted rejection", attempt+1, rejected, runtime.sends.Load(), err)
		}
	}
	visible, err = store.ListTerminals(ctx, "service-session")
	if err != nil || len(visible) != 0 {
		t.Fatalf("late rejection leaked into inventory: %+v err=%v", visible, err)
	}
}

type terminalOpenBoundarySessionStore struct {
	session.Repository
	reachable atomic.Bool
	profile   appRuntime.ProcessProfile
}

func (store *terminalOpenBoundarySessionStore) SessionByID(context.Context, string) (session.Record, error) {
	return session.Record{ID: "service-session", OwnerID: "owner", ContainerID: "container", Status: session.StateReady, RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeIncarnation: "incarnation", RuntimeProfile: &store.profile, RuntimeReachable: store.reachable.Load()}, nil
}

type terminalOpenBoundarySandboxRuntime struct{ appRuntime.SandboxRuntime }

type terminalOpenBoundaryProvisioner struct{}

func (terminalOpenBoundaryProvisioner) Prepare(context.Context, session.Record) error { return nil }

type terminalOpenBoundaryImages struct{}

func (terminalOpenBoundaryImages) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "image", nil, nil
}

type terminalOpenBoundaryRepository struct {
	terminal.Repository
	once sync.Once
	hide atomic.Bool
}

func (store *terminalOpenBoundaryRepository) InsertTerminal(ctx context.Context, record terminal.Record) (bool, error) {
	intercepted := false
	if record.RejectedBeforeAcceptance() {
		store.once.Do(func() { intercepted = true })
	}
	inserted, err := store.Repository.InsertTerminal(ctx, record)
	if intercepted && err == nil {
		store.hide.Store(true)
		return false, context.DeadlineExceeded
	}
	return inserted, err
}

func (store *terminalOpenBoundaryRepository) TerminalByOperation(ctx context.Context, sessionID, operationID string) (terminal.Record, error) {
	if store.hide.CompareAndSwap(true, false) {
		return terminal.Record{}, terminal.ErrNotFound
	}
	return store.Repository.TerminalByOperation(ctx, sessionID, operationID)
}

type terminalOpenBoundaryAgentRuntime struct {
	appRuntime.AgentRuntime
	identity appRuntime.AgentIdentity
	sends    atomic.Int32
}

func (runtime *terminalOpenBoundaryAgentRuntime) OpenAgent(context.Context, appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	return &terminalOpenBoundaryAgentBridge{identity: runtime.identity, sends: &runtime.sends}, nil
}

type terminalOpenBoundaryAgentBridge struct {
	identity appRuntime.AgentIdentity
	sends    *atomic.Int32
}

func (bridge *terminalOpenBoundaryAgentBridge) Identity() appRuntime.AgentIdentity {
	return bridge.identity
}
func (bridge *terminalOpenBoundaryAgentBridge) Send(context.Context, any) error {
	bridge.sends.Add(1)
	return errors.New("unexpected terminal dispatch")
}
func (*terminalOpenBoundaryAgentBridge) Receive(context.Context, any) error {
	return errors.New("unexpected terminal response")
}
func (*terminalOpenBoundaryAgentBridge) Close() error { return nil }

func TestTerminalRenameRevisionOrdersConcurrentAcceptedWrites(t *testing.T) {
	baseURI := os.Getenv("MONGO_TEST_URI")
	if baseURI == "" {
		t.Fatal("isolated MONGO_TEST_URI is required")
	}
	uri, databaseName := isolatedIntegrationURI(t, baseURI)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, databaseName) })
	store, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	record := terminal.Record{
		ID: "rename-order", OwnerID: "owner", SessionID: "sandbox", Generation: 1,
		OperationID: "open", RequestFingerprint: strings.Repeat("a", 64), Title: "Original",
		Argv: []string{"/bin/bash"}, WorkingDir: "/workspace/repo", Environment: []string{}, Columns: 120, Rows: 32,
		RuntimeIncarnation: "runtime", ProcessProfileID: "sandbox-user-v1", ProcessProfileDigest: strings.Repeat("b", 64),
		State: terminal.StateRunning, CreatedAt: time.Now().UTC(),
	}
	if inserted, err := store.InsertTerminal(ctx, record); err != nil || !inserted {
		t.Fatalf("insert terminal: inserted=%t err=%v", inserted, err)
	}
	start := make(chan struct{})
	type renameResult struct {
		record terminal.Record
		err    error
	}
	results := make(chan renameResult, 2)
	for _, title := range []string{"First", "Second"} {
		go func(title string) {
			<-start
			value, updated, err := store.RenameTerminal(ctx, record, title, time.Now().UTC())
			if err == nil && !updated {
				err = errors.New("rename unexpectedly rejected")
			}
			results <- renameResult{record: value, err: err}
		}(title)
	}
	close(start)
	firstResult, secondResult := <-results, <-results
	if firstResult.err != nil {
		t.Fatal(firstResult.err)
	}
	if secondResult.err != nil {
		t.Fatal(secondResult.err)
	}
	first, second := firstResult.record, secondResult.record
	if first.TitleRevision == second.TitleRevision {
		t.Fatalf("accepted writes reused title revision %d", first.TitleRevision)
	}
	latest := first
	if second.TitleRevision > latest.TitleRevision {
		latest = second
	}
	final, err := store.TerminalByID(ctx, record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if final.TitleRevision != latest.TitleRevision || final.Title != latest.Title {
		t.Fatalf("final title/revision = %q/%d, want latest accepted %q/%d", final.Title, final.TitleRevision, latest.Title, latest.TitleRevision)
	}
}
