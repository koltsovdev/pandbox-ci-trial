package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type stalledMessengerAudit struct {
	slog.Handler
	entered chan struct{}
	release chan struct{}
}

func (h stalledMessengerAudit) Handle(context.Context, slog.Record) error {
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-h.release
	return nil
}

func TestSandboxMessengerAuditDoesNotBlockSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newBareHarness(t)
		h.sandboxes.distinct = true
		sink := stalledMessengerAudit{
			Handler: slog.NewJSONHandler(io.Discard, nil),
			entered: make(chan struct{}, 1),
			release: make(chan struct{}),
		}
		defer close(sink.release)
		h.service.SetAuditRecorder(observability.NewRecorder(slog.New(sink), "installation"))
		ctx := context.Background()
		if err := h.service.Start(ctx); err != nil {
			t.Fatal(err)
		}
		rooms := &rooms{harness: h}
		sender := rooms.running("sender", true)
		recipient := rooms.room("recipient", true)
		before := sender.stored()
		wake, err := h.service.WatchEvents(ctx, before.OwnerID, before.ID)
		if err != nil {
			t.Fatal(err)
		}
		executionID := before.View(Primary).ExecutionID
		h.executions.sendToSandbox(executionID, "send", recipient.name(), "one message")
		<-sink.entered
		synctest.Wait()
		select {
		case <-wake:
		default:
			t.Fatal("stored outcome did not wake the stream while the audit sink was blocked")
		}
		events, _, _, err := h.service.Events(ctx, before.OwnerID, before.ID, before.EventSeq, 20)
		index := slices.IndexFunc(events, func(event Event) bool {
			return event.Type == EventSandboxMessage && event.Data["direction"] == "sent" && event.Data["admission"] == "admitted"
		})
		if err != nil || index < 0 {
			t.Fatalf("stored sender events = %+v, %v", events, err)
		}
		if reply := sender.reply(executionID, "send"); !reply.OK || reply.MessageID == "" {
			t.Fatalf("sender reply = %+v", reply)
		}
		if reply := sender.listed("next"); !reply.OK {
			t.Fatalf("next runner command = %+v", reply)
		}
		r := &runner{service: h.service}
		for range messengerAuditQueueSize + 2 {
			r.auditSandboxMessageOutcome(events[index])
		}
		if queued, dropped := len(h.service.audit.queue), h.service.audit.dropped.Load(); queued != messengerAuditQueueSize || dropped != 2 {
			t.Fatalf("stalled audit queue has %d pending and %d dropped", queued, dropped)
		}
		if reply := sender.sendTo("send-next", recipient.name(), "another message"); !reply.OK {
			t.Fatalf("sender reply with a full audit queue = %+v", reply)
		}
		if dropped := h.service.audit.dropped.Load(); dropped != 3 {
			t.Fatalf("full audit queue dropped %d records, want 3", dropped)
		}
	})
}

func TestSandboxMessengerAuditsConfirmedSenderOutcomes(t *testing.T) {
	synctest.Test(t, checkSandboxMessengerAuditReplay)
}

func checkSandboxMessengerAuditReplay(t *testing.T) {
	const conversationID = "conversation"
	at := time.Date(2026, 11, 22, 10, 15, 0, 123456789, time.FixedZone("UTC-8", -8*60*60))
	makeEvent := func(seq uint64, kind, direction, admission string) Event {
		return Event{ConversationID: conversationID, Seq: seq, Type: kind, At: at, Data: map[string]any{
			"message_id": outsideMessageID(conversationID, "execution", admission), "direction": direction, "admission": admission,
			"text": "PRIVATE_TEXT", "reason": "PRIVATE_REASON", "from": "PRIVATE_ORIGIN", "to": "PRIVATE_TARGET",
		}}
	}
	events := []Event{
		makeEvent(1, EventSandboxMessage, "sent", "admitted"),
		makeEvent(2, EventSandboxMessage, "sent", "unconfirmed"),
		makeEvent(3, EventSandboxMessageRefused, "", "refused"),
		makeEvent(4, EventSandboxMessage, "received", "incoming"),
		makeEvent(5, EventSandboxMessage, "sent", "unsupported"),
	}
	repo := newMemoryRepository()
	var logs bytes.Buffer
	makeRunner := func(unsent []Event) *runner {
		service := NewService(repo, nil, nil, nil)
		service.SetAuditRecorder(observability.NewRecorder(slog.New(slog.NewJSONHandler(&logs, nil)), "installation"))
		t.Cleanup(service.Close)
		return &runner{service: service, conv: Conversation{ID: conversationID}, unsent: slices.Clone(unsent)}
	}
	r := makeRunner(events)
	repo.failEvent = func(Event) bool { return true }
	r.publish()
	synctest.Wait()
	if logs.Len() != 0 || len(r.unsent) != len(events) {
		t.Fatalf("unconfirmed insert drained the outbox or emitted audit: %s", &logs)
	}
	repo.failEvent = nil
	repo.lostEventAcks = 1
	r.publish()
	r.publish()
	checkLogs := func() []string {
		t.Helper()
		synctest.Wait()
		var ids []string
		raw := logs.String()
		if strings.Contains(raw, "PRIVATE_") || strings.Contains(raw, `"from":`) || strings.Contains(raw, `"to":`) {
			t.Fatal(raw)
		}
		for i, line := range strings.Split(strings.TrimSpace(raw), "\n") {
			var entry struct {
				ID       string    `json:"event_id"`
				Seq      uint64    `json:"sequence"`
				At       time.Time `json:"occurred_at"`
				Action   string    `json:"action"`
				Kind     string    `json:"resource_type"`
				Resource string    `json:"resource_id"`
				Outcome  string    `json:"outcome"`
				Scope    string    `json:"installation_id"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatal(err)
			}
			outcomes := []string{"admitted", "unconfirmed", "refused"}
			if i >= len(outcomes) || entry.ID == "" || entry.Seq != events[i].Seq || entry.Scope != "installation" ||
				!entry.At.Equal(at.Truncate(time.Millisecond)) || entry.Action != "sandbox_message_outcome" ||
				entry.Kind != "messenger_message" || entry.Resource != events[i].Data["message_id"] || entry.Outcome != outcomes[i] {
				t.Fatalf("unexpected audit entry: %+v", entry)
			}
			ids = append(ids, entry.ID)
		}
		if len(ids) != 3 {
			t.Fatalf("expected three stored sender outcomes, got %s", raw)
		}
		return ids
	}
	live := checkLogs()
	logs.Reset()
	// Recovery decodes the outbox from BSON, where the timestamp has lost its
	// sub-millisecond precision, and reads back the already persisted events.
	var restored Conversation
	raw, err := bson.Marshal(Conversation{ID: conversationID, Outbox: events})
	if err != nil {
		t.Fatal(err)
	}
	if err := bson.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	makeRunner(restored.Outbox).publish()
	if replay := checkLogs(); !slices.Equal(live, replay) {
		t.Fatalf("audit IDs changed on replay: live=%v replay=%v", live, replay)
	}
}
