package conversation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A Codex turn/start whose answer V1 cannot read may still start a turn V1
// cannot name: the participant is busy and its process is not stopped
// idle, also across a Manager restart; the owner's stop still ends it.
func TestUnreadableStartAnswerKeepsTheProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	execution := h.executionOf(Primary)
	m, _ := h.send("k1", Primary, "first")
	h.eventually("sending", func() bool { return h.message(m.ID).State == MessageSending })
	rpc := h.stored().Inbox[0].Send.RPCID
	h.executions.push(execution, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{}}}`+"\n", rpc))
	h.eventually("unknown", func() bool { return h.message(m.ID).State == MessageUnknown })
	for _, restart := range []bool{false, true} {
		if restart {
			h.restart()
		}
		h.tick(idleTimeout + time.Second)
		if h.idleEnding(Primary) || !slices.Contains(h.snapshot().Snapshot().Participants[0].Busy, BusyTurn) {
			t.Fatalf("restart=%v: idle ending %v, busy %v", restart, h.idleEnding(Primary), h.snapshot().Snapshot().Participants[0].Busy)
		}
	}
	// The process's end settles it: the next process owes nothing.
	h.executions.end(execution, 1)
	h.eventually("forgotten with its process", func() bool {
		p := h.storedParticipant(Primary)
		return p.ExecutionID != execution && !p.StartUnknown && len(p.EndedTurns) == 0
	})
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.runner() == nil })
}

// So does a notice's turn/start whose answer V1 cannot read.
func TestUnreadableNoticeStartAnswerKeepsTheProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	execution := h.executionOf(Primary)
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Primary)
	})
	rpc := h.requestOf(execution, "turn/start")
	h.executions.push(execution, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":""}}}`+"\n", rpc))
	h.eventually("notice settled", func() bool { return len(h.storedParticipant(Primary).Notices) == 0 })
	h.tick(idleTimeout + time.Second)
	if h.idleEnding(Primary) || !slices.Contains(h.snapshot().Snapshot().Participants[0].Busy, BusyTurn) {
		t.Fatalf("idle ending %v, busy %v", h.idleEnding(Primary), h.snapshot().Snapshot().Participants[0].Busy)
	}
}

// A start answer read after its turn's native end (a turn that failed at
// once) names no running turn: a cancel then finds none to interrupt and
// holds no input, and the next message is written, also after a Manager
// restart between them.
func TestAStartAnswerReadAfterItsTurnEndedNamesNoRunningTurn(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			h := newSoloHarness(t, "codex")
			h.holdCodexStarts()
			execution := h.executionOf(Primary)
			m, _ := h.send("k1", Primary, "first")
			h.eventually("sending", func() bool { return h.message(m.ID).State == MessageSending })
			rpc := h.stored().Inbox[0].Send.RPCID
			h.executions.push(execution, "stdout", `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-a"}}}`+"\n")
			h.executions.push(execution, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-a","status":"failed"}}}`+"\n")
			h.executions.push(execution, "stdout", fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"turn-a"}}}`+"\n", rpc))
			h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
			if restart {
				h.restart()
				h.attached(Primary)
				h.tick(0)
			}
			if p := h.storedParticipant(Primary); p.TurnID != "" || p.State != AgentReady {
				t.Fatalf("after the late answer: turn %q, state %s", p.TurnID, p.State)
			}
			o, err := h.cancel("c1", Primary, "")
			if err != nil || o.State != OperationNoop {
				t.Fatalf("cancel = %+v, %v", o, err)
			}
			if got := h.interrupts(); len(got) != 0 {
				t.Fatalf("interrupts %v", got)
			}
			if _, err := h.send("k2", Primary, "second"); err != nil {
				t.Fatal(err)
			}
			h.eventually("second written", func() bool { return h.writesOf(execution, `"second"`) > 0 })
		})
	}
}

// A notice handed to the process as a turn/start and given up beyond the
// bound of open notices leaves no answer to match: its start may still
// start a turn, work until the process ends.
func TestAGivenUpHandedNoticeStartKeepsTheProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	execution := h.executionOf(Primary)
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Primary)
	})
	h.requestOf(execution, "turn/start")
	h.restart() // the new Manager cannot match the start's answer
	h.onRunner(func(r *runner) {
		for range maxOpenNotices {
			r.notice(Primary, noticeMessagingResumed, "later notice")
		}
		r.save()
	})
	h.eventually("given up", func() bool {
		return !slices.ContainsFunc(h.storedParticipant(Primary).Notices, func(n OpenNotice) bool { return n.ID == "notice-1" })
	})
	h.tick(idleTimeout + time.Second)
	if h.idleEnding(Primary) || !h.storedParticipant(Primary).StartUnknown {
		t.Fatalf("idle ending %v, start unknown %v", h.idleEnding(Primary), h.storedParticipant(Primary).StartUnknown)
	}
}

// So does a notice's turn/start whose write had an unknown outcome: its
// answer can no longer be matched.
func TestAmbiguousNoticeStartWriteKeepsTheProcess(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.ambiguousWrite = func(data []byte) bool { return bytes.Contains(data, []byte("notice text")) }
	})
	h.onRunner(func(r *runner) {
		a := r.conv.Participant(Primary)
		a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
		r.sendNotices(Primary)
	})
	h.eventually("start unknown", func() bool {
		h.housekeep(1)
		return h.storedParticipant(Primary).StartUnknown
	})
	h.tick(idleTimeout + time.Second)
	if h.idleEnding(Primary) {
		t.Fatal("stopped idle")
	}
}

// A notice's start answer can come after more turns ended than V1 keeps
// (a handed notice does not hold messages): once the bound dropped its
// turn's end, the answer names no turn, a cancel finds none to interrupt
// and holds no input, and the next message is written, also after a
// Manager restart before the answer.
func TestALateNoticeAnswerPastTheKeptEndsNamesNoRunningTurn(t *testing.T) {
	for _, c := range []struct {
		method  string // the notice's request: a start of turn-a, or a steer into it
		restart bool
	}{{"turn/start", false}, {"turn/start", true}, {"turn/steer", false}, {"turn/steer", true}} {
		t.Run(fmt.Sprintf("%s/restart=%v", c.method, c.restart), func(t *testing.T) {
			restart := c.restart
			h := newSoloHarness(t, "codex")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) {
				f.silent = map[string]bool{"turn/start": true, "turn/steer": true}
			})
			execution := h.executionOf(Primary)
			started := `{"method":"turn/started","params":{"threadId":"thread-1","turn":{"id":"turn-a"}}}` + "\n"
			if c.method == "turn/steer" {
				h.executions.push(execution, "stdout", started)
				h.eventually("turn-a running", func() bool { return h.snapshot().View(Primary).TurnID == "turn-a" })
			}
			h.onRunner(func(r *runner) {
				a := r.conv.Participant(Primary)
				a.Notices = append(a.Notices, OpenNotice{ID: "notice-1", Reason: noticeMessagingResumed, Text: "notice text"})
				r.sendNotices(Primary)
			})
			rpc := h.requestOf(execution, c.method)
			if c.method == "turn/start" {
				h.executions.push(execution, "stdout", started)
			}
			h.executions.push(execution, "stdout", `{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-a","status":"completed"}}}`+"\n")
			h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = nil })
			for i := range endedTurnsLimit {
				m, err := h.send(fmt.Sprintf("k%d", i), Primary, fmt.Sprintf("message %d", i))
				if err != nil {
					t.Fatal(err)
				}
				h.eventually("delivered", func() bool { return h.message(m.ID).State == MessageDelivered })
				// Its turn's end is applied, not only its start's answer.
				ended := fmt.Sprintf("turn-%d", i+1)
				h.eventually(ended+" ended", func() bool {
					p := h.storedParticipant(Primary)
					return p.State == AgentReady && slices.Contains(p.EndedTurns, ended)
				})
			}
			if p := h.storedParticipant(Primary); slices.Contains(p.EndedTurns, "turn-a") || !p.StartUnknown {
				t.Fatalf("ended %v, start unknown %v", p.EndedTurns, p.StartUnknown)
			}
			if restart {
				h.restart()
				h.attached(Primary)
				h.tick(0)
			}
			answer := fmt.Sprintf(`{"id":%d,"result":{"turn":{"id":"turn-a"}}}`+"\n", rpc)
			if c.method == "turn/steer" {
				answer = fmt.Sprintf(`{"id":%d,"result":{"turnId":"turn-a"}}`+"\n", rpc)
			}
			h.executions.push(execution, "stdout", answer)
			h.executions.push(execution, "stdout", `{"method":"item/completed","params":{"item":{"id":"marker","type":"agentMessage","text":"after the late answer"}}}`+"\n")
			h.eventually("late answer read", func() bool {
				return slices.ContainsFunc(h.eventsOf(EventAgentText), func(e Event) bool { return e.Data["text"] == "after the late answer" })
			})
			if p := h.storedParticipant(Primary); p.TurnID != "" {
				t.Fatalf("the late answer revived %q", p.TurnID)
			}
			if _, err := h.cancel("c1", Primary, ""); err != nil && !errors.Is(err, ErrTurnUnknown) {
				t.Fatalf("cancel = %v", err)
			}
			if got := h.interrupts(); len(got) != 0 {
				t.Fatalf("interrupts %v", got)
			}
			h.eventually("no open operation", func() bool { return len(h.stored().Operations) == 0 })
			if _, err := h.send("next", Primary, "the next message"); err != nil {
				t.Fatal(err)
			}
			h.eventually("next written", func() bool { return h.writesOf(execution, `"the next message"`) > 0 })
		})
	}
}
