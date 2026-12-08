package installation

import (
	"context"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type slowQuotaRuntime struct {
	*budgetRuntime
	stalled       map[string]bool
	openedHealthy int
}

func (r *slowQuotaRuntime) OpenAgent(ctx context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.stalled[s.SessionID] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r.openedHealthy++
	return r.budgetRuntime.OpenAgent(ctx, s)
}
func TestUnreachableNeighborsCannotStarveHealthyQuotaOwner(t *testing.T) {
	b, _, rt, source := budgetFixture(t)
	b.initial = DefaultExecutionOutputStorageLimit
	ids := []string{"a-stalled", "b-stalled", "c-stalled", "d-stalled", "z-healthy"}
	for _, id := range ids {
		source[id] = session.Record{ID: id, OwnerID: "owner", RuntimeIncarnation: "runtime"}
		rt.owners[id] = "owner"
		rt.usages[id] = OutputUsage{OwnerID: "owner"}
		if err := b.Ensure(t.Context(), "owner", id); err != nil {
			t.Fatal(err)
		}
	}
	slow := &slowQuotaRuntime{budgetRuntime: rt, stalled: map[string]bool{}}
	for _, id := range ids[:4] {
		slow.stalled[id] = true
	}
	b.runtime = slow
	for n := 1; n <= 2; n++ {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := b.Ensure(ctx, "owner", "z-healthy")
		cancel()
		p, _ := b.View(t.Context(), "owner")
		t.Logf("attempt=%d error=%v healthy_bridges=%d healthy_grant=%d total_charged=%d user_limit=%d", n, err, slow.openedHealthy, p.Grants["z-healthy"].Bytes, charged(p), p.Requested)
		if err != nil {
			t.Errorf("existing healthy Sandbox rejected despite valid grant and free quota: %v", err)
		}
	}
	if slow.openedHealthy == 0 {
		t.Fatal("target grant was not fenced against its runtime")
	}
	p, _ := b.View(t.Context(), "owner")
	if charged(p) != 5*OutputAllocationUnit {
		t.Fatal("unavailable neighbors lost their charged allocations")
	}
	// A new target can use free owner budget without querying unavailable grants.
	source["new"] = session.Record{ID: "new", OwnerID: "owner", RuntimeIncarnation: "runtime"}
	rt.owners["new"] = "owner"
	rt.usages["new"] = OutputUsage{OwnerID: "owner"}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := b.Ensure(ctx, "owner", "new"); err != nil {
		t.Fatal(err)
	}
	p, _ = b.View(t.Context(), "owner")
	if charged(p) != 6*OutputAllocationUnit {
		t.Fatal("new allocation did not preserve unknown charges")
	}
}

func TestBackgroundQuotaScanAdvancesPastUnavailablePrefix(t *testing.T) {
	b, _, rt, source := budgetFixture(t)
	b.initial = DefaultExecutionOutputStorageLimit
	ids := []string{"a-stalled", "b-stalled", "c-stalled", "d-stalled", "z-healthy"}
	for _, id := range ids {
		source[id] = session.Record{ID: id, OwnerID: "owner", RuntimeIncarnation: "runtime"}
		rt.owners[id] = "owner"
		rt.usages[id] = OutputUsage{OwnerID: "owner"}
		if err := b.Ensure(t.Context(), "owner", id); err != nil {
			t.Fatal(err)
		}
	}
	slow := &slowQuotaRuntime{budgetRuntime: rt, stalled: map[string]bool{}}
	for _, id := range ids[:4] {
		slow.stalled[id] = true
	}
	b.runtime = slow
	for range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_ = b.Reconcile(ctx, "owner")
		cancel()
	}
	if slow.openedHealthy == 0 {
		t.Fatal("repeated reconciliation never reached the healthy neighbor")
	}
	p, err := b.View(t.Context(), "owner")
	if err != nil || charged(p) != 5*OutputAllocationUnit {
		t.Fatalf("unavailable grants were lost: %v %+v", err, p)
	}
}
