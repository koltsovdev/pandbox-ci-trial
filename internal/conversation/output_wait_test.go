package conversation

import (
	"errors"
	"fmt"
	"testing"

	"github.com/koltsovdev/pandbox/internal/execution"
)

var errNoOutputSpace = fmt.Errorf("%w: the limit is full", execution.ErrOutputNotAdmitted)

// A first Codex start refused for want of output space stored nothing: it is
// repeated as it is, and the process it then gets is kept.
func TestStartWithoutOutputSpaceKeepsItsProcess(t *testing.T) {
	h := codexPeerPair(t, func(f *fakeExecutions) { f.createRefusal = errNoOutputSpace })
	id := h.partnerMessage("r1", "first")
	h.eventually("waiting", func() bool { return h.storedParticipant(Peer).Wait != nil })
	before := h.storedParticipant(Peer)
	if before.Wait.Cause != waitCapacity {
		t.Fatalf("waits for %q, want %q", before.Wait.Cause, waitCapacity)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("delivered", func() bool { return h.deliveredMessage(id) == 1 })
	after := h.storedParticipant(Peer)
	processes := h.codexExecutions()
	if len(processes) != 1 || h.ended(processes...) || after.Generation != before.Generation || len(after.Retiring) != 0 || len(after.Restarts) != 0 || after.Wait != nil {
		t.Fatalf("processes %v, generation %d then %d, retiring %v, restarts %v, wait %+v", processes, before.Generation, after.Generation, after.Retiring, after.Restarts, after.Wait)
	}
}

// Without space now, nothing is known of an earlier Create whose answer was
// lost: its start stays of unknown outcome, and a Stop waits for it.
func TestMissingOutputSpaceResolvesNoUnknownStart(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = errors.New("the answer was lost") })
	h.executions.end(h.executionOf(Primary), 1)
	h.eventually("unresolved", func() bool { w := h.storedParticipant(Primary).Wait; return w != nil && w.Cause == waitUnresolved })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = errNoOutputSpace })
	h.housekeep(1)
	h.eventually("no space", func() bool { return h.storedParticipant(Primary).Wait.Cause == waitCapacity })
	if _, err := h.service.Stop(t.Context(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.housekeep(2)
	if stored := h.stored(); stored.Status == StatusStopped || len(stored.View(Primary).StartArgv) == 0 {
		t.Fatalf("a refused replay resolved the start: %s", stored.Status)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.createRefusal = nil })
	h.housekeep(1)
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped })
}
