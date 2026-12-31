package conversation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// codexRow is one Codex notification of thread.
func codexRow(t *testing.T, method, thread, turn string, item map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"method": method, "params": map[string]any{"threadId": thread, "turnId": turn, "item": item}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

func spawnRow(t *testing.T, thread, call string, children ...string) string {
	return codexRow(t, "item/completed", thread, "turn-1", map[string]any{"type": "collabAgentToolCall", "id": call, "tool": "spawnAgent",
		"status": "completed", "senderThreadId": thread, "receiverThreadIds": children, "prompt": "look"})
}

func resumeRow(t *testing.T, thread, call string, children ...string) string {
	return codexRow(t, "item/completed", thread, "turn-1", map[string]any{"type": "collabAgentToolCall", "id": call, "tool": "resumeAgent",
		"status": "completed", "senderThreadId": thread, "receiverThreadIds": children})
}

func childText(t *testing.T, child, text string) string {
	return codexRow(t, "item/completed", child, "child-turn", map[string]any{"type": "agentMessage", "id": "m-" + text, "text": text})
}

// childTexts are the texts recorded as a child thread's work.
func (h *harness) childTexts(child string) []string {
	var texts []string
	for _, e := range h.eventsOf(EventAgentSubagent) {
		if e.Data["thread_id"] == child && e.Data["kind"] == "text" {
			texts = append(texts, e.Data["text"].(string))
		}
	}
	return texts
}

func (h *harness) pendingLinks(role Role) []SubagentLink { return h.stored().View(role).PendingLinks }

func (h *harness) storedLink(role Role, child string) (SubagentLink, bool) {
	h.repo.mu.Lock()
	defer h.repo.mu.Unlock()
	link, ok := h.repo.links[linkKey(h.pair.ID, role, "codex", "", child)]
	return link, ok
}

// A spawnAgent of the participant's thread links the threads it created:
// the link is saved with the row, stored, then dropped from the state, and
// the child's rows are its work, never the participant's.
func TestSpawnedThreadRowsAreTheSubagentsWork(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "child-1")+childText(t, "child-1", "from the child")+childText(t, "stranger", "not ours"))
	h.eventually("child text recorded", func() bool { return len(h.childTexts("child-1")) == 1 })
	h.eventually("link stored and dropped from the state", func() bool {
		_, ok := h.storedLink(Peer, "child-1")
		return ok && len(h.pendingLinks(Peer)) == 0
	})
	link, _ := h.storedLink(Peer, "child-1")
	if link.ParentThreadID != thread || link.Via != linkSpawn || link.Kind != linkKind || link.ConversationID != h.pair.ID || link.Role != Peer {
		t.Fatalf("link = %+v", link)
	}
	for _, e := range h.eventsOf(EventAgentText) {
		if e.Role == Peer {
			t.Fatalf("a child's text is the participant's: %+v", e.Data)
		}
	}
	if texts := h.childTexts("stranger"); len(texts) != 0 {
		t.Fatalf("a thread without a link was recorded: %q", texts)
	}
	calls := 0
	for _, e := range h.eventsOf(EventAgentSubagent) {
		if e.Data["kind"] == "call" && e.Data["tool"] == "spawnAgent" {
			calls++
			if e.Wire().Data["prompt"] != nil {
				t.Fatalf("the short view keeps the prompt: %+v", e.Wire().Data)
			}
		}
	}
	if calls != 1 {
		t.Fatalf("%d spawn calls recorded", calls)
	}
}

// The three crash boundaries of a link: saved with the row but not stored
// yet, stored but still in the state, stored with its answer lost. Each is
// resolved by repeating the insert by key, and a later Manager finds the
// link of a late child row in the store.
func TestLinkSurvivesEveryCrashBoundary(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault func(m *memoryRepository)
	}{
		{"saved, not stored", func(m *memoryRepository) { m.failLinkInserts = 1000 }},
		{"stored, answer lost", func(m *memoryRepository) { m.lostLinkAcks = 1000 }},
		{"stored, still in the state", func(m *memoryRepository) {
			// Every write after the one with the link fails: the link stays
			// pending in the stored state while the store has it.
			saved := false
			m.failReplace = func(p Conversation) bool {
				if len(p.View(Peer).PendingLinks) > 0 && !saved {
					saved = true
					return false
				}
				return saved
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, "claude", "codex")
			thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
			h.fault(func(m *memoryRepository, _ *fakeExecutions) { c.fault(m) })
			h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "child-1"))
			h.eventually("link saved with its row", func() bool { return len(h.pendingLinks(Peer)) == 1 })
			h.restartAfter(func() {
				h.fault(func(m *memoryRepository, _ *fakeExecutions) {
					m.failLinkInserts, m.lostLinkAcks, m.failReplace = 0, 0, nil
				})
			})
			h.tick(housekeepingPeriod)
			h.eventually("link stored and dropped from the state", func() bool {
				_, ok := h.storedLink(Peer, "child-1")
				return ok && len(h.pendingLinks(Peer)) == 0
			})
			// A late row of the child, after another restart (empty cache).
			h.restart()
			h.executions.push(h.executionOf(Peer), "stdout", childText(t, "child-1", "late"))
			h.eventually("late child row recorded", func() bool { return len(h.childTexts("child-1")) == 1 })
			if n := len(h.eventsOf(EventAgentSubagent)); n != 2 {
				t.Fatalf("%d subagent events, want the call and the text", n)
			}
		})
	}
}

// The cache is bounded: a link it no longer holds is read from the store.
func TestEvictedLinkIsReadFromTheStore(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	h.onRunner(func(r *runner) { r.service.links = newLinkCache(1) })
	h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "child-1")+spawnRow(t, thread, "call-2", "child-2"))
	h.eventually("links stored", func() bool {
		_, one := h.storedLink(Peer, "child-1")
		_, two := h.storedLink(Peer, "child-2")
		return one && two && len(h.pendingLinks(Peer)) == 0
	})
	h.repo.mu.Lock()
	before := h.repo.linkLookups
	h.repo.mu.Unlock()
	// The cache holds the second link only: the first is read again.
	h.executions.push(id, "stdout", childText(t, "child-1", "first child")+childText(t, "child-1", "again"))
	h.eventually("evicted child recorded", func() bool { return len(h.childTexts("child-1")) == 2 })
	h.repo.mu.Lock()
	after := h.repo.linkLookups
	h.repo.mu.Unlock()
	if after-before != 1 {
		t.Fatalf("%d store lookups, want one for the evicted link (then cached)", after-before)
	}
}

// A store failure is not a foreign row: the row waits, the cursor stays
// before it, and once the store answers it is applied after the rows
// before it and before the rows after it.
func TestLinkLookupFailureHoldsTheRow(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "child-1"))
	h.eventually("link stored", func() bool { return len(h.pendingLinks(Peer)) == 0 && len(h.eventsOf(EventAgentSubagent)) == 1 })
	h.restart() // the cache is empty
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failLinkLookups = 2 })
	id = h.executionOf(Peer)
	h.executions.push(id, "stdout", childText(t, "child-1", "one")+childText(t, "child-1", "two"))
	h.eventually("both rows applied once the store answers", func() bool { return len(h.childTexts("child-1")) == 2 })
	if texts := h.childTexts("child-1"); texts[0] != "one" || texts[1] != "two" {
		t.Fatalf("texts = %q", texts)
	}
	h.repo.mu.Lock()
	failed := h.repo.failLinkLookups
	h.repo.mu.Unlock()
	if failed != 0 {
		t.Fatalf("%d failures left: the row did not wait for the store", failed)
	}
	for _, e := range h.eventsOf(EventAgentOutputGap) {
		t.Fatalf("a waiting row left a gap: %+v", e.Data)
	}
	h.requireDenseEvents()
}

// A resumeAgent of a known thread after a restart in the next process
// generation is the same link: no conflict, the stored link unchanged.
func TestResumeOfAKnownThreadInTheNextGenerationIsTheSameLink(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "child-1"))
	h.eventually("link stored", func() bool { _, ok := h.storedLink(Peer, "child-1"); return ok && len(h.pendingLinks(Peer)) == 0 })
	first, _ := h.storedLink(Peer, "child-1")
	h.restart()
	h.onRunner(func(r *runner) { r.conv.Participant(Peer).Generation++ }) // a later process generation observes it
	h.onRunner(func(r *runner) {
		r.batch(func() {
			r.observeSubagent(Peer, observation{kind: obsSubagent, source: thread, subagent: &subagentObservation{Kind: "call",
				Data: map[string]any{"tool": "resumeAgent"}, Resumed: []string{"child-1"}}})
		})
	})
	h.eventually("resume stored", func() bool { return len(h.pendingLinks(Peer)) == 0 })
	if stored, _ := h.storedLink(Peer, "child-1"); stored != first {
		t.Fatalf("stored link changed: %+v, was %+v", stored, first)
	}
}

// A resumeAgent row of the participant's thread naming a thread it never
// spawned proves only that the thread is the participant's: its link has
// no parent, and the thread's rows are the subagent's work, without one.
func TestResumeOfAnUnknownThreadBelongsWithoutAParent(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	h.executions.push(id, "stdout", resumeRow(t, thread, "call-1", "child-9"))
	h.eventually("link stored", func() bool { _, ok := h.storedLink(Peer, "child-9"); return ok && len(h.pendingLinks(Peer)) == 0 })
	if link, _ := h.storedLink(Peer, "child-9"); link.Via != linkResume || link.ParentThreadID != "" {
		t.Fatalf("resumed link = %+v, want belonging without a parent", link)
	}
	h.executions.push(id, "stdout", childText(t, "child-9", "resumed work"))
	h.eventually("child row recorded", func() bool { return len(h.childTexts("child-9")) == 1 })
	for _, e := range h.eventsOf(EventAgentSubagent) {
		if e.Data["thread_id"] == "child-9" && e.Data["kind"] == "text" {
			if _, ok := e.Data["parent_thread_id"]; ok {
				t.Fatalf("a resumed thread got a parent: %+v", e.Data)
			}
		}
	}
	for _, e := range h.eventsOf(EventAgentText) {
		if e.Role == Peer && e.Data["text"] == "resumed work" {
			t.Fatalf("the resumed thread's row is the participant's: %+v", e)
		}
	}
}

// A link the store holds with another parent wins: the pending one leaves
// the state, and the child's rows belong to the stored parent, also after
// a restart.
func TestConflictingLinkKeepsTheStoredParent(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	key := linkKey(h.pair.ID, Peer, "codex", "", "child-1")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) {
		m.links = map[string]SubagentLink{key: {ID: key, Kind: linkKind, ConversationID: h.pair.ID, Role: Peer, Provider: "codex",
			ChildID: "child-1", ParentThreadID: "elder", Via: linkSpawn, Generation: 1}}
	})
	h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "child-1"))
	h.eventually("conflict resolved", func() bool {
		return len(h.eventsOf(EventAgentSubagent)) > 0 && len(h.pendingLinks(Peer)) == 0
	})
	h.executions.push(id, "stdout", childText(t, "child-1", "cached"))
	h.restart()
	h.executions.push(h.executionOf(Peer), "stdout", childText(t, "child-1", "looked up"))
	h.eventually("child rows recorded", func() bool { return len(h.childTexts("child-1")) == 2 })
	for _, e := range h.eventsOf(EventAgentSubagent) {
		if e.Data["kind"] == "text" && e.Data["parent_thread_id"] != "elder" {
			t.Fatalf("child row with parent %v, want the stored one", e.Data["parent_thread_id"])
		}
	}
	if stored, _ := h.storedLink(Peer, "child-1"); stored.ParentThreadID != "elder" {
		t.Fatalf("stored link replaced: %+v", stored)
	}
}

// Claude: a task_started of an agent task links its task; later task rows
// that name only the task are the subagent's work, a background shell
// task's rows are not.
func TestClaudeAgentTaskRowsFollowTheirLink(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	session, id := h.snapshot().View(Primary).ConversationID, h.executionOf(Primary)
	row := func(fields map[string]any) string {
		fields["type"], fields["session_id"] = "system", session
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw) + "\n"
	}
	h.executions.push(id, "stdout",
		row(map[string]any{"subtype": "task_started", "task_id": "a1", "tool_use_id": "toolu_1", "task_type": "local_agent", "description": "agent"})+
			row(map[string]any{"subtype": "task_started", "task_id": "b1", "tool_use_id": "toolu_2", "task_type": "local_bash", "description": "shell"})+
			row(map[string]any{"subtype": "task_notification", "task_id": "a1", "status": "completed", "summary": "done"})+
			row(map[string]any{"subtype": "task_notification", "task_id": "b1", "status": "completed", "summary": "shell done"}))
	kinds := func() []string {
		var got []string
		for _, e := range h.eventsOf(EventAgentSubagent) {
			got = append(got, fmt.Sprint(e.Data["kind"], ":", e.Data["task_id"]))
		}
		return got
	}
	h.eventually("agent task rows recorded", func() bool { return len(kinds()) == 2 })
	if got := kinds(); got[0] != "task_started:a1" || got[1] != "task_ended:a1" {
		t.Fatalf("subagent events = %q", got)
	}
	// The link is stored after the events of its row.
	var link SubagentLink
	h.eventually("link stored", func() bool {
		h.repo.mu.Lock()
		defer h.repo.mu.Unlock()
		var ok bool
		link, ok = h.repo.links[linkKey(h.pair.ID, Primary, "claude", session, "a1")]
		return ok
	})
	if link.ToolUseID != "toolu_1" || link.Via != linkTaskStarted {
		t.Fatalf("task link = %+v", link)
	}
}

// Only spawnAgent and resumeAgent link threads, and only by a thread ID: an
// empty one links nothing (the store would refuse it for good), and another
// call that names many threads is applied without reserving link room.
func TestOnlyNamedThreadIDsOfSpawnAndResumeAreLinked(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	thread, id := h.snapshot().View(Peer).ConversationID, h.executionOf(Peer)
	many := make([]string, spawnedLimit+10)
	for i := range many {
		many[i] = fmt.Sprint("other-", i)
	}
	h.executions.push(id, "stdout", spawnRow(t, thread, "call-1", "", "child-1")+
		codexRow(t, "item/completed", thread, "turn-1", map[string]any{"type": "collabAgentToolCall", "id": "call-2", "tool": "wait",
			"status": "completed", "senderThreadId": thread, "receiverThreadIds": many}))
	h.eventually("both calls recorded", func() bool { return len(h.eventsOf(EventAgentSubagent)) == 2 })
	h.eventually("link stored", func() bool { _, ok := h.storedLink(Peer, "child-1"); return ok && len(h.pendingLinks(Peer)) == 0 })
	h.repo.mu.Lock()
	defer h.repo.mu.Unlock()
	if len(h.repo.links) != 1 {
		t.Fatalf("links = %+v, want only child-1", h.repo.links)
	}
}

// A task_started whose tool_use_id exceeds the ID bound is a row beyond the
// protocol: never a link of unreserved size. Other task rows are applied.
func TestAnOversizedTaskToolUseIDIsNotApplied(t *testing.T) {
	o := observation{kind: obsSubagent, subagent: &subagentObservation{Kind: "task_started", TaskID: "a1", AgentTask: true,
		Data: map[string]any{"tool_use_id": strings.Repeat("t", idLimit+1)}}}
	if _, ok := normalized(o); ok {
		t.Fatal("an oversized tool_use_id was accepted")
	}
	// Other task rows keep no link: their tool_use_id is only data.
	progress := observation{kind: obsSubagent, subagent: &subagentObservation{Kind: "task_notification", TaskID: "a1", AgentTask: true,
		Data: map[string]any{"tool_use_id": strings.Repeat("t", idLimit+1)}}}
	if _, ok := normalized(progress); !ok {
		t.Fatal("a task notification was refused for its tool_use_id")
	}
	o.subagent.Data["tool_use_id"] = "toolu_1"
	if _, ok := normalized(o); !ok {
		t.Fatal("a task_started was refused")
	}
	if stateGrowth([]observation{o}) < linkStateBytes {
		t.Fatal("a task link reserves no room")
	}
}
