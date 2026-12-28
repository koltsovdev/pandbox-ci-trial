package session

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

func markRelease(fingerprint string, services ...environment.Service) *environment.Resolution {
	return &environment.Resolution{EnvironmentFingerprint: fingerprint, Services: services}
}

func markRecord(release *environment.Resolution, profileID string, created time.Time, steps ...FrozenServiceStep) Record {
	record := Record{ID: created.Format(time.RFC3339Nano), ProfileID: profileID, ReleaseID: release.ReleaseID(), CreatedAt: created, Environment: release, Status: StateReady}
	record.Lifecycle.Provision.Spec.ServiceSteps = steps
	return record
}

func exitedStep(id string, code int, at time.Time) FrozenServiceStep {
	return FrozenServiceStep{ID: id, Health: "degraded", StartFailure: &ServiceStartFailure{Stage: ServiceExited, ReasonCode: "service_exited", ExitCode: &code, Message: "exited", At: at}}
}

func startedStep(id string, at time.Time) FrozenServiceStep {
	return FrozenServiceStep{ID: id, Ready: true, Health: "ready", StartedAt: &at}
}

func TestServiceStartMarksObserveLaunchesOfTheSameRelease(t *testing.T) {
	base := time.Date(2026, 12, 7, 4, 0, 0, 0, time.UTC)
	mongo := environment.Service{ID: "mongo", Version: "8.0.29", Image: "mongo@sha256:8029", MongoMode: "replica_set"}
	redis := environment.Service{ID: "redis", Version: "7.4.6", Image: "redis@sha256:746"}
	release := markRelease("edited", mongo, redis)
	older := markRelease("before-edit", mongo, redis)
	statuses := []environment.ServiceImageStatus{{ID: "mongo", Version: "8.0.29", Image: mongo.Image, State: "available"}, {ID: "redis", Version: "7.4.6", Image: redis.Image, State: "available"}}
	otherMode := mongo
	otherMode.MongoMode = "standalone"

	marked := MarkServiceStarts(statuses, "profile", release, nil)
	for _, status := range marked {
		if status.LastStart == nil || status.LastStart.Outcome != ServiceStartNotChecked || status.LastStart.At != nil {
			t.Fatalf("before any launch %s = %+v", status.ID, status.LastStart)
		}
	}
	if statuses[0].LastStart != nil {
		t.Fatal("the projection changed its input")
	}

	records := []Record{
		markRecord(release, "profile", base, exitedStep("mongo", 1, base.Add(time.Minute)), startedStep("redis", base.Add(time.Minute))),
		// Still starting: no outcome yet.
		markRecord(release, "profile", base.Add(2*time.Minute), FrozenServiceStep{ID: "mongo"}, FrozenServiceStep{ID: "redis"}),
		// An older release finishing late does not mark the edited profile.
		markRecord(older, "profile", base.Add(3*time.Minute), startedStep("mongo", base.Add(9*time.Minute)), exitedStep("redis", 1, base.Add(9*time.Minute))),
		// Another profile with the same release content does not either.
		markRecord(release, "another", base.Add(3*time.Minute), startedStep("mongo", base.Add(9*time.Minute))),
	}
	// The same release run with another mode is not this service.
	moded := markRecord(release, "profile", base.Add(4*time.Minute), startedStep("mongo", base.Add(9*time.Minute)))
	moded.Environment = markRelease("edited", otherMode, redis)
	records = append(records, moded)

	marked = MarkServiceStarts(statuses, "profile", release, records)
	mongoMark, redisMark := marked[0].LastStart, marked[1].LastStart
	if mongoMark.Outcome != ServiceStartFailed || mongoMark.Stage != ServiceExited || mongoMark.ExitCode == nil || *mongoMark.ExitCode != 1 || !mongoMark.At.Equal(base.Add(time.Minute)) {
		t.Fatalf("mongo mark = %+v", mongoMark)
	}
	if redisMark.Outcome != ServiceStartStarted || !redisMark.At.Equal(base.Add(time.Minute)) {
		t.Fatalf("redis mark = %+v", redisMark)
	}

	// The latest launch wins, whichever sandbox it came from.
	records = append(records, markRecord(release, "profile", base.Add(5*time.Minute), startedStep("mongo", base.Add(6*time.Minute))))
	if mark := MarkServiceStarts(statuses, "profile", release, records)[0].LastStart; mark.Outcome != ServiceStartStarted || !mark.At.Equal(base.Add(6*time.Minute)) {
		t.Fatalf("after a later start: %+v", mark)
	}

	// Only a sandbox where Retry is open now marks the service: the notice
	// sends the viewer to that Retry. A sandbox still starting, closing,
	// failed, incompatible, deleting, deleted or with a deletion requested or
	// running marks nothing.
	closed := map[string]func(*Record){}
	for _, status := range []State{StateProvisioning, StateCheckingClose, StateFailed, StateIncompatible, StateDeleting, StateDeleted} {
		closed[string(status)] = func(record *Record) { record.Status = status }
	}
	closed["ready, deletion requested"] = func(record *Record) {
		record.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete", RequestedAt: base.Add(9 * time.Minute)}
	}
	closed["ready, deletion running"] = func(record *Record) { record.Lifecycle.Delete = &DeleteLifecycle{OperationID: "delete"} }
	for name, close := range closed {
		gone := markRecord(release, "profile", base.Add(7*time.Minute), exitedStep("mongo", 2, base.Add(8*time.Minute)))
		close(&gone)
		if mark := MarkServiceStarts(statuses, "profile", release, append(records, gone))[0].LastStart; mark.Outcome != ServiceStartStarted || !mark.At.Equal(base.Add(6*time.Minute)) {
			t.Fatalf("a %s sandbox marked the service: %+v", name, mark)
		}
		if serviceRetryOpen(gone) {
			t.Fatalf("Retry is open in a %s sandbox", name)
		}
	}
	kept := markRecord(release, "profile", base.Add(7*time.Minute), exitedStep("mongo", 2, base.Add(8*time.Minute)))
	if mark := MarkServiceStarts(statuses, "profile", release, append(records, kept))[0].LastStart; mark.Outcome != ServiceStartFailed || mark.ExitCode == nil || *mark.ExitCode != 2 || !serviceRetryOpen(kept) {
		t.Fatalf("the ready sandbox did not mark the service: %+v", mark)
	}

	// A service image this release does not hold is never checked.
	stale := []environment.ServiceImageStatus{{ID: "mongo", Version: "8.0.28", Image: "mongo@sha256:8028", State: "available"}}
	if mark := MarkServiceStarts(stale, "profile", release, records)[0].LastStart; mark.Outcome != ServiceStartNotChecked {
		t.Fatalf("another digest: %+v", mark)
	}
}
