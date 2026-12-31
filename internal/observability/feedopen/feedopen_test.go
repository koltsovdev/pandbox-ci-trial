package feedopen

import (
	"encoding/json"
	"reflect"
	"testing"
)

// A forged or impossible sample is skipped on its own: it never becomes a
// zero duration and never costs the other samples.
func TestDecodeSkipsInvalidSamplesAndKeepsTheOthers(t *testing.T) {
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(`[
		{"entry":"sidebar","outcome":"shown","elapsed_ms":900,"conversation_ms":80,"history_request_ms":81,"history_ms":640},
		{"entry":"sidebar","outcome":"shown"},
		{"entry":"sidebar","outcome":"shown","elapsed_ms":-1},
		{"entry":"sidebar","outcome":"shown","elapsed_ms":1.5},
		{"entry":"sidebar","outcome":"shown","elapsed_ms":120001},
		{"entry":"PRIVATE","outcome":"shown","elapsed_ms":10},
		{"entry":"sidebar","outcome":"PRIVATE","elapsed_ms":10},
		{"entry":"sidebar","outcome":"shown","elapsed_ms":10,"url":"PRIVATE"},
		{"entry":"sidebar","outcome":"empty","elapsed_ms":70,"conversation_ms":71},
		{"entry":"sidebar","outcome":"error","elapsed_ms":70,"conversation_ms":40,"history_request_ms":30},
		"PRIVATE",
		{"entry":"sidebar","outcome":"hidden","elapsed_ms":30,"history_ms":20}
	]`), &raw); err != nil {
		t.Fatal(err)
	}
	got := Decode(raw)
	want := []Sample{{Entry: "sidebar", Outcome: "shown", ElapsedMS: 900, ConversationMS: 80, HistoryRequestMS: 81, HistoryMS: 640}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("samples=%+v", got)
	}
	// The entries past MaxSamples, checked on their own: only the hidden one is valid.
	rest := Decode(raw[MaxSamples:])
	if want := []Sample{{Entry: "sidebar", Outcome: "hidden", ElapsedMS: 30, ConversationMS: -1, HistoryRequestMS: -1, HistoryMS: 20}}; !reflect.DeepEqual(rest, want) {
		t.Fatalf("later samples=%+v", rest)
	}
	// Only the first MaxSamples entries are read.
	valid := json.RawMessage(`{"entry":"sidebar","outcome":"timeout","elapsed_ms":60000}`)
	many := Decode(append(append([]json.RawMessage{}, raw[11]), valid, valid, valid, valid, valid, valid, valid, valid))
	if len(many) != MaxSamples || many[0] != (Sample{Entry: "sidebar", Outcome: "hidden", ElapsedMS: 30, ConversationMS: -1, HistoryRequestMS: -1, HistoryMS: 20}) {
		t.Fatalf("bounded samples=%+v", many)
	}
	for raw, want := range map[string]int64{"7": 7, "-1": 0, "1.5": 0, `"7"`: 0, "9007199254740992": 0, "": 0} {
		if got := Count(json.RawMessage(raw)); got != want {
			t.Errorf("Count(%s)=%d, want %d", raw, got, want)
		}
	}
}
