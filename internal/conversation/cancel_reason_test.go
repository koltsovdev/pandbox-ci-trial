package conversation

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

func (h *harness) cancelReasons() []execution.CancelReason {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	return slices.Clone(h.executions.cancelReasons)
}

func TestIdleStopAndUserStopCancelWithTheirOwnReason(t *testing.T) {
	h := newHarness(t, "claude", "codex")

	h.clock.Add(61 * time.Minute)
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.waitAgents(AgentIdle, AgentIdle)
	if reasons := h.cancelReasons(); !slices.Equal(reasons, []execution.CancelReason{execution.CancelPairIdle, execution.CancelPairIdle}) {
		t.Fatalf("idle stop cancel reasons = %v", reasons)
	}
	if _, err := h.send(freshKey(), Primary, "wake up"); err != nil {
		t.Fatal(err)
	}
	h.eventually("primary resumed", func() bool { return h.snapshot().View(Primary).State.Accepting() })
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
	if reasons := h.cancelReasons(); len(reasons) != 3 || reasons[2] != execution.CancelUserRequested {
		t.Fatalf("user stop cancel reasons = %v", reasons)
	}
}
