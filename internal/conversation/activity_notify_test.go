package conversation

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// A turn moves the conversation's activity while it stays active. The
// workspace sidebar sorts by that activity, so the stored save reports it,
// without the conversation list invalidation of a status change.
func TestATurnReportsItsStoredActivityWithoutInvalidatingTheList(t *testing.T) {
	h := newBareHarness(t)
	request := h.createRequest("claude", "codex")
	type report struct {
		owner, sandbox string
		stored         time.Time
	}
	var mu sync.Mutex
	var changes int
	var reports []report
	h.service.SetConversationChangeNotifier(func(string, string) {
		mu.Lock()
		defer mu.Unlock()
		changes++
	})
	h.service.SetConversationActivityNotifier(func(owner, sandbox string) {
		stored, _ := h.repo.ConversationByIdempotencyKey(t.Context(), owner, request.IdempotencyKey)
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, report{owner, sandbox, stored.ActivityAt})
	})
	h.pair = h.create(request)
	h.startParticipants()
	h.waitAgents(AgentReady, AgentReady)

	h.clock.Add(time.Minute)
	turn := h.clock.Now().Truncate(time.Millisecond)
	mu.Lock()
	changesBefore, seen := changes, len(reports)
	mu.Unlock()
	if _, err := h.send(freshKey(), Primary, "Start the turn"); err != nil {
		t.Fatal(err)
	}
	h.eventually("the turn's activity report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range reports[seen:] {
			if !r.stored.Before(turn) {
				return true
			}
		}
		return false
	})
	mu.Lock()
	defer mu.Unlock()
	for _, r := range reports[seen:] {
		if r.owner != h.pair.OwnerID || r.sandbox != h.pair.SessionID {
			t.Fatalf("activity report = %+v, want %s/%s", r, h.pair.OwnerID, h.pair.SessionID)
		}
	}
	if changes != changesBefore {
		t.Fatalf("the turn invalidated the conversation list %d times", changes-changesBefore)
	}
}

func TestTurnEndInvalidatesWorkingWithTheSameOrderingTime(t *testing.T) {
	h := newBareHarness(t)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdNewTurns = true })
	var summaries, lists atomic.Int64
	h.service.SetConversationActivityNotifier(func(_, _ string) { summaries.Add(1) })
	h.service.SetConversationChangeNotifier(func(_, _ string) { lists.Add(1) })
	request := h.createRequest("codex", "claude")
	request.Peer = nil
	h.pair = h.create(request)
	if _, err := h.send(freshKey(), Primary, "Start a turn"); err != nil {
		t.Fatal(err)
	}
	h.eventually("working", func() bool { return h.snapshot().WorkSummary().Working })
	at, id := h.stored().ActivityAt, h.executionOf(Primary)
	before, beforeLists := summaries.Load(), lists.Load()
	h.completeTurn(id)
	h.eventually("idle and invalidated", func() bool { return !h.snapshot().WorkSummary().Working && summaries.Load() > before })
	if lists.Load() != beforeLists || !h.stored().ActivityAt.Equal(at) || h.executionOf(Primary) != id ||
		h.executions.process(id).record.Status != execution.StateRunning {
		t.Fatal("turn end must refresh only the summary while keeping the same activity time and live execution")
	}
}
