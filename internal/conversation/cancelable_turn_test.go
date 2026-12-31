package conversation

import (
	"errors"
	"testing"
)

// CancelableTurn, read from the conversation a client gets, names the
// turn a cancel stops while V1 follows the process: none without a turn
// (the cancel is a noop), the running turn, none while a cancel of it is
// open (operation_in_progress) or once the conversation stops.
func TestCancelableTurnNamesTheTurnACancelStops(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdTurns(Primary)
	if turn, ok := h.snapshot().CancelableTurn(Primary); ok {
		t.Fatalf("cancelable without a turn: %q", turn)
	}
	if o, err := h.cancel("c0", Primary, ""); err != nil || o.State != OperationNoop {
		t.Fatalf("cancel without a turn = %+v %v", o, err)
	}
	target := h.runningTurn("k0", "first")
	if turn, ok := h.snapshot().CancelableTurn(Primary); !ok || turn != target {
		t.Fatalf("CancelableTurn = %q, %v; want %q", turn, ok, target)
	}
	if turn, ok := h.snapshot().CancelableTurn(Peer); ok {
		t.Fatalf("a participant that is not there: %q", turn)
	}
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.silent = map[string]bool{"turn/interrupt": true} })
	open, err := h.cancel("c1", Primary, target)
	if err != nil || open.TargetTurnID == nil || *open.TargetTurnID != target {
		t.Fatalf("cancel = %+v %v", open, err)
	}
	if turn, ok := h.snapshot().CancelableTurn(Primary); ok {
		t.Fatalf("cancelable with a cancel open: %q", turn)
	}
	if _, err := h.cancel("c2", Primary, target); !errors.Is(err, ErrOperationInProgress) {
		t.Fatalf("a second cancel = %v", err)
	}
}

// finished gives c messages and operations whose outcomes are not
// archived yet.
func finished(c *Conversation, messages, operations int) {
	c.Finished, c.FinishedOperations = make([]Message, messages), make([]Operation, operations)
}

// The stored rules of a cancel, one by one.
func TestCancelableTurnFollowsTheStoredRules(t *testing.T) {
	const uuid = "0f8fad5b-d9cb-469f-a165-70867728950e"
	working := func(kind string) Conversation {
		return Conversation{Status: StatusActive, Participants: []Participant{{Role: Primary, Spec: AgentSpec{Kind: kind}, State: AgentWorking,
			Generation: 1, TurnID: "turn-1", TurnMessages: []string{uuid}}}}
	}
	cases := []struct {
		name   string
		change func(*Conversation)
		want   bool
	}{
		{"a running Codex turn", func(*Conversation) {}, true},
		{"a Codex turn the provider answered", func(c *Conversation) { c.Participants[0].State = AgentReady }, true},
		{"a running Claude turn a message names", func(c *Conversation) { c.Participants[0].Spec.Kind = "claude" }, true},
		{"a Claude turn no message names", func(c *Conversation) {
			c.Participants[0].Spec.Kind, c.Participants[0].TurnMessages = "claude", []string{"not-a-uuid"}
		}, false},
		{"a ready Claude participant", func(c *Conversation) { c.Participants[0].Spec.Kind, c.Participants[0].State = "claude", AgentReady }, false},
		{"another turn named active", func(c *Conversation) { c.Participants[0].PendingTurn = "turn-2" }, false},
		{"a hidden Codex turn", func(c *Conversation) { c.Participants[0].TurnHidden, c.Participants[0].TurnID = true, "" }, false},
		{"no process yet", func(c *Conversation) { c.Participants[0].Generation = 0 }, false},
		{"its process ended", func(c *Conversation) { c.Participants[0].ProcessEnded = true }, false},
		{"a stopped participant", func(c *Conversation) { c.Participants[0].State = AgentStopped }, false},
		{"service controlled", func(c *Conversation) { c.ServiceControlled = true }, false},
		{"provisioning", func(c *Conversation) { c.Status = StatusProvisioning }, false},
		{"a stop intent", func(c *Conversation) { c.StopStatus = StatusStopped }, false},
		{"stopped", func(c *Conversation) { c.Status = StatusStopped }, false},
		{"a cancel open", func(c *Conversation) {
			c.Operations = []Operation{{ID: "op", Kind: OperationCancel, Role: Primary, State: OperationSent}}
		}, false},
		{"199 outcomes not archived", func(c *Conversation) { finished(c, 120, 79) }, true},
		{"200 outcomes not archived", func(c *Conversation) { finished(c, 120, 80) }, false},
		{"200 messages not archived", func(c *Conversation) { finished(c, 200, 0) }, false},
		{"200 operations not archived", func(c *Conversation) { finished(c, 0, 200) }, false},
		{"a turn ID of spaces", func(c *Conversation) { c.Participants[0].TurnID = "  " }, false},
		{"a turn ID with surrounding spaces", func(c *Conversation) { c.Participants[0].TurnID = " turn-1 " }, false},
	}
	for _, tc := range cases {
		c := working("codex")
		tc.change(&c)
		turn, ok := c.CancelableTurn(Primary)
		if ok != tc.want || ok && turn != "turn-1" {
			t.Errorf("%s: CancelableTurn = %q, %v; want %v", tc.name, turn, ok, tc.want)
		}
	}
}
