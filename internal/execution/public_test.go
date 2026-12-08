package execution

import (
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestPublicExecutionOutputKeepsCursorAndHidesChatFileRequestBody(t *testing.T) {
	body := base64.StdEncoding.EncodeToString([]byte(`{"type":"chat.file.request","peer_request_id":"private","path":"private/report.txt"}`))
	row := Event{Sequence: 7, Stream: "peer", Encoding: "base64", Data: body}
	wire, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var view Event
	if err := json.Unmarshal(wire, &view); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(view.Data)
	if err != nil || view.Sequence != 7 || string(decoded) != `{"type":"chat.file.request"}` || row.Data != body {
		t.Fatalf("public peer row = %+v, %q, %v", view, decoded, err)
	}
}
