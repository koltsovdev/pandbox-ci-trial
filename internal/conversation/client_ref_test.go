package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

const (
	refA = "0f8d2c1e-6b9a-4c3d-8e7f-1a2b3c4d5e6f"
	refB = "b7c6d5e4-f3a2-4b1c-9d8e-7f6a5b4c3d2e"
)

func (h *harness) sendRef(key, ref, text string) (Message, error) {
	h.t.Helper()
	return h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: h.pair.ID, IdempotencyKey: key, To: Primary, Text: text, ClientRef: ref})
}

func (h *harness) inputOf(messageID string) Event {
	h.t.Helper()
	for _, event := range h.eventsOf(EventUserInput) {
		if event.Data["message_id"] == messageID {
			return event
		}
	}
	h.t.Fatalf("no user.input for %s", messageID)
	return Event{}
}

// The client's reference comes back with the same value on the message the
// send answers, on GET, on its user.input as history and the event stream
// serve it, after an edit, and on the archived outcome.
func TestClientRefIsTheSameEverywhere(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	first, err := h.sendRef("k1", refA, "first")
	if err != nil || first.ClientRef != refA {
		t.Fatalf("answer = %+v, %v", first, err)
	}
	h.eventually("sending", func() bool { return h.message(first.ID).State == MessageSending })
	second, err := h.sendRef("k2", refB, "draft")
	if err != nil || second.ClientRef != refB {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if m := h.message(first.ID); m.ClientRef != refA {
		t.Fatalf("GET = %+v", m)
	}
	h.eventually("inputs stored", func() bool { return len(h.eventsOf(EventUserInput)) == 2 })
	input := h.inputOf(first.ID)
	if got := input.historyWire().Data["client_ref"]; got != refA {
		t.Fatalf("history projection = %#v", input.historyWire().Data)
	}
	wire, err := json.Marshal(input.Wire())
	if err != nil || !strings.Contains(string(wire), `"client_ref":"`+refA+`"`) {
		t.Fatalf("event stream frame = %s, %v", wire, err)
	}
	edited, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: second.ID, Text: "final", ExpectedRevision: 1})
	if err != nil || edited.ClientRef != refB || h.message(second.ID).ClientRef != refB {
		t.Fatalf("edit = %+v, %v", edited, err)
	}
	if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("archived", func() bool { return h.runner() == nil })
	if m := h.message(first.ID); m.ClientRef != refA {
		t.Fatalf("archived first = %+v", m)
	}
	if m := h.message(second.ID); m.ClientRef != refB || m.Text != "final" {
		t.Fatalf("archived second = %+v", m)
	}
	replayed, err := h.sendRef("k1", refA, "first")
	if err != nil || replayed.ID != first.ID || replayed.ClientRef != refA {
		t.Fatalf("replay after the end = %+v, %v", replayed, err)
	}
}

// The reference is part of the request: the same key with the same
// reference answers its message, with another reference or none it is a
// conflict. A send without one is unchanged: no field anywhere.
func TestClientRefJoinsTheRequestAndIsOptional(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	first, err := h.sendRef("k1", refA, "same text")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := h.sendRef("k1", refA, "same text"); err != nil || again.ID != first.ID || again.ClientRef != refA {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	for _, ref := range []string{refB, ""} {
		if _, err := h.sendRef("k1", ref, "same text"); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("key with ref %q = %v", ref, err)
		}
	}
	// Identical text under another key and reference is another message.
	repeated, err := h.sendRef("k2", refB, "same text")
	if err != nil || repeated.ID == first.ID || repeated.ClientRef != refB {
		t.Fatalf("repeated text = %+v, %v", repeated, err)
	}
	// Uniqueness is the client's: the server neither merges nor refuses.
	reused, err := h.sendRef("k3", refA, "other text")
	if err != nil || reused.ID == first.ID || reused.ClientRef != refA {
		t.Fatalf("reused reference = %+v, %v", reused, err)
	}
	plain, err := h.send("k4", Primary, "no reference")
	if err != nil || plain.ClientRef != "" {
		t.Fatalf("plain = %+v, %v", plain, err)
	}
	h.eventually("inputs stored", func() bool { return len(h.eventsOf(EventUserInput)) == 4 })
	input := h.inputOf(plain.ID)
	wire, _ := json.Marshal(input.Wire())
	history, _ := json.Marshal(input.historyWire())
	view, _ := json.Marshal(h.message(plain.ID))
	for name, body := range map[string][]byte{"stream": wire, "history": history, "message": view} {
		if strings.Contains(string(body), "client_ref") {
			t.Fatalf("%s without a reference: %s", name, body)
		}
	}
	if _, ok := input.Data["client_ref"]; ok {
		t.Fatalf("stored event: %+v", input.Data)
	}
}

// A retry after a lost answer admits the payload the first attempt stored,
// with its reference.
func TestClientRefSurvivesALostPayloadAcknowledgement(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.lostPayloadAcks = 1 })
	if _, err := h.sendRef("k1", refA, "text"); !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("lost acknowledgement = %v", err)
	}
	m, err := h.sendRef("k1", refA, "text")
	if err != nil || m.ClientRef != refA {
		t.Fatalf("retry = %+v, %v", m, err)
	}
	h.eventually("input stored", func() bool { return len(h.eventsOf(EventUserInput)) == 1 })
	if got := h.inputOf(m.ID).Data["client_ref"]; got != refA {
		t.Fatalf("event reference = %v", got)
	}
}

func TestClientRefForm(t *testing.T) {
	h := newSoloHarness(t, "codex")
	for _, ref := range []string{"short", strings.Repeat("a", 65), "has space in it here", "slash/is/not/allowed", "k-equal-to-the-key"} {
		key := "k-equal-to-the-key"
		if ref != key {
			key = freshKey()
		}
		if _, err := h.sendRef(key, ref, "text"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("reference %q = %v", ref, err)
		}
	}
	for _, ref := range []string{strings.Repeat("a", 16), strings.Repeat("Z", 64), "AbC_-0123456789xy"} {
		if _, err := h.sendRef(freshKey(), ref, "text"); err != nil {
			t.Fatalf("reference %q = %v", ref, err)
		}
	}
	if fp := withClientRef("fingerprint", ""); fp != "fingerprint" {
		t.Fatalf("fingerprint without a reference changed: %s", fp)
	}
}

// The reference is hashed over the whole fingerprint in its own step: a
// request without one whose last attachment is named like a reference is
// another request than that reference without the attachment.
func TestClientRefFingerprintIsUnambiguous(t *testing.T) {
	name := strings.Repeat("a", 20)
	withFile := messageFingerprint(Primary, DeliverySteer, "text", []string{name})
	withRef := withClientRef(messageFingerprint(Primary, DeliverySteer, "text", nil), name)
	if withFile == withRef || withClientRef(withFile, "") != withFile {
		t.Fatalf("fingerprints: %s %s", withFile, withRef)
	}
}

// A key stored without a reference (an older client or release) conflicts
// with a repeat that has one. A repeat after an edit answers the edited
// message with the reference of the send that created it; after a cancel
// the outcome keeps it too.
func TestClientRefReplaysAfterEditAndCancel(t *testing.T) {
	h := newSoloHarness(t, "codex")
	h.holdCodexStarts()
	busy, _ := h.send(freshKey(), Primary, "occupies the turn")
	h.eventually("sending", func() bool { return h.message(busy.ID).State == MessageSending })
	old, err := h.send("old", Primary, "text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.sendRef("old", refA, "text"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("reference added to an old key = %v", err)
	}
	if m := h.message(old.ID); m.ClientRef != "" {
		t.Fatalf("old message = %+v", m)
	}
	m, err := h.sendRef("k1", refA, "draft")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.EditMessage(context.Background(), EditRequest{OwnerID: "owner", ConversationID: h.pair.ID, MessageID: m.ID, Text: "final", ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	replayed, err := h.sendRef("k1", refA, "draft")
	if err != nil || replayed.ID != m.ID || replayed.Text != "final" || replayed.ClientRef != refA {
		t.Fatalf("replay after the edit = %+v, %v", replayed, err)
	}
	canceled, err := h.service.CancelMessage(context.Background(), "owner", h.pair.ID, m.ID)
	if err != nil || canceled.ClientRef != refA {
		t.Fatalf("cancel = %+v, %v", canceled, err)
	}
	if got := h.message(m.ID); got.State != MessageCanceled || got.ClientRef != refA {
		t.Fatalf("after the cancel = %+v", got)
	}
}
