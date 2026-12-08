package conversation

import (
	"context"
	"testing"
)

// A Manager that shuts down while it creates a process records no start
// failure: the accepted message is not failed and the participant is not
// unavailable; the next Manager resolves the saved start and delivers it.
func TestManagerShutdownDuringALaunchIsNoStartFailure(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.idleStop()
	block := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.blockCreate = block })
	sent := make(chan struct{})
	go func() {
		_, _ = h.send("k1", Primary, "the work") // the runner creates the process before it answers
		close(sent)
	}()
	h.eventually("starting", func() bool { return h.storedParticipant(Primary).State == AgentStarting })
	h.service.Close()
	<-sent
	stored := h.stored()
	if p := stored.Participant(Primary); p.State == AgentUnavailable || len(stored.Inbox) != 1 || stored.Inbox[0].State != MessageAccepted {
		t.Fatalf("state %s (%s), inbox %+v", p.State, p.StateReason, stored.Inbox)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.blockCreate = nil })
	close(block)
	h.service = h.newService()
	if err := h.service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := stored.Inbox[0].ID
	h.eventually("delivered", func() bool { return h.message(id).State == MessageDelivered })
}
