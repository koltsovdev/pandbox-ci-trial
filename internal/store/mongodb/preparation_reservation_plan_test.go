package mongodb

import (
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

func TestPreparationPlanKeepsUnknownSolveWhileRecoveringOneBuild(t *testing.T) {
	now := time.Now()
	pool := preparationPool{Slots: []tools.PreparationSlot{
		{Kind: "build", BuildKey: "first", LeaseUntil: now.Add(-time.Second)},
		{Kind: "build", BuildKey: "second", LeaseUntil: now.Add(-time.Second)},
	}}
	candidate := tools.PreparationSlot{Kind: "dispatch", OperationID: "new", StartedAt: now, LeaseUntil: now.Add(time.Minute)}
	slots, selected, admitted := planPreparationReservation(pool, preparationClaims{}, candidate)
	if !admitted || !selected.Recovery || selected.BuildKey != "first" || len(slots) != 2 {
		t.Fatalf("recovery: %+v %+v %v", slots, selected, admitted)
	}
	if slots[0].BuildKey != "second" {
		t.Fatal("unknown Solve was released as ordinary capacity")
	}
}

func TestPreparationPlanRecoversUnresolvedSolveBeforeNewSolve(t *testing.T) {
	now := time.Now()
	expired := now.Add(-time.Second)
	future := now.Add(time.Minute)
	fresh := tools.PreparationSlot{Kind: "build", BuildKey: "fresh", LeaseUntil: expired}
	unresolved := tools.PreparationSlot{Kind: "build", BuildKey: "unresolved", LeaseUntil: expired}
	live := tools.PreparationSlot{Kind: "profile", ProfileID: "profile", LeaseUntil: future}
	claims := preparationClaims{artifacts: []tools.Artifact{
		{BuildKey: fresh.BuildKey, LeaseExpiresAt: &expired},
		{BuildKey: unresolved.BuildKey, LeaseExpiresAt: &expired, Attempt: &tools.MaterializationAttempt{Dispatched: true}},
	}}
	candidate := tools.PreparationSlot{Kind: "dispatch", StartedAt: now, LeaseUntil: future}
	for _, slots := range [][]tools.PreparationSlot{
		{fresh, unresolved}, {unresolved, fresh},
		{live, fresh, unresolved}, {live, unresolved, fresh},
	} {
		_, selected, admitted := planPreparationReservation(preparationPool{Slots: slots}, claims, candidate)
		if !admitted || !selected.Recovery || selected.BuildKey != unresolved.BuildKey {
			t.Fatalf("admission = %v, recovery = %+v, prior slots = %+v", admitted, selected, slots)
		}
	}
}

func TestPreparationPlanCountsUntrackedArtifactAndProfileClaims(t *testing.T) {
	now, future := time.Now(), time.Now().Add(time.Minute)
	claims := preparationClaims{artifacts: []tools.Artifact{{BuildKey: "build", LeaseExpiresAt: &future}}, profiles: []environment.Profile{{ID: "profile"}}}
	candidate := tools.PreparationSlot{StartedAt: now, LeaseUntil: future}
	if _, _, admitted := planPreparationReservation(preparationPool{}, claims, candidate); admitted {
		t.Fatal("untracked live work did not consume capacity")
	}
	pool := preparationPool{Slots: []tools.PreparationSlot{{Kind: "profile", ProfileID: "profile", LeaseUntil: future}}}
	claims.artifacts = nil
	if _, _, admitted := planPreparationReservation(pool, claims, candidate); admitted {
		t.Fatal("tracked profile did not occupy the slot")
	}
}
