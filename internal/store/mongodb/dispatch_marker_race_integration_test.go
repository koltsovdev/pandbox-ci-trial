//go:build integration

package mongodb

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

type delayedMongoMarkerRepo struct {
	*Store
	fixtureContext context.Context
	markerWins     bool
	releaseMarker  func() session.LifecycleWriteOutcome
}

func (r *delayedMongoMarkerRepo) CommitSessionLifecycle(ctx context.Context, id string, revision, generation int64, operation string, patch session.LifecyclePatch, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	if r.releaseMarker == nil && patch.Lifecycle.Provision.UncertainStep != "" {
		r.releaseMarker = func() session.LifecycleWriteOutcome {
			_, outcome, err := r.Store.CommitSessionLifecycle(r.fixtureContext, id, revision, generation, operation, patch, now)
			if err != nil {
				panic(err)
			}
			return outcome
		}
		return session.Record{}, "", context.DeadlineExceeded
	}
	if r.markerWins && patch.Lifecycle.Provision.NoDispatchProof != nil {
		r.markerWins = false
		r.releaseMarker()
	}
	updated, outcome, err := r.Store.CommitSessionLifecycle(ctx, id, revision, generation, operation, patch, now)
	return delayMongoProofAck(updated, outcome, err)
}

func delayMongoProofAck(updated session.Record, outcome session.LifecycleWriteOutcome, err error) (session.Record, session.LifecycleWriteOutcome, error) {
	if err == nil && outcome == session.LifecycleApplied && updated.Lifecycle.Provision.NoDispatchProof != nil && updated.Lifecycle.Provision.DispatchAttempts == 1 {
		return session.Record{}, "", errors.New("hold controller after first proof persistence")
	}
	return updated, outcome, err
}

func TestMongoLateDispatchMarkerAfterNegativeReadIsFenced(t *testing.T) {
	for _, markerWins := range []bool{false, true} {
		t.Run(map[bool]string{false: "proof_wins", true: "marker_wins"}[markerWins], func(t *testing.T) { assertMongoLateMarker(t, markerWins) })
	}
}

func assertMongoLateMarker(t *testing.T, markerWins bool) {
	t.Helper()
	s, ctx, _ := catalogIntegrationStore(t)
	record := insertNoDispatchRecoveryIntent(t, s, ctx)
	repository := &delayedMongoMarkerRepo{Store: s, fixtureContext: ctx, markerWins: markerWins}
	runtime := &noDispatchRecoveryRuntime{entered: make(chan struct{}), release: make(chan struct{})}
	controller, err := session.NewController(ctx, 1, repository, runtime, runtime, noDispatchRecoveryProvisioner{}, noDispatchRecoveryImages{}, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	_, _ = controller.DriveAccepted(ctx, record.ID)
	if runtime.calls.Load() != 0 || repository.releaseMarker == nil {
		t.Fatal("unacknowledged marker dispatched")
	}
	if !markerWins && repository.releaseMarker() != session.LifecycleConflict {
		t.Fatal("late marker overwrote proof")
	}
	assertMongoProofResumes(t, controller, runtime, record.ID)
}

func assertMongoProofResumes(t *testing.T, controller *session.Controller, runtime *noDispatchRecoveryRuntime, id string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		for range 3 {
			if runtime.calls.Load() != 0 {
				break
			}
			if _, err := controller.DriveAccepted(context.Background(), id); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-runtime.entered:
	case err := <-done:
		t.Fatalf("provider did not resume: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("late marker stranded provisioning")
	}
	close(runtime.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if runtime.calls.Load() != 1 {
		t.Fatal("proof did not authorize exactly one provider call")
	}
}
