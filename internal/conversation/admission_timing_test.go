package conversation

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every send attempt leaves one admission record with its kind, outcome and
// step durations, and never the key, the client's reference or the text.
func TestAdmissionTimingRecord(t *testing.T) {
	h := newSoloHarness(t, "codex")
	logs := &lockedBuffer{}
	h.useLogger(logs)
	first, err := h.sendRef("secret-key-1", refA, "private words")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.sendRef("secret-key-1", refA, "private words"); err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["event"] == "message_admission" {
			records = append(records, record)
		}
	}
	if len(records) != 2 {
		t.Fatalf("records: %v", records)
	}
	for index, kind := range []string{admissionNew, admissionReplay} {
		record := records[index]
		if record["kind"] != kind || record["outcome"] != "admitted" || record["message_id"] != first.ID ||
			record["conversation_id"] != h.pair.ID || record["caller_waiting"] != true {
			t.Fatalf("record %d: %v", index, record)
		}
		for _, field := range []string{"load_queue_ms", "load_ms", "send_queue_ms", "confirm_ms", "key_lookup_ms", "payload_insert_ms", "state_write_ms", "publish_ms", "wake_ms", "total_ms"} {
			if _, ok := record[field].(float64); !ok {
				t.Fatalf("record %d has no %s: %v", index, field, record)
			}
		}
	}
	if records[0]["state_write_ms"].(float64) <= 0 || records[0]["total_ms"].(float64) <= 0 {
		t.Fatalf("new admission measured nothing: %v", records[0])
	}
	for _, secret := range []string{"secret-key-1", refA, "private words"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log carries %q", secret)
		}
	}
}
