package installation

import (
	"encoding/json"
	"io"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func requireOutputUsage(t *testing.T, b *OutputBudget, repo *budgetRepository, known bool, retained int64) OutputPolicy {
	t.Helper()
	p, err := b.View(t.Context(), "owner")
	if err != nil || p.UsageKnown != known || p.Retained != retained {
		t.Fatalf("view usage = %t, %d, err=%v; want %t, %d", p.UsageKnown, p.Retained, err, known, retained)
	}
	if (p.UsageObservedAt != nil) != (known && len(p.Grants) > 0) {
		t.Fatalf("unexpected measurement time for usage = %t, grants = %d: %v", known, len(p.Grants), p.UsageObservedAt)
	}
	if stored := repo.policies["owner"]; stored.UsageKnown != known || stored.Retained != retained {
		t.Fatalf("stored usage = %t, %d; want %t, %d", stored.UsageKnown, stored.Retained, known, retained)
	}
	return p
}

func TestOutputBudgetPreservesUsageAcrossPartialPasses(t *testing.T) {
	b, repo, runtime, source := budgetFixture(t)
	for _, id := range []string{"a", "b"} {
		if err := b.Ensure(t.Context(), "owner", id); err != nil {
			t.Fatal(err)
		}
		usage := runtime.usages[id]
		usage.Retained = 200
		runtime.usages[id] = usage
	}
	if err := b.Reconcile(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	requireOutputUsage(t, b, repo, true, 400)
	oldest := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	repo.policies["owner"].Grants["b"].Observation.ObservedAt = oldest

	// A new manager starts with the persisted grants and admits a single sandbox.
	b = &OutputBudget{authority: t.Context(), repository: repo, sessions: source, runtime: runtime, initial: b.initial}
	runtime.inspect = func(id string, usage OutputUsage) (OutputUsage, error) {
		if id != "a" {
			t.Fatalf("admission inspected neighbour %q", id)
		}
		usage.Retained = 300
		return usage, nil
	}
	if err := b.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
	p := requireOutputUsage(t, b, repo, true, 500)
	if !p.UsageObservedAt.Equal(oldest) || !p.Grants["a"].Observation.ObservedAt.After(oldest) {
		t.Fatalf("admission changed the older neighbour's observation: %+v", p)
	}

	runtime.inspect = nil
	runtime.unreachable["b"] = true
	if err := b.Reconcile(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	p = requireOutputUsage(t, b, repo, true, 400)
	if !p.UsageObservedAt.Equal(oldest) {
		t.Fatal("failed inspection changed the oldest measurement")
	}

	deleted := source["b"]
	deleted.Status = session.StateDeleted
	source["b"] = deleted
	if err := b.Reconcile(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	p = requireOutputUsage(t, b, repo, true, 200)
	if _, present := p.Grants["b"]; present {
		t.Fatal("deleted sandbox still has a grant")
	}
	if !p.UsageObservedAt.Equal(p.Grants["a"].Observation.ObservedAt) || !p.UsageObservedAt.After(oldest) {
		t.Fatal("deleted grant still determines the usage measurement time")
	}
}

func TestOutputBudgetNewUnobservedGrantMakesUsageUnknown(t *testing.T) {
	b, repo, runtime, _ := budgetFixture(t)
	if err := b.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
	requireOutputUsage(t, b, repo, true, 0)

	runtime.unreachable["b"] = true
	if err := b.Ensure(t.Context(), "owner", "b"); err == nil {
		t.Fatal("admitted an unreachable sandbox")
	}
	p := requireOutputUsage(t, b, repo, false, 0)
	if grant, present := p.Grants["b"]; !present || grant.Observation != nil {
		t.Fatalf("expected an unobserved grant, got %+v", grant)
	}
}

func TestOutputBudgetRejectsInvalidObservationsAtEachInspect(t *testing.T) {
	for _, site := range []string{"walk", "contraction", "final"} {
		for _, invalid := range []struct {
			name   string
			change func(*OutputUsage)
		}{
			{"allocation mismatch", func(u *OutputUsage) { u.Allocated++ }},
			{"capture failure", func(u *OutputUsage) { u.Failure = "EIO" }},
		} {
			t.Run(site+"/"+invalid.name, func(t *testing.T) {
				b, repo, runtime, _ := budgetFixture(t)
				for _, id := range []string{"a", "b"} {
					if err := b.Ensure(t.Context(), "owner", id); err != nil {
						t.Fatal(err)
					}
				}
				if site == "contraction" {
					if _, err := b.Update(t.Context(), "owner", 1, OutputAllocationUnit, anyoneMayWrite); err != nil {
						t.Fatal(err)
					}
				}
				inspects := 0
				runtime.inspect = func(id string, u OutputUsage) (OutputUsage, error) {
					if id != "a" {
						return u, nil
					}
					inspects++
					if site == "contraction" && inspects == 3 {
						return OutputUsage{}, io.EOF
					}
					if (site == "walk" && inspects == 1) || (site != "walk" && inspects == 2) {
						u.Retained = 99
						invalid.change(&u)
					}
					return u, nil
				}
				if err := b.Reconcile(t.Context(), "owner"); err != nil {
					t.Fatal(err)
				}
				p := requireOutputUsage(t, b, repo, site != "contraction", 0)
				wantInspects := map[string]int{"walk": 1, "contraction": 3, "final": 2}
				if inspects != wantInspects[site] || (p.Grants["a"].Observation == nil) != (site == "contraction") {
					t.Fatalf("inspects=%d, grant=%+v", inspects, p.Grants["a"])
				}
			})
		}
	}
}

func TestOutputBudgetAllocationRequiresFreshObservation(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		limit     int64
		ambiguous bool
	}{
		{"growth with failed re-inspect", 2 * OutputAllocationUnit, false},
		{"ambiguous growth", 2 * OutputAllocationUnit, true},
		{"ambiguous same-size reclaim", OutputAllocationUnit, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			b, repo, runtime, _ := budgetFixture(t)
			b.initial = scenario.limit
			if err := b.Ensure(t.Context(), "owner", "a"); err != nil {
				t.Fatal(err)
			}
			requireOutputUsage(t, b, repo, true, 0)
			u := runtime.usages["a"]
			u.Retained, u.Oldest = u.Allocated, 1
			runtime.usages["a"] = u
			if scenario.ambiguous {
				// The manager sees a generic failure and cannot tell whether it applied.
				runtime.rejectAllocation = "runtime_error"
			}
			inspects := 0
			runtime.inspect = func(_ string, u OutputUsage) (OutputUsage, error) {
				inspects++
				if inspects == 2 && !scenario.ambiguous {
					return OutputUsage{}, io.EOF
				}
				return u, nil
			}
			err := b.Ensure(t.Context(), "owner", "a")
			if !scenario.ambiguous && err == nil {
				t.Fatal("admission succeeded after the final inspect failed")
			}
			p := requireOutputUsage(t, b, repo, false, 0)
			g := p.Grants["a"]
			if inspects != 2 || g.Observation != nil || (g.Pending != nil) != scenario.ambiguous {
				t.Fatalf("inspects=%d, grant=%+v", inspects, g)
			}
			if scenario.ambiguous && runtime.usages["a"].Allocated != g.Bytes {
				t.Fatal("final inspect did not report the old allocation")
			}

			runtime.inspect = nil
			if err := b.Reconcile(t.Context(), "owner"); err != nil {
				t.Fatal(err)
			}
			requireOutputUsage(t, b, repo, true, OutputAllocationUnit)
		})
	}
}

func TestOutputBudgetViewReportsOldestMeasurementOnlyForAKnownNonemptySet(t *testing.T) {
	b, repo, _, _ := budgetFixture(t)
	oldest := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	policy := OutputPolicy{
		OwnerID: "owner", UsageKnown: true, Retained: 25,
		Grants: map[string]OutputGrant{
			"a": {Observation: &OutputObservation{ObservedAt: oldest.Add(time.Minute)}},
			"b": {Observation: &OutputObservation{ObservedAt: oldest}},
			"c": {Observation: &OutputObservation{ObservedAt: oldest.Add(time.Hour)}},
		},
	}
	readView := func() OutputPolicy {
		t.Helper()
		repo.policies["owner"] = policy
		p, err := b.View(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err = json.Unmarshal(body, &fields); err != nil {
			t.Fatal(err)
		}
		if _, present := fields["usage_observed_at"]; present != (p.UsageObservedAt != nil) {
			t.Fatalf("unexpected JSON measurement time: %s", body)
		}
		return p
	}
	p := readView()
	if !p.UsageKnown || p.Retained != 0 || p.UsageObservedAt == nil || !p.UsageObservedAt.Equal(oldest) {
		t.Fatalf("observed zero should have the oldest time: %+v", p)
	}

	policy.Grants["b"] = OutputGrant{Observation: &OutputObservation{Retained: 25, ObservedAt: oldest}, Pending: &OutputAllocation{}}
	if p = readView(); p.UsageKnown || p.Retained != 0 || p.UsageObservedAt != nil {
		t.Fatalf("pending grant contributed usage: %+v", p)
	}

	clear(policy.Grants)
	if p = readView(); !p.UsageKnown || p.Retained != 0 || p.UsageObservedAt != nil {
		t.Fatalf("an empty set should have known zero without a time: %+v", p)
	}
}

func TestOutputBudgetBSONRollbackRebuildsObservations(t *testing.T) {
	type oldGrant struct {
		Sandbox appRuntime.Sandbox `bson:"sandbox"`
		Bytes   int64              `bson:"bytes"`
		Pending *OutputAllocation  `bson:"pending,omitempty"`
	}
	type oldPolicy struct {
		UsageKnown     bool                `bson:"usage_known"`
		OwnerID        string              `bson:"owner_id"`
		Revision       int64               `bson:"revision"`
		LedgerRevision int64               `bson:"ledger_revision"`
		Requested      int64               `bson:"requested"`
		Effective      int64               `bson:"effective"`
		Retained       int64               `bson:"retained"`
		Status         string              `bson:"status"`
		Reason         string              `bson:"reason,omitempty"`
		Grants         map[string]oldGrant `bson:"grants"`
	}
	b, repo, runtime, source := budgetFixture(t)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	policy := OutputPolicy{OwnerID: "owner", Revision: 1, LedgerRevision: 7, Requested: b.initial, Effective: b.initial, Status: "applied",
		Grants: map[string]OutputGrant{
			"a": {Sandbox: source["a"].RuntimeIdentity(), Bytes: OutputAllocationUnit, Observation: &OutputObservation{Retained: 123, ObservedAt: at}},
			"b": {Sandbox: source["b"].RuntimeIdentity(), Bytes: OutputAllocationUnit, Observation: &OutputObservation{ObservedAt: at}},
		}}
	policy.deriveUsage()
	data, err := bson.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip OutputPolicy
	if err = bson.Unmarshal(data, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if zero := roundTrip.Grants["b"].Observation; zero == nil || zero.Retained != 0 || !zero.ObservedAt.Equal(at) {
		t.Fatal("BSON dropped an observed zero or its time")
	}
	var old oldPolicy
	if err = bson.Unmarshal(data, &old); err != nil {
		t.Fatal(err)
	}
	if !old.UsageKnown || old.Retained != 123 || old.Grants["a"].Bytes != OutputAllocationUnit || !sameGrantIdentity(old.Grants["a"].Sandbox, policy.Grants["a"].Sandbox) {
		t.Fatalf("previous policy could not read the new grant: %+v", old)
	}
	for _, empty := range []bool{false, true} {
		if empty {
			clear(old.Grants)
		}
		data, err = bson.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		var restored OutputPolicy
		if err = bson.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		repo.policies["owner"] = restored
		view, err := b.View(t.Context(), "owner")
		if err != nil || view.UsageKnown != empty || view.Retained != 0 || view.UsageObservedAt != nil {
			t.Fatalf("old grants=%d, usage=%t/%d, err=%v", len(old.Grants), view.UsageKnown, view.Retained, err)
		}
		if !empty {
			runtime.usages["a"] = OutputUsage{OwnerID: "owner", Allocated: OutputAllocationUnit, Retained: 25}
			runtime.usages["b"] = OutputUsage{OwnerID: "owner", Allocated: OutputAllocationUnit}
			if err := b.Reconcile(t.Context(), "owner"); err != nil {
				t.Fatal(err)
			}
			requireOutputUsage(t, b, repo, true, 25)
		}
	}
}
