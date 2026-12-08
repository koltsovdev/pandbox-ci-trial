package conversation

import (
	"context"
	"testing"
	"time"
)

// An ended conversation whose only unfinished storage
// is an operation outcome not archived yet keeps being run until it is
// archived: by the same Manager, and after a restart by the next one.
func TestEndedConversationWithAnUnarchivedOperationIsRecovered(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same Manager", true: "after a restart"}[restart], func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			o, err := h.cancel("c1", Primary, "")
			if err != nil || o.State != OperationNoop {
				t.Fatalf("cancel = %+v %v", o, err)
			}
			failures := 2
			if restart {
				failures = 1 << 20 // until the restart
			}
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOperationOutcomes = failures })
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			h.eventually("stopped with the outcome unarchived", func() bool {
				stored := h.stored()
				return stored.Status.Terminal() && len(stored.FinishedOperations) == 1 && len(stored.Finished) == 0 && len(stored.Outbox) == 0
			})
			if restart {
				h.service.Close()
				h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failOperationOutcomes = 0 })
				h.service = h.newService()
				if err := h.service.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			h.eventually("archived and settled", func() bool {
				if r := h.runner(); r != nil {
					h.clock.Add(time.Minute)
					_ = r.call(context.Background(), func() error { r.housekeeping(); return nil }) // it retries the archive
				}
				stored := h.stored()
				return len(stored.FinishedOperations) == 0 && stored.Settled()
			})
			archived, err := h.repo.OperationOutcome(context.Background(), h.pair.ID, o.ID)
			if err != nil || archived.State != OperationNoop {
				t.Fatalf("archived = %+v %v", archived, err)
			}
			if again, err := h.cancel("c1", Primary, ""); err != nil || again.ID != o.ID {
				t.Fatalf("the key after the end = %+v %v", again, err)
			}
		})
	}
}
