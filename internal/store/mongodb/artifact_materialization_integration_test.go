//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestLocalArtifactMaterializationPublicationRecovery(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	initial := toolWorkerCrashArtifact("local-durable-candidate")
	if _, _, err := s.EnsureArtifact(ctx, initial, 2); err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.claimLegacyImageFixture(ctx, "worker-a", time.Minute)
	if err != nil || !ok {
		t.Fatal(err)
	}
	a, ok, err = s.StartArtifactExecution(ctx, a, time.Now())
	if err != nil || !ok {
		t.Fatal(err)
	}
	failAck := func() {
		t.Helper()
		if err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{"failCommands": bson.A{"update"}, "writeConcernError": bson.M{"code": 64, "errmsg": "local artifact committed lost reply fixture"}}}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = s.client.Database("admin").RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
	})
	attempt := &tools.MaterializationAttempt{ID: strings.Repeat("a", 64), Locator: "pandbox-artifact:" + strings.Repeat("a", 64), EngineID: "test-engine", Generation: a.Generation, Claimant: a.Claimant}
	failAck()
	if ok, err := s.SaveArtifactMaterialization(ctx, a, attempt); err != nil || !ok {
		t.Fatalf("intent lost ACK=%t %v", ok, err)
	}
	a.Attempt = attempt
	attempt.Dispatched, attempt.Finished = true, true
	output := fmt.Sprintf(`{"repository":"127.0.0.1:5001/pandbox-ci-inputs/42/100/7-0","metadata":{"containerimage.config.digest":"sha256:%s","containerimage.digest":"sha256:%s"}}`, strings.Repeat("d", 64), strings.Repeat("f", 64))
	if err := json.Unmarshal([]byte(output), &attempt.Output); err != nil {
		t.Fatal(err)
	}
	failAck()
	if ok, err := s.SaveArtifactMaterialization(ctx, a, attempt); err != nil || !ok {
		t.Fatalf("exporter receipt lost ACK=%t %v", ok, err)
	}
	replacementAttempt := *attempt
	replacementAttempt.ID, replacementAttempt.Locator, replacementAttempt.Output = strings.Repeat("b", 64), "pandbox-artifact:"+strings.Repeat("b", 64), nil
	if ok, err := s.SaveArtifactMaterialization(ctx, a, &replacementAttempt); err != nil || ok {
		t.Fatalf("pending immutable import authorized another Solve=%t %v", ok, err)
	}
	local := localTestImage("sha256:" + strings.Repeat("d", 64))
	attempt.Dispatched, attempt.Finished, attempt.Candidate = true, true, &local
	failAck()
	if ok, err := s.SaveArtifactMaterialization(ctx, a, attempt); err != nil || !ok {
		t.Fatalf("candidate lost ACK=%t %v", ok, err)
	}
	if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"lease_expires_at": time.Unix(0, 0)}}); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	current, ok, err := reopened.claimLegacyImageFixture(ctx, "worker-b", time.Minute)
	if err != nil || !ok || current.Attempt == nil || current.Attempt.Candidate == nil || *current.Attempt.Candidate != local || current.ExecutionAttempts != 1 || !current.CycleStartedAt.Equal(a.CycleStartedAt) {
		t.Fatalf("takeover lost attempt/budget: %+v %v", current, err)
	}
	_, proofRaw, err := (toolWorkerCrashBuilder{}).Build(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	proof, _ := tools.ParseArtifactEvidence(proofRaw)
	proof.LocalImage = local
	proof.Image = local.ImageID
	encoded, _ := json.Marshal(proof)
	if ok, err := s.CompleteArtifact(ctx, a.BuildKey, a.Claimant, a.Generation, local.ImageID, string(encoded)); err != nil || ok {
		t.Fatalf("late worker published %t %v", ok, err)
	}
	wrong := proof
	wrong.LocalImage.EngineID = "another-engine"
	wrongRaw, _ := json.Marshal(wrong)
	if ok, err := reopened.CompleteArtifact(ctx, current.BuildKey, current.Claimant, current.Generation, local.ImageID, string(wrongRaw)); err != nil || ok {
		t.Fatalf("foreign Engine candidate published %t %v", ok, err)
	}
	failAck()
	if ok, err := reopened.CompleteArtifact(ctx, current.BuildKey, current.Claimant, current.Generation, local.ImageID, string(encoded)); err != nil || !ok {
		t.Fatalf("completion lost ACK %t %v", ok, err)
	}
	ready, err := reopened.Artifact(ctx, current.BuildKey)
	if err != nil || ready.Status != tools.ArtifactReady || ready.LocalImage != local {
		t.Fatalf("ready lost identity: %+v %v", ready, err)
	}
	if _, found, err := reopened.ArtifactCleanupCandidate(ctx); err != nil || found {
		t.Fatal("accepted candidate authorized cleanup")
	}
	// A failed new admission only requests verification; the worker owns failure.
	if err := reopened.ReportUnavailable(ctx, current.BuildKey, local); err != nil {
		t.Fatal(err)
	}
	requested, found, err := reopened.ArtifactVerificationCandidate(ctx)
	if err != nil || !found {
		t.Fatal(err)
	}
	failure := &tools.Failure{Class: tools.FailureConfiguration, Code: "artifact_image_missing", Stage: "local_image_verification", Message: "Prepare this profile again", OccurredAt: time.Now()}
	if ok, err := reopened.FinishArtifactVerification(ctx, requested, failure); err != nil || !ok {
		t.Fatal(err)
	}
	_, err = reopened.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": current.BuildKey}, bson.M{"$set": bson.M{"updated_at": time.Now().Add(-tools.ArtifactRetryCooldown - time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.RetryArtifact(ctx, current.BuildKey, current.Generation, "new-preparation-explicit", 2); !errors.Is(err, tools.ErrLegacyImageRetry) {
		t.Fatalf("missing retained image was approved for legacy preparation: %v", err)
	}
	if ready.LocalImage != local {
		t.Fatal("verification rewrote the original frozen identity")
	}
	t.Log("local-artifact-mongo-recovery: PASS; actual Mongo committed lost ACK for intent/candidate/publication; takeover fences engine and generation; durable budget and frozen identity retained; missing admission verification + legacy Retry refusal")
}

// These checks use independent Store clients and real Mongo CAS. Expiring only
// the fixture's reservation models a replacement worker after a crash without
// sleeping through production deadlines or resetting durable attempt counters.
func TestLocalArtifactVerificationDurableRecovery(t *testing.T) {
	s, ctx, uri := catalogIntegrationStore(t)
	replacement, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close(context.Background())
	local := localTestImage("sha256:" + strings.Repeat("d", 64))
	seed := func(name string) tools.Artifact {
		t.Helper()
		a := toolWorkerCrashArtifact(name)
		a.Status, a.Generation, a.LocalImage, a.Image = tools.ArtifactReady, 1, local, local.ImageID
		a.UpdatedAt = time.Now().UTC()
		if _, err := s.database.Collection(ToolArtifactsCollection).InsertOne(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := s.ReportUnavailable(ctx, a.BuildKey, local); err != nil {
			t.Fatal(err)
		}
		return a
	}
	claim := func(client *Store) tools.Artifact {
		t.Helper()
		a, found, err := client.ArtifactVerificationCandidate(ctx)
		if err != nil || !found {
			t.Fatalf("verification claim: found=%t err=%v", found, err)
		}
		return a
	}
	expire := func(a tools.Artifact) {
		t.Helper()
		_, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": a.BuildKey}, bson.M{"$set": bson.M{"verification_next_attempt_at": time.Unix(0, 0)}})
		if err != nil {
			t.Fatal(err)
		}
	}
	finish := func(client *Store, a tools.Artifact, failure *tools.Failure, want bool) {
		t.Helper()
		ok, err := client.FinishArtifactVerification(ctx, a, failure)
		if err != nil || ok != want {
			t.Fatalf("finish verification: applied=%t want=%t err=%v", ok, want, err)
		}
	}
	read := func(a tools.Artifact) tools.Artifact {
		t.Helper()
		current, err := replacement.Artifact(ctx, a.BuildKey)
		if err != nil {
			t.Fatal(err)
		}
		return current
	}
	transient := &tools.Failure{Class: tools.FailureInfrastructure, Code: "engine_unavailable", Stage: "local_image_verification", Message: "Docker temporarily unavailable", OccurredAt: time.Now()}
	missing := &tools.Failure{Class: tools.FailureConfiguration, Code: "artifact_image_missing", Stage: "local_image_verification", Message: "Image missing", OccurredAt: time.Now()}
	t.Run("durable_budget_backoff_and_late_results", func(t *testing.T) {
		original := seed("verification-budget")
		first := claim(s)
		if first.VerificationAttempts != 1 || first.VerificationRevision != 1 {
			t.Fatalf("first reservation %+v", first)
		}
		if _, found, err := replacement.ArtifactVerificationCandidate(ctx); err != nil || found {
			t.Fatalf("parallel reservation: %t %v", found, err)
		}
		finish(s, first, transient, true)
		after := read(first)
		if after.Status != tools.ArtifactReady || !after.VerificationRequested || after.LocalImage != local || after.CleanupPending || after.VerificationNextAttemptAt == nil || !after.VerificationNextAttemptAt.After(time.Now()) {
			t.Fatalf("transient destroyed binding/backoff %+v", after)
		}
		if err := replacement.ReportUnavailable(ctx, first.BuildKey, local); err != nil {
			t.Fatal(err)
		}
		coalesced := read(first)
		if coalesced.VerificationAttempts != after.VerificationAttempts || coalesced.VerificationRevision != after.VerificationRevision || !coalesced.VerificationNextAttemptAt.Equal(*after.VerificationNextAttemptAt) {
			t.Fatal("repeated admission reset verification budget")
		}
		expire(first)
		second := claim(replacement)
		if second.VerificationAttempts != 2 {
			t.Fatal("replacement reset attempts")
		}
		finish(s, first, missing, false)
		// The replacement crashes after reservation: another client must spend the
		// third attempt, rather than resetting the budget or revoking an unknown image.
		expire(second)
		third := claim(s)
		if third.VerificationAttempts != 3 {
			t.Fatal("crash reset budget")
		}
		finish(replacement, second, nil, false)
		finish(s, third, transient, true)
		cooled := read(third)
		if cooled.Status != tools.ArtifactReady || !cooled.VerificationRequested || cooled.CleanupPending ||
			cooled.LocalImage != local || cooled.LastFailure == nil || cooled.LastFailure.Code != transient.Code ||
			cooled.VerificationAttempts != 0 || cooled.VerificationRevision != third.VerificationRevision+1 ||
			cooled.VerificationNextAttemptAt == nil || !cooled.VerificationNextAttemptAt.After(time.Now()) {
			t.Fatalf("exhaustion revoked Ready or reset the budget without a cooldown: %+v", cooled)
		}
		if _, found, err := replacement.ArtifactVerificationCandidate(ctx); err != nil || found {
			t.Fatalf("unbounded verification: %t %v", found, err)
		}
		expire(cooled)
		recovered := claim(replacement)
		if recovered.VerificationAttempts != first.VerificationAttempts || recovered.VerificationRevision == first.VerificationRevision {
			t.Fatalf("restarted verifier reused the old fence: %+v", recovered)
		}
		finish(s, first, missing, false)
		finish(s, third, missing, false)
		finish(replacement, recovered, nil, true)
		ready := read(original)
		if ready.Status != tools.ArtifactReady || ready.VerificationRequested || ready.LocalImage != local {
			t.Fatalf("successful observation after cooldown did not preserve Ready: %+v", ready)
		}
	})
	t.Run("new_request_fences_previous_success_and_same_attempt_number", func(t *testing.T) {
		original := seed("verification-epoch")
		first := claim(s)
		finish(s, first, nil, true)
		if err := replacement.ReportUnavailable(ctx, original.BuildKey, local); err != nil {
			t.Fatal(err)
		}
		next := claim(replacement)
		if next.VerificationRevision != first.VerificationRevision+1 || next.VerificationAttempts != 1 {
			t.Fatalf("new request epoch %+v", next)
		}
		finish(s, first, missing, false)
		finish(replacement, next, nil, true)
		ready := read(next)
		if ready.Status != tools.ArtifactReady || ready.VerificationRequested || ready.LocalImage != local || ready.VerificationNextAttemptAt != nil {
			t.Fatalf("restored verification %+v", ready)
		}
	})

	t.Run("optional_zero_epoch_can_complete", func(t *testing.T) {
		original := seed("verification-zero-epoch")
		// The optional BSON counter has the same zero value whether omitted or
		// explicitly stored. Reserving it must preserve that value for the CAS.
		if _, err := s.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": original.BuildKey}, bson.M{"$unset": bson.M{"verification_revision": ""}}); err != nil {
			t.Fatal(err)
		}
		reserved := claim(replacement)
		if reserved.VerificationRevision != 0 {
			t.Fatal("optional counter changed request epoch")
		}
		finish(replacement, reserved, nil, true)
		completed := read(reserved)
		if completed.VerificationRequested || completed.Status != tools.ArtifactReady || completed.LocalImage != local {
			t.Fatalf("zero epoch cannot complete %+v", completed)
		}
	})
	t.Run("lost_reservation_ack_keeps_spent_attempt", func(t *testing.T) {
		original := seed("verification-lost-ack")
		t.Cleanup(func() {
			_ = s.client.Database("admin").RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
		})
		err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{"failCommands": bson.A{"findAndModify"}, "writeConcernError": bson.M{"code": 64, "errmsg": "verification reservation committed lost ACK fixture"}}}}).Err()
		if err != nil {
			t.Fatal(err)
		}
		if _, found, err := s.ArtifactVerificationCandidate(ctx); err == nil || found {
			t.Fatalf("lost ACK authorized dispatch: found=%t err=%v", found, err)
		}
		stored := read(original)
		if stored.VerificationAttempts != 1 || stored.VerificationNextAttemptAt == nil || !stored.VerificationNextAttemptAt.After(time.Now()) {
			t.Fatalf("lost ACK lost durable reservation %+v", stored)
		}
		if _, found, err := replacement.ArtifactVerificationCandidate(ctx); err != nil || found {
			t.Fatalf("lost ACK caused concurrent dispatch: %t %v", found, err)
		}
		expire(stored)
		recovered := claim(replacement)
		if recovered.VerificationAttempts != 2 {
			t.Fatal("lost ACK reset spent budget")
		}
		finish(replacement, recovered, nil, true)
	})
	t.Log("local-artifact-verification-recovery: PASS; real Mongo replacement/crash budget; bounded reservation and backoff; repeated admission coalesced; late attempts and request epochs fenced; immutable Ready binding across cooldown")
}

func TestReportedMissingImageVerificationFencesReplacement(t *testing.T) {
	store, ctx, uri := catalogIntegrationStore(t)
	replacement, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replacement.Close(context.Background()) })
	doc := toolWorkerCrashArtifact("missing-image-handoff")
	doc.Tool, doc.RecipeRevision, doc.Status, doc.Generation = "codex", tools.CurrentRecipeRevision, tools.ArtifactReady, 1
	doc.LocalImage = localTestImage("sha256:" + strings.Repeat("a", 64))
	doc.Image = doc.LocalImage.ImageID
	doc.CapabilityRetryPending = true
	if _, err := store.database.Collection(ToolArtifactsCollection).InsertOne(ctx, doc); err != nil {
		t.Fatal(err)
	}
	lease := time.Now().Add(time.Minute).UTC()
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateByID(ctx, doc.BuildKey,
		bson.M{"$set": bson.M{"capability_retry_lease_expires_at": lease}}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReportUnavailable(ctx, doc.BuildKey, doc.LocalImage); err != nil {
		t.Fatal(err)
	}
	if _, found, err := replacement.ArtifactVerificationCandidate(ctx); err != nil || found {
		t.Fatalf("verification raced an active previous Worker claim: %t %v", found, err)
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateByID(ctx, doc.BuildKey,
		bson.M{"$set": bson.M{"capability_retry_lease_expires_at": time.Unix(0, 0)}}); err != nil {
		t.Fatal(err)
	}
	reserved, found, err := replacement.ArtifactVerificationCandidate(ctx)
	if err != nil || !found || reserved.VerificationRevision != 1 || reserved.VerificationAttempts != 1 {
		t.Fatalf("replacement could not resume the coalesced request: %#v %t %v", reserved, found, err)
	}
	mismatch := &tools.Failure{Class: tools.FailureConfiguration, Code: "artifact_engine_mismatch", Stage: "local_image_verification", Message: "Another Engine"}
	if applied, err := replacement.FinishArtifactVerification(ctx, reserved, mismatch); err != nil || !applied {
		t.Fatalf("foreign Engine observation: %t %v", applied, err)
	}
	missing := &tools.Failure{Class: tools.FailureConfiguration, Code: "artifact_image_missing", Stage: "local_image_verification", Message: "Image missing"}
	if applied, err := replacement.FinishArtifactVerification(ctx, reserved, missing); err != nil || applied {
		t.Fatalf("a completed reservation was usable during backoff: %t %v", applied, err)
	}
	ready := readArtifact(t, store, doc.BuildKey)
	if ready.Status != tools.ArtifactReady || ready.LocalImage != doc.LocalImage || !ready.VerificationRequested {
		t.Fatalf("foreign Engine revoked published image: %+v", ready)
	}
	if _, err := store.database.Collection(ToolArtifactsCollection).UpdateOne(ctx, bson.M{"_id": doc.BuildKey}, bson.M{"$set": bson.M{"verification_next_attempt_at": time.Unix(0, 0)}}); err != nil {
		t.Fatal(err)
	}
	next, found, err := store.ArtifactVerificationCandidate(ctx)
	if err != nil || !found || next.VerificationAttempts != 2 {
		t.Fatalf("retry verification: found=%t %v", found, err)
	}
	if applied, err := replacement.FinishArtifactVerification(ctx, reserved, missing); err != nil || applied {
		t.Fatalf("late verifier revoked the live reservation: %t %v", applied, err)
	}
	if applied, err := store.FinishArtifactVerification(ctx, next, missing); err != nil || !applied {
		t.Fatalf("confirmed absence: %t %v", applied, err)
	}
	released := readArtifact(t, replacement, doc.BuildKey)
	if !released.Evicted() || released.Eviction.Reason != "image_missing" || released.LocalImage != (artifact.LocalImage{}) ||
		released.Image != "" || released.Evidence != "" || released.CleanupPending || released.CapabilityRetryPending ||
		released.VerificationRequested {
		t.Fatalf("missing image did not release exactly the frozen artifact: %+v", released)
	}
}
