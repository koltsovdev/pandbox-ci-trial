package conversation

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// writesOf counts the writes to execution id that carry text.
func (h *harness) writesOf(id, text string) int {
	h.executions.mu.Lock()
	defer h.executions.mu.Unlock()
	count := 0
	for _, input := range h.executions.processes[id].inputs {
		if bytes.Contains(input, []byte(text)) {
			count++
		}
	}
	return count
}

// freshSequences fails unless every write to execution id had its own,
// higher input sequence: a message written again after a definite refusal
// is a new write.
func (h *harness) freshSequences(id string, writes int) {
	h.t.Helper()
	h.executions.mu.Lock()
	sequences := slices.Clone(h.executions.sequences[id])
	h.executions.mu.Unlock()
	if len(sequences) < writes {
		h.t.Fatalf("%d sequenced writes, want %d", len(sequences), writes)
	}
	for index := 1; index < len(sequences); index++ {
		if sequences[index] <= sequences[index-1] {
			h.t.Fatalf("sequences %v repeat a refused write's", sequences)
		}
	}
}

// storedEntry is the inbox entry id of p, nil when it has none.
func storedEntry(p Conversation, id string) *InboxEntry {
	for index := range p.Inbox {
		if p.Inbox[index].ID == id {
			return &p.Inbox[index]
		}
	}
	return nil
}

// crashWhileWriting sends text with key k1 and replaces the Manager while
// its write is held: that Manager never writes it. between runs after it
// died, before the new Manager adopts the message as sending.
func (h *harness) crashWhileWriting(hold chan struct{}, text string, between func()) {
	h.t.Helper()
	go func() { _, _ = h.send("k1", Primary, text) }()
	h.eventually("write held", func() bool {
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		return h.executions.heldInputs == 1
	})
	h.service.Close()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs = nil })
	close(hold)
	if between != nil {
		between()
	}
	h.service = h.newService()
	if err := h.service.Start(context.Background()); err != nil {
		h.t.Fatal(err)
	}
}

// tick runs housekeeping once the clock moved by d.
func (h *harness) tick(d time.Duration) {
	h.settleInspections()
	h.clock.Add(d)
	h.onRunner(func(r *runner) { r.housekeeping() })
	h.settleInspections()
}

// settleInspections lets the answer to an inspection of a Codex process's
// background terminals arrive before the test clock moves on: the real one
// answers in milliseconds, far inside terminalsTimeout. A request the fake
// does not answer is left waiting after a short bound.
func (h *harness) settleInspections() {
	h.t.Helper()
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		pending := false
		if r := h.runner(); r != nil {
			r.call(context.Background(), func() error {
				for _, live := range r.live {
					pending = pending || (live != nil && live.terminals.rpc != 0)
				}
				return nil
			})
		}
		if !pending {
			return
		}
	}
}

// A Manager that crashed between a message's sending save
// and its write leaves it sending. The next Manager writes it again with
// the same sequence once the process's backlog is read: the runtime writes
// it now, exactly once, and the provider confirms it.
func TestMessageNotWrittenBeforeACrashIsWrittenOnce(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			id := h.executionOf(Primary)
			hold, caught := make(chan struct{}), make(chan struct{})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs, f.holdCaughtUp = hold, caught })
			h.crashWhileWriting(hold, "never written", nil)
			m, err := h.send("k1", Primary, "never written") // the client repeats its request
			if err != nil {
				t.Fatal(err)
			}
			// Not before the process's backlog is read.
			for range 3 {
				h.tick(time.Minute)
			}
			if writes := h.writesOf(id, "never written"); writes != 0 {
				t.Fatalf("written %d times before the backlog was read", writes)
			}
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdCaughtUp = nil })
			close(caught)
			h.attached(Primary)
			h.tick(0)
			h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
			if writes := h.writesOf(id, "never written"); writes != 1 {
				t.Fatalf("written %d times", writes)
			}
		})
	}
}

// A write whose answer was lost is repeated with the same
// sequence and bytes, in the same Manager and after a restart: the runtime
// finds the earlier write and writes nothing more. A write the provider
// then never confirms ends unknown when its process is retired, never
// written again.
func TestWriteWithALostAnswerIsNeverWrittenTwice(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "same Manager", true: "after a restart"}[restart], func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
			m, err := h.send("k1", Primary, "lost answer")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("written", func() bool { return h.writesOf(id, "lost answer") == 1 })
			sent := storedEntry(h.stored(), m.ID).Send
			if restart {
				h.restart()
			}
			h.attached(Primary)
			for range 3 {
				h.tick(inputStallLimit / 4)
			}
			h.executions.mu.Lock()
			calls := h.executions.inputCalls[id]
			h.executions.mu.Unlock()
			if writes := h.writesOf(id, "lost answer"); writes != 1 || calls < 2 {
				t.Fatalf("written %d times in %d calls", writes, calls)
			}
			if again := storedEntry(h.stored(), m.ID); again == nil || again.State != MessageSending || again.Send.InputSeq != sent.InputSeq || again.Send.Digest != sent.Digest {
				t.Fatalf("the repeat must be the same write: %+v, was %+v", again, sent)
			}
			// No receipt while nothing else runs: its process is retired.
			h.tick(inputStallLimit)
			h.eventually("unknown", func() bool { return h.message(m.ID).State == MessageUnknown })
			h.eventually("idle", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
			if writes := h.writesOf(id, "lost answer"); writes != 1 {
				t.Fatalf("written %d times", writes)
			}
		})
	}
}

// A repeat is written only once the attempt it is was
// stored. When that save fails nothing is written, and the repeat is made
// from the stored state at a later resolution, not abandoned.
func TestRepeatWhoseAttemptWasNotStoredIsMadeLater(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "lost answer")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(id, "lost answer") == 1 })
	h.attached(Primary)
	failed := false
	h.fault(func(repository *memoryRepository, _ *fakeExecutions) {
		repository.failReplace = func(p Conversation) bool {
			if entry := storedEntry(p, m.ID); !failed && entry != nil && entry.WriteAttempts == 2 {
				failed = true
				return true
			}
			return false
		}
	})
	sequenced := func() int { // the message's writes: the first and its repeats
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		return len(h.executions.sequences[id])
	}
	if writes := sequenced(); writes != 1 {
		t.Fatalf("%d sequenced writes before the repeat, want 1", writes)
	}
	h.tick(blockedProbeMax)
	if !failed || sequenced() != 1 {
		t.Fatalf("save of the repeat failed: %v; %d sequenced writes, want 1", failed, sequenced())
	}
	h.tick(blockedProbeMax)
	h.tick(blockedProbeMax)
	if sequenced() == 1 {
		t.Fatal("the repeat was abandoned after its save failed")
	}
	if writes := h.writesOf(id, "lost answer"); writes != 1 {
		t.Fatalf("written %d times", writes)
	}
}

// Only the runtime's explicit not_attempted puts a sending
// message back. A record the runtime lost (its agent restarted), a write
// that began as the input closed, a runtime without sequenced input or a
// stored write that cannot be rebuilt as it was never count as not
// written: the message stays sending until its process is retired, then is
// unknown, and the next message is delivered by the next process.
func TestUnresolvedWritesAreRetiredNotRewritten(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault func(h *harness, id string)
	}{
		{"record lost", func(h *harness, _ string) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.forgetSequences = true })
		}},
		{"write began as the input closed", func(h *harness, id string) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.ambiguousClose = map[string]bool{id: true} })
		}},
		{"older runtime", func(h *harness, _ string) {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.plainRuntime = true })
		}},
		{"other bytes", func(h *harness, _ string) {
			h.repo.mu.Lock()
			p := h.repo.pairs[h.pair.ID]
			for index := range p.Inbox {
				if p.Inbox[index].Send != nil {
					send := *p.Inbox[index].Send
					flip := "0"
					if send.Digest[0] == '0' {
						flip = "1"
					}
					send.Digest = flip + send.Digest[1:]
					p.Inbox[index].Send = &send
				}
			}
			h.repo.pairs[h.pair.ID] = p
			h.repo.mu.Unlock()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			id := h.executionOf(Primary)
			hold := make(chan struct{})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs = hold })
			h.crashWhileWriting(hold, "unresolved", func() { c.fault(h, id) })
			m, err := h.send("k1", Primary, "unresolved")
			if err != nil {
				t.Fatal(err)
			}
			h.attached(Primary)
			for range 3 {
				h.tick(10 * time.Second)
			}
			if writes, state := h.writesOf(id, "unresolved"), h.message(m.ID).State; writes != 0 || state != MessageSending {
				t.Fatalf("written %d times, %s", writes, state)
			}
			h.tick(inputStallLimit)
			h.eventually("unknown", func() bool { return h.message(m.ID).State == MessageUnknown })
			h.eventually("idle", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.forgetSequences = false }) // an older runtime stays: the next is written plainly
			next, err := h.send("k2", Primary, "next")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("next delivered", func() bool { return h.message(next.ID).State == MessageDelivered })
			if writes := h.writesOf(id, "unresolved"); writes != 0 {
				t.Fatalf("the unknown message was written %d times", writes)
			}
		})
	}
}

// A runtime without sequenced input answers a closed input
// without saying whether the write began: the message stays sending, is
// not written to that process again, and gets its outcome with the
// process's end; the next message goes to the next process.
func TestClosedPlainInputIsNotTakenAsUnwritten(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.plainRuntime, f.ambiguousClose = true, map[string]bool{execution: true}
	})
	m, err := h.send("k1", Primary, "maybe written")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool {
		h.executions.mu.Lock()
		defer h.executions.mu.Unlock()
		return h.executions.inputCalls[execution] >= 2 // the sequenced call, then the plain one
	})
	for range 3 {
		h.tick(inputStallLimit / 4)
	}
	if got := h.message(m.ID); got.State != MessageSending || len(h.eventsOf(EventMessageRequeued)) != 0 {
		t.Fatalf("an ambiguous closed write: %+v, %d requeues", got, len(h.eventsOf(EventMessageRequeued)))
	}
	h.executions.end(execution, 1)
	h.eventually("unknown", func() bool { return h.message(m.ID).State == MessageUnknown })
	next, err := h.send("k2", Primary, "next")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("next delivered", func() bool { return h.message(next.ID).State == MessageDelivered })
}

// After a crash before the write, the process's input
// closed: the runtime answers that the sequence was never attempted, so
// the message goes back, with its budget, to the next process, once.
func TestMessageNotWrittenBeforeACrashGoesToTheNextProcessOnce(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.executionOf(Primary)
	hold := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs = hold })
	h.crashWhileWriting(hold, "closed since", nil)
	m, err := h.send("k1", Primary, "closed since")
	if err != nil {
		t.Fatal(err)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.closedInputs = map[string]bool{id: true} })
	h.attached(Primary)
	h.tick(0)
	h.eventually("put back", func() bool { return h.message(m.ID).State == MessageAccepted })
	h.executions.end(id, 1)
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	next := h.executionOf(Primary)
	if next == id || h.writesOf(id, "closed since") != 0 || h.writesOf(next, "closed since") != 1 {
		t.Fatalf("written %d times to the old process, %d to %s", h.writesOf(id, "closed since"), h.writesOf(next, "closed since"), next)
	}
	if dropped := h.eventsOf(EventMessageDropped); len(dropped) != 0 {
		t.Fatalf("dropped = %+v", dropped)
	}
}

// A message without a receipt is never retired while its
// participant runs a turn; once nothing runs, it is after inputStallLimit.
func TestRunningTurnDefersTheRetirement(t *testing.T) {
	h := newSoloHarness(t, "codex")
	execution := h.executionOf(Primary)
	h.executions.mu.Lock()
	h.executions.processes[execution].hold = true
	h.executions.mu.Unlock()
	first, _ := h.send("k1", Primary, "starts a turn")
	h.eventually("working", func() bool {
		return h.message(first.ID).State == MessageDelivered && h.snapshot().View(Primary).State == AgentWorking
	})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/steer": true} })
	second, _ := h.send("k2", Primary, "steer without an answer")
	h.eventually("sending", func() bool { return h.message(second.ID).State == MessageSending })
	for range 5 {
		h.tick(inputStallLimit)
	}
	if got := h.message(second.ID); got.State != MessageSending || h.executionOf(Primary) != execution {
		t.Fatalf("retired during a turn: %+v", got)
	}
	h.executions.mu.Lock()
	h.executions.completeTurnLocked(h.executions.processes[execution])
	h.executions.broadcastLocked()
	h.executions.mu.Unlock()
	h.eventually("ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	for range 2 {
		h.tick(time.Second)
	}
	if h.message(second.ID).State != MessageSending || h.snapshot().View(Primary).Ending != nil {
		t.Fatal("retired at once after the turn")
	}
	h.tick(inputStallLimit)
	h.eventually("unknown", func() bool { return h.message(second.ID).State == MessageUnknown })
}

// The wait for a receipt starts when a write is handed
// over. A message whose rebuild failed for most of inputStallLimit after a
// crash, and that is written for the first time on the tick the limit
// passes, is not retired with it: it is written once, its process is not
// canceled, and the provider confirms it.
func TestWriteHandedOverLateIsNotRetiredWithIt(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.executionOf(Primary)
	hold := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs = hold })
	h.crashWhileWriting(hold, "handed over late", func() {
		h.repo.mu.Lock()
		h.repo.failPayloadReads = 1000
		h.repo.mu.Unlock()
	})
	h.attached(Primary)
	// The rebuild fails on each tick it is due: at 0, 5, 15, 35 and 75 s (the
	// next one at 135 s, past inputStallLimit).
	for _, step := range []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
		h.tick(step)
	}
	if writes := h.writesOf(id, "handed over late"); writes != 0 {
		t.Fatalf("written %d times while its content could not be read", writes)
	}
	h.repo.mu.Lock()
	h.repo.failPayloadReads = 0
	h.repo.mu.Unlock()
	h.tick(61 * time.Second) // at 136 s the limit and the retry are due together
	m, err := h.send("k1", Primary, "handed over late")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
	h.executions.mu.Lock()
	cancels := len(h.executions.cancels)
	h.executions.mu.Unlock()
	if writes := h.writesOf(id, "handed over late"); writes != 1 || cancels != 0 || h.executionOf(Primary) != id {
		t.Fatalf("written %d times, %d cancels, process %s", writes, cancels, h.executionOf(Primary))
	}
}

// The retirement is the participant's own: its partner,
// mid-turn, keeps working, and the conversation reports no idle stop.
func TestRetirementIsNotTheConversationsIdleStop(t *testing.T) {
	h := newHarness(t, "claude", "codex")
	peer := h.executionOf(Peer)
	h.executions.mu.Lock()
	h.executions.processes[peer].hold = true
	h.executions.mu.Unlock()
	if _, err := h.send(freshKey(), Peer, "a long turn"); err != nil {
		t.Fatal(err)
	}
	h.eventually("peer working", func() bool { return h.snapshot().View(Peer).State == AgentWorking })
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "never confirmed")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(h.executionOf(Primary), "never confirmed") == 1 })
	h.tick(time.Second)
	h.tick(inputStallLimit)
	h.eventually("retired", func() bool { return h.message(m.ID).State == MessageUnknown })
	h.eventually("primary idle", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
	if view := h.snapshot().View(Primary); view.StateReason != "input_unconfirmed" {
		t.Fatalf("primary %s %s", view.State, view.StateReason)
	}
	if h.snapshot().View(Peer).State != AgentWorking {
		t.Fatal("the partner stopped working")
	}
	for _, event := range h.eventsOf(EventConversationStatus) {
		if event.Data["reason"] == "idle_stopped" {
			t.Fatalf("a retirement reported the idle stop: %+v", event)
		}
	}
}

// A message Claude reported it received (queued) is the
// provider's: it is never retired however late Claude consumes it, and its
// replay delivers it.
func TestReceivedMessageIsNotRetired(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
	m, err := h.send("k1", Primary, "queued for later")
	if err != nil {
		t.Fatal(err)
	}
	h.eventually("written", func() bool { return h.writesOf(id, "queued for later") == 1 })
	h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"command_lifecycle","command_uuid":%q,"state":"queued","uuid":"lc-1"}`+"\n", m.ID))
	h.eventually("received", func() bool { return h.message(m.ID).ReceivedAt != nil })
	for range 4 {
		h.tick(inputStallLimit)
	}
	h.executions.mu.Lock()
	cancels := len(h.executions.cancels)
	h.executions.mu.Unlock()
	if got := h.message(m.ID); got.State != MessageSending || cancels != 0 {
		t.Fatalf("a received message was retired: %s, %d cancels", got.State, cancels)
	}
	h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"system","subtype":"init","uuid":"init-9","user_message_uuids":[%q]}`+"\n", m.ID))
	h.executions.push(id, "stdout", fmt.Sprintf(`{"type":"user","uuid":%q,"isReplay":true,"parent_tool_use_id":null,"message":{"role":"user","content":"queued for later"}}`+"\n", m.ID))
	h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
}

// The wait for a receipt is saved with the message: two
// Manager restarts continue it (once each reads the missed output) instead
// of starting it again. A Codex process's wait starts anew: after a restart
// its background terminals are not known until the CLI is asked again, and
// the wait counts known quiet time only.
func TestStalledWaitSurvivesManagerRestarts(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			id := h.executionOf(Primary)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
			m, err := h.send("k1", Primary, "never confirmed")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("written", func() bool { return h.writesOf(id, "never confirmed") == 1 })
			h.tick(time.Second)      // the wait starts
			h.tick(50 * time.Second) // and is saved
			h.restart()
			h.attached(Primary)
			h.tick(50 * time.Second)
			if h.message(m.ID).State != MessageSending {
				t.Fatal("retired before the limit")
			}
			// Housekeeping before the missed output is read keeps the saved wait.
			caught := make(chan struct{})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdCaughtUp = caught })
			h.restart()
			h.tick(0)
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdCaughtUp = nil })
			close(caught)
			h.attached(Primary)
			h.tick(25 * time.Second) // 2 min 6 s since the wait started
			if kind == "codex" {
				if h.message(m.ID).State != MessageSending {
					t.Fatal("a Codex wait counted the time its terminals were not known")
				}
				h.tick(inputStallLimit - time.Second)
				if h.message(m.ID).State != MessageSending {
					t.Fatal("retired before the limit of its new wait")
				}
				h.tick(time.Second)
			}
			h.eventually("retired", func() bool { return h.message(m.ID).State == MessageUnknown })
			if writes := h.writesOf(id, "never confirmed"); writes != 1 {
				t.Fatalf("written %d times", writes)
			}
		})
	}
}

// The wait counts known quiet time only. Work seen (a
// tool that starts and ends between two housekeeping ticks) or a time the
// process's background terminals were not known starts it anew; it is not
// counted toward the limit once an empty list comes back. Without the
// CLI's list (-32601), V1's own observation of the tool does the same.
func TestStalledWaitCountsKnownQuietTimeOnly(t *testing.T) {
	stalled := func(h *harness, id string) (since *time.Time) {
		h.onRunner(func(r *runner) {
			if entry := r.entry(id); entry != nil {
				since = entry.StalledSince
			}
		})
		return since
	}
	start := func(t *testing.T, kind string, unsupported bool) (*harness, string, Message) {
		h := newSoloHarness(t, kind)
		id := h.executionOf(Primary)
		if unsupported {
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.refuse = map[string]map[string]any{"thread/backgroundTerminals/list": {"code": rpcMethodNotFound, "message": "method not found"}}
			})
		}
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
		m, err := h.send("k1", Primary, "never confirmed")
		if err != nil {
			t.Fatal(err)
		}
		h.eventually("written", func() bool { return h.writesOf(id, "never confirmed") == 1 })
		h.tick(time.Second)
		h.tick(time.Second)
		h.eventually("its wait started", func() bool { return stalled(h, m.ID) != nil })
		h.tick(90 * time.Second)
		return h, id, m
	}
	for _, unsupported := range []bool{false, true} {
		t.Run(fmt.Sprintf("a tool between ticks, list unsupported %v", unsupported), func(t *testing.T) {
			h, id, m := start(t, "codex", unsupported)
			h.executions.push(id, "stdout", `{"method":"item/started","params":{"threadId":"thread-1","turnId":"turn-x","item":{"id":"c7","type":"commandExecution","command":"make","status":"inProgress"}}}`+"\n")
			h.executions.push(id, "stdout", `{"method":"item/completed","params":{"threadId":"thread-1","turnId":"turn-x","item":{"id":"c7","type":"commandExecution","command":"make","status":"completed","exitCode":0}}}`+"\n")
			h.eventually("tool ended", func() bool { return len(h.eventsOf(EventAgentTool)) >= 2 })
			h.tick(40 * time.Second) // 2 min 12 s since the wait started
			if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
				t.Fatalf("the wait counted a tool that ran: %+v", got)
			}
			h.tick(inputStallLimit)
			h.eventually("retired", func() bool { return h.message(m.ID).State == MessageUnknown })
		})
	}
	t.Run("output lost between ticks", func(t *testing.T) {
		// What a Claude process's lost output held stays unknown until the
		// process ends (backgroundUnknown): the write is never retired for
		// it, and the process's own end gives the message its outcome.
		h, id, m := start(t, "claude", false)
		h.executions.lose(id, 1)
		h.executions.push(id, "stdout", `{"type":"system","subtype":"status","status":null}`+"\n")
		h.eventually("gap seen", func() bool { return h.storedParticipant(Primary).Gapped })
		for range 3 {
			h.tick(inputStallLimit)
		}
		if got := h.message(m.ID); got.State != MessageSending || h.storedParticipant(Primary).Ending != nil {
			t.Fatalf("retired a process whose lost output may hold work: %+v", got)
		}
		h.executions.end(id, 1)
		h.eventually("its outcome with the process end", func() bool { return h.message(m.ID).State == MessageUnknown })
	})
	t.Run("output lost, then terminals not known", func(t *testing.T) {
		h, id, m := start(t, "codex", false)
		// Output lost: the list is asked again, and the CLI answers nothing
		// for ten minutes.
		h.fault(func(_ *memoryRepository, f *fakeExecutions) {
			f.silent = map[string]bool{"thread/backgroundTerminals/list": true}
		})
		h.executions.lose(id, 1)
		h.executions.push(id, "stdout", `{"method":"thread/tokenUsage/updated","params":{}}`+"\n")
		h.eventually("gap seen", func() bool { return h.storedParticipant(Primary).Gapped })
		for range 10 {
			h.tick(time.Minute)
		}
		if got := h.message(m.ID); got.State != MessageSending {
			t.Fatalf("retired while its terminals were not known: %+v", got)
		}
		// The gap came while no turn was known to run, so it may have hidden
		// one (turnUnknown): an empty list once the CLI answers again does
		// not start the wait, and the process's end gives the outcome.
		h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = nil })
		h.settleInspections()
		for range 3 {
			h.tick(inputStallLimit)
		}
		if got := h.message(m.ID); got.State != MessageSending || stalled(h, m.ID) != nil || h.storedParticipant(Primary).Ending != nil {
			t.Fatalf("retired a process whose lost output may hold a turn: %+v", got)
		}
		h.executions.end(id, 1)
		h.eventually("its outcome with the process end", func() bool { return h.message(m.ID).State == MessageUnknown })
	})
}

// A write repeated after a crash needs the conversation's
// state stored, not its events: with the event store down it is still
// written, once, and delivered.
func TestCrashBeforeTheWriteIsResolvedWhileEventsWait(t *testing.T) {
	h := newSoloHarness(t, "codex")
	id := h.executionOf(Primary)
	hold := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs = hold })
	h.crashWhileWriting(hold, "events wait", func() {
		h.repo.mu.Lock()
		h.repo.failEvent = func(Event) bool { return true }
		h.repo.mu.Unlock()
	})
	h.attached(Primary)
	h.tick(0)
	h.tick(time.Second)
	h.eventually("delivered in the stored state", func() bool {
		h.onRunner(func(r *runner) { r.housekeeping() })
		for _, finished := range h.stored().Finished {
			if finished.State == MessageDelivered {
				return true
			}
		}
		return false
	})
	if writes := h.writesOf(id, "events wait"); writes != 1 {
		t.Fatalf("written %d times", writes)
	}
	h.repo.mu.Lock()
	h.repo.failEvent = nil
	h.repo.mu.Unlock()
}

// A repeated write may be the one that reaches the
// process, so its wait for a receipt starts again, saved before the write.
// A message whose rebuild failed until the tick inputStallLimit passes is
// written then; when that write's answer is lost, and when the Manager
// then crashes before any later save, its process is not stopped, and the
// CLI's late read delivers it.
func TestLateWriteOfUnknownOutcomeIsNotRetiredWithIt(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprintf("crash %v", crash), func(t *testing.T) {
			h := newSoloHarness(t, "claude")
			id := h.executionOf(Primary)
			hold := make(chan struct{})
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.holdInputs = hold })
			h.crashWhileWriting(hold, "late, answer lost", func() {
				h.repo.mu.Lock()
				h.repo.failPayloadReads = 1000
				h.repo.mu.Unlock()
			})
			h.attached(Primary)
			for _, step := range []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second} {
				h.tick(step)
			}
			h.repo.mu.Lock()
			h.repo.failPayloadReads = 0
			h.repo.mu.Unlock()
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.lostInputAcks = 1 })
			h.tick(61 * time.Second) // at 136 s: written, its answer lost
			if writes := h.writesOf(id, "late, answer lost"); writes != 1 {
				t.Fatalf("written %d times", writes)
			}
			if crash {
				h.restart()
				h.attached(Primary)
				h.tick(time.Second)
			}
			h.executions.mu.Lock()
			cancels := len(h.executions.cancels)
			h.executions.mu.Unlock()
			if cancels != 0 || h.storedParticipant(Primary).Ending != nil {
				t.Fatalf("stopped right after a write that may be new: %d cancels", cancels)
			}
			h.consumeLate(id, "late, answer lost")
			m, err := h.send("k1", Primary, "late, answer lost")
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
			if writes := h.writesOf(id, "late, answer lost"); writes != 1 {
				t.Fatalf("written %d times", writes)
			}
		})
	}
}

// Writes whose answers stay unknown are bounded, also
// across Manager restarts: each may start the wait for a receipt again,
// but after maxWriteAttempts none is made, and the retirement settles it.
func TestWritesOfUnknownOutcomeAreBounded(t *testing.T) {
	h := newSoloHarness(t, "claude")
	id := h.executionOf(Primary)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.ambiguousOnce = map[string]bool{id: true} })
	m, err := h.send("k1", Primary, "every answer lost")
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		h.restart()
		h.attached(Primary)
		h.tick(time.Second)
		h.tick(time.Minute)
	}
	for range 6 {
		h.tick(time.Minute)
	}
	h.eventually("retired", func() bool { return h.message(m.ID).State == MessageUnknown })
	h.executions.mu.Lock()
	calls := len(h.executions.sequences[id])
	h.executions.mu.Unlock()
	if calls != maxWriteAttempts {
		t.Fatalf("%d write calls, want %d", calls, maxWriteAttempts)
	}
	if stored := storedEntry(h.stored(), m.ID); stored != nil {
		t.Fatalf("still in the inbox: %+v", stored)
	}
}
