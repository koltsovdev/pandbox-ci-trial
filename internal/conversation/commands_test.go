package conversation

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWebInputProvenanceSurvivesLostPayloadAcknowledgement(t *testing.T) {
	h := newSoloHarness(t, "codex")
	request := SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: "first", To: Primary,
		Text: "line one\nline two", FromWeb: true}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostPayloadAcks = 1 })
	if _, err := h.service.SendMessage(t.Context(), request); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("lost payload acknowledgment = %v", err)
	}
	request.FromWeb = false
	first, err := h.service.SendMessage(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	same, err := h.service.SendMessage(t.Context(), request)
	if err != nil || same.ID != first.ID {
		t.Fatalf("replayed message = %+v, %v", same, err)
	}
	request.IdempotencyKey = "api"
	if _, err := h.service.SendMessage(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	h.eventually("both distinct inputs stored", func() bool { return len(h.eventsOf(EventUserInput)) == 2 })
	events := h.eventsOf(EventUserInput)
	if events[0].WebInputText() != request.Text || events[0].Data["message_id"] != first.ID || events[1].WebInputText() != "" {
		t.Fatalf("input provenance: %+v", events)
	}
}

// A user's message to Claude that runs a session-switching command is
// refused before it is stored: the process would go on under a session V1
// does not follow, and the message would wait forever. Other commands and
// text, a peer's message and any Codex input are not commands of this kind.
func TestSessionSwitchingCommandsAreRefusedForClaude(t *testing.T) {
	h := newSoloHarness(t, "claude")
	for _, text := range []string{"/clear", "  /reset now", "/new", "/CLEAR", "\n/clear\nmore", "\uFEFF/clear", "\u00a0/new", "/clear\uFEFF", "/clear\uFEFFname"} {
		if _, err := h.send("k-"+text, Primary, text); !errors.Is(err, ErrUnsupportedCommand) {
			t.Fatalf("%q = %v", text, err)
		}
	}
	if _, err := h.send(freshKey(), Primary, "/clear"); !errors.Is(err, ErrUnsupportedCommand) {
		t.Fatalf("pairs input /clear = %v", err)
	}
	if len(h.eventsOf(EventUserInput)) != 0 || len(h.stored().Inbox) != 0 {
		t.Fatal("a refused command was stored")
	}
	for _, text := range []string{"/compact", "/clearly", "/clear-cache", "please /clear the cache", "clear", "/resume abc"} {
		if _, err := h.send("ok-"+text, Primary, text); err != nil {
			t.Fatalf("%q = %v", text, err)
		}
	}
	codex := newSoloHarness(t, "codex")
	if _, err := codex.send("k", Primary, "/clear"); err != nil {
		t.Fatalf("codex /clear = %v", err)
	}
}

// An edit cannot turn a waiting message into such a command either.
func TestAnEditCannotBecomeASessionSwitchingCommand(t *testing.T) {
	h := newBareHarness(t)
	h.sandboxes.mu.Lock()
	h.sandboxes.ready = false // the message waits, accepted, while the sandbox provisions
	h.sandboxes.mu.Unlock()
	request := h.createRequest("claude", "codex")
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	m, err := h.send("k1", Primary, "first")
	if err != nil || m.State != MessageAccepted {
		t.Fatalf("send = %+v, %v", m, err)
	}
	if _, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: m.ID, Text: "/clear", ExpectedRevision: 1}); !errors.Is(err, ErrUnsupportedCommand) {
		t.Fatalf("edit to /clear = %v", err)
	}
	if got := h.message(m.ID); got.Text != "first" || got.Revision != 1 {
		t.Fatalf("after the refused edit = %+v", got)
	}
	if _, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: m.ID, Text: "/clear\uFEFFname", ExpectedRevision: 1}); !errors.Is(err, ErrUnsupportedCommand) {
		t.Fatalf("edit to /clear+BOM = %v", err)
	}
	if edited, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: m.ID, Text: "/compact", ExpectedRevision: 1}); err != nil || edited.Revision != 2 {
		t.Fatalf("edit to /compact = %+v, %v", edited, err)
	}
}

// The key is looked up first: a message an earlier version accepted with
// such a text replays as it is, and its payload stored without an accepted
// entry is not admitted now.
func TestASessionSwitchingCommandStoredEarlierReplaysAndIsNotAdmitted(t *testing.T) {
	h := newSoloHarness(t, "claude")
	stored := func(key string) MessagePayload {
		return MessagePayload{ConversationID: h.pair.ID, MessageID: newMessageID(), Ref: "old", To: Primary, Delivery: DeliverySteer, Text: "/clear",
			IdempotencyKey: key, Fingerprint: messageFingerprint(Primary, DeliverySteer, "/clear", nil), CreatedAt: time.Now()}
	}
	orphan := stored("orphan")
	if _, err := h.repo.InsertMessagePayload(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}
	if _, err := h.send("orphan", Primary, "/clear"); !errors.Is(err, ErrUnsupportedCommand) {
		t.Fatalf("orphan replay = %v", err)
	}
	if len(h.stored().Inbox) != 0 || len(h.eventsOf(EventUserInput)) != 0 {
		t.Fatal("the orphan payload was admitted")
	}
	accepted := stored("accepted")
	h.onRunner(func(r *runner) {
		if _, err := r.service.repository.InsertMessagePayload(context.Background(), accepted); err != nil {
			t.Fatal(err)
		}
		r.conv.MessageSeq++
		r.conv.Inbox = append(r.conv.Inbox, InboxEntry{ID: accepted.MessageID, To: Primary, Seq: r.conv.MessageSeq, State: MessageAccepted, Revision: 1,
			PayloadRef: accepted.Ref, Delivery: DeliverySteer, Bytes: len(accepted.Text), AcceptedAt: r.now()})
		r.dirty = true
		r.save()
	})
	if m, err := h.send("accepted", Primary, "/clear"); err != nil || m.ID != accepted.MessageID {
		t.Fatalf("accepted replay = %+v, %v", m, err)
	}
}
