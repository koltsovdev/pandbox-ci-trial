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

func TestQuestionListSignalsStoredAnswerAndDelivery(t *testing.T) {
	rooms, _ := newQuestionRooms(t)
	var mu sync.Mutex
	var states []string
	rooms.service.SetConversationChangeNotifier(func(owner, sandbox string) {
		list, err := rooms.service.Questions(t.Context(), owner)
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if len(list.Open) == 1 && list.Open[0].SessionID == sandbox {
			states = append(states, list.Open[0].State)
		}
		if len(list.Closed) == 1 && list.Closed[0].SessionID == sandbox {
			states = append(states, list.Closed[0].MessageState)
		}
	})
	h := rooms.running("signals")
	h.ask("q")
	if _, err := h.answer("reply", 1, 1, ""); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(states) < 2 || states[0] != QuestionOpen || states[1] != MessageAccepted {
		t.Errorf("signals before returning the answer = %v, want open then accepted", states)
	}
	mu.Unlock()
	h.deliveredCount(1)
	mu.Lock()
	defer mu.Unlock()
	if len(states) == 0 || states[len(states)-1] != MessageDelivered {
		t.Errorf("missing delivery signal: %v", states)
	}
}

func TestQuestionListSignalsOnlyVisibleChanges(t *testing.T) {
	base := Conversation{ID: "room", OwnerID: "owner", SessionID: "sandbox",
		Questions:     []Question{{Number: 1, State: QuestionAnswered, MessageID: "answer"}},
		Inbox:         []InboxEntry{{ID: "answer", State: MessageAccepted}, {ID: "other", State: MessageAccepted}},
		MergeRequests: []MergeRequest{{Number: 2, Stage: MergeOpen, SHA: "old", Pipeline: &MergePipeline{Status: "success"}}, {Number: 3, Stage: MergeChecks}},
	}
	for _, tc := range []struct {
		name   string
		signal bool
		change func(*Conversation)
	}{
		{"answer text", true, func(c *Conversation) { c.Questions[0].Answer = "updated" }},
		{"answer sending", true, func(c *Conversation) { c.Inbox[0].State = MessageSending }},
		{"ordinary message", false, func(c *Conversation) { c.Inbox[1].State = MessageSending }},
		{"activity", false, func(c *Conversation) { c.ActivityAt = time.Now() }},
		{"closed by room", false, func(c *Conversation) {
			c.Questions = append(c.Questions, Question{Number: 4, State: QuestionRoomClosed})
		}},
		{"merge appears", true, func(c *Conversation) { c.MergeRequests[1].Stage = MergeOpen }},
		{"merge leaves", true, func(c *Conversation) { c.MergeRequests[0].Stage = MergeChecks }},
		{"merge host", true, func(c *Conversation) { c.MergeRequests[0].Host = githubHost }},
		{"merge method", true, func(c *Conversation) { c.MergeRequests[0].MergeMethod = "squash" }},
		{"new commit", true, func(c *Conversation) { c.MergeRequests[0].SHA = "new" }},
		{"pipeline", true, func(c *Conversation) {
			c.MergeRequests[0].Pipeline = &MergePipeline{Status: "success", OptionalFailed: 1}
		}},
		{"unchanged pipeline", false, func(c *Conversation) { c.MergeRequests[0].Pipeline = &MergePipeline{Status: "success"} }},
		{"permission", true, func(c *Conversation) { c.MergeRequests[0].CanDecide = true }},
		{"description", true, func(c *Conversation) { c.MergeRequests[0].Done = "new" }},
		{"internal decision", false, func(c *Conversation) { c.MergeRequests[0].Choice = &MergeChoice{} }},
		{"hidden merge", false, func(c *Conversation) { c.MergeRequests[1].SHA = "new" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			service := &Service{}
			service.SetConversationChangeNotifier(func(string, string) { calls++ })
			r := runner{service: service, confirmed: base}
			next := base.Clone()
			tc.change(&next)
			r.confirmStored(next)
			r.confirmStored(next.Clone())
			if (calls == 1) != tc.signal || calls > 1 {
				t.Fatalf("list notifications = %d, want signal = %v", calls, tc.signal)
			}
		})
	}
	finished := base.Clone()
	finished.Inbox = nil
	finished.Finished = []Message{{ID: "answer", State: MessageDelivered}}
	archived := finished.Clone()
	archived.Finished = nil
	if !questionCardsChanged(base, finished) || questionCardsChanged(finished, archived) {
		t.Fatal("only the transition to delivered should notify, not archiving the outcome")
	}
}
