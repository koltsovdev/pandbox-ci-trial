package conversation

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// A stored event is the same event when only the field order of a nested
// document differs (Go maps have no order; BSON documents do), and another
// one when a nested value differs.
func TestSameEventIgnoresNestedFieldOrder(t *testing.T) {
	at := time.Date(2026, 11, 6, 10, 0, 0, 123_000_000, time.UTC)
	event := func(usage any) Event {
		return Event{ConversationID: "c", Seq: 7, Type: EventAgentTurn, Role: Primary, Agent: "claude", Generation: 2, ExecutionID: "e", TurnID: "t", At: at,
			Data: map[string]any{"phase": "completed", "usage": usage, "message_ids": []any{"m1", "m2"}}}
	}
	forward := event(bson.D{{Key: "input_tokens", Value: 24}, {Key: "output_tokens", Value: 10}})
	reversed := event(bson.D{{Key: "output_tokens", Value: 10}, {Key: "input_tokens", Value: 24}})
	if !sameEvent(forward, reversed) {
		t.Fatal("events that differ only in nested field order must be the same")
	}
	if !sameEvent(forward, event(map[string]any{"output_tokens": 10, "input_tokens": int64(24)})) {
		t.Fatal("a map and a document with the same fields must be the same")
	}
	for _, other := range []Event{
		event(bson.D{{Key: "input_tokens", Value: 25}, {Key: "output_tokens", Value: 10}}),
		func() Event {
			e := forward
			e.Data = map[string]any{"phase": "completed", "usage": forward.Data["usage"], "message_ids": []any{"m2", "m1"}}
			return e
		}(),
		func() Event { e := forward; e.TurnID = "other"; return e }(),
	} {
		if sameEvent(forward, other) {
			t.Fatalf("a different event matched: %+v", other)
		}
	}
}

func TestFieldsOfAMessageArePersistedAndCompared(t *testing.T) {
	event := Event{ConversationID: "room", Seq: 1, Type: EventUserInput, Data: map[string]any{"text": "Update"},
		About: &MessageAbout{Card: MessageCard{Kind: cardMergeRequest, Text: "Retry once", Host: gitlabHost, Reference: 12, URL: "https://gitlab.example/12"},
			Update: &MessageUpdate{Type: updateFailed, Status: "failed", FailedJobs: []string{"unit"}, FailedJobsCount: 10, OptionalFailedCount: 1, FailedJobsMore: true}}}
	raw, err := bson.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var stored Event
	if err := bson.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored.About, event.About) || !sameEvent(event, stored) {
		t.Fatalf("stored fields = %+v", stored.About)
	}
	stored.About.Update.FailedJobsMore = false
	if sameEvent(event, stored) {
		t.Fatal("event insert readback accepted other fields")
	}
	stored.About = nil
	if sameEvent(event, stored) {
		t.Fatal("event insert readback accepted missing fields")
	}
}

func TestReservedFileExportReferenceIsPersistedComparedAndPrivate(t *testing.T) {
	ref := FileExportRef{Provider: "mattermost", Instance: "private-instance", ChannelID: "private-channel",
		LinkGeneration: "private-link", SessionID: "private-session", RuntimeIncarnation: "private-runtime",
		RelativePath: "private-path", SHA256: "private-digest"}
	event := Event{ConversationID: "room", Seq: 1, Type: EventAgentFileExport, FileExport: &ref,
		Data: map[string]any{"filename": "report.txt"}}
	raw, err := bson.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var stored Event
	if err := bson.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.FileExport == nil || *stored.FileExport != ref || !sameEvent(event, stored) {
		t.Fatalf("stored file reference = %+v", stored.FileExport)
	}
	stored.FileExport.SHA256 = "other-digest"
	if sameEvent(event, stored) {
		t.Fatal("event insert readback accepted different file contents")
	}
	wire, err := json.Marshal(event.Wire())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("private-")) || !bytes.Contains(wire, []byte("report.txt")) {
		t.Fatalf("unexpected export wire: %s", wire)
	}
}
