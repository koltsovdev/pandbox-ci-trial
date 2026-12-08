package session

import (
	"context"
	"errors"
	"testing"
	"time"
)

type delayedDispatchMarkerRepo struct {
	*sessionRepo
	markerWins, loseProofAck bool
	releaseMarker            func() LifecycleWriteOutcome
}

func (r *delayedDispatchMarkerRepo) CommitSessionLifecycle(ctx context.Context, id string, revision, generation int64, operation string, patch LifecyclePatch, now time.Time) (Record, LifecycleWriteOutcome, error) {
	if r.releaseMarker == nil && patch.Lifecycle.Provision.UncertainStep != "" {
		r.releaseMarker = func() LifecycleWriteOutcome {
			_, outcome, _ := r.sessionRepo.CommitSessionLifecycle(context.Background(), id, revision, generation, operation, patch, now)
			return outcome
		}
		return Record{}, "", context.DeadlineExceeded
	}
	if r.markerWins && patch.Lifecycle.Provision.NoDispatchProof != nil {
		r.markerWins = false
		r.releaseMarker()
	}
	updated, outcome, err := r.sessionRepo.CommitSessionLifecycle(ctx, id, revision, generation, operation, patch, now)
	return r.resolveProofAck(updated, outcome, err, patch.Lifecycle.Provision.NoDispatchProof != nil)
}

func (r *delayedDispatchMarkerRepo) resolveProofAck(updated Record, outcome LifecycleWriteOutcome, err error, proof bool) (Record, LifecycleWriteOutcome, error) {
	if err == nil && outcome == LifecycleApplied && r.loseProofAck && proof {
		r.loseProofAck = false
		return Record{}, "", errors.New("proof committed but acknowledgement lost")
	}
	return updated, outcome, err
}

func TestLateDispatchMarkerAfterNegativeReadIsFenced(t *testing.T) {
	for _, scenario := range []string{"marker_wins", "proof_wins", "proof_ack_lost"} {
		t.Run(scenario, func(t *testing.T) { assertLateDispatchMarker(t, scenario) })
	}
}

func assertLateDispatchMarker(t *testing.T, scenario string) {
	t.Helper()
	c, repo, runtime, _ := budgetFixture(t)
	faults := &delayedDispatchMarkerRepo{sessionRepo: repo, markerWins: scenario == "marker_wins", loseProofAck: scenario == "proof_ack_lost"}
	c.repository = faults
	_ = c.advance("budget")
	if runtime.networkCalls != 0 || faults.releaseMarker == nil {
		t.Fatal("provider dispatched despite an unacknowledged marker")
	}
	if scenario != "marker_wins" && faults.releaseMarker() != LifecycleConflict {
		t.Fatal("a delayed marker overwrote the fenced no-dispatch proof")
	}
	assertDispatchProofProgress(t, c, repo, runtime)
}

func assertDispatchProofProgress(t *testing.T, c *Controller, repo *sessionRepo, runtime *budgetRuntime) {
	t.Helper()
	for range 2 {
		if repo.records["budget"].Lifecycle.Provision.ServiceNetworkConfirmed {
			break
		}
		if err := c.advance("budget"); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.networkCalls != 1 || !repo.records["budget"].Lifecycle.Provision.ServiceNetworkConfirmed {
		t.Fatalf("late marker stranded the accepted operation: calls=%d provision=%+v", runtime.networkCalls, repo.records["budget"].Lifecycle.Provision)
	}
	if _, retained := c.pendingNoDispatchProof("budget"); retained {
		t.Fatal("confirmed proof remained in the live executor")
	}
}
