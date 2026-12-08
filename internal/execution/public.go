package execution

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// RedactedPeerKey replaces a pair process key in the public argv.
const RedactedPeerKey = "[redacted]"

// MarshalJSON is the public projection of an execution. A pair process
// carries its send_to_peer key in argv (the Claude MCP configuration); the key
// lets its holder send as that process, so every public view redacts it.
func (r Record) MarshalJSON() ([]byte, error) {
	type public Record // the same fields without this method
	view := public(r)
	if r.LiveInput && r.DeadlineAt != nil {
		// Bounded live launches can carry trusted instructions.
		view.Argv = make([]string, len(r.Argv))
		for index := range view.Argv {
			view.Argv[index] = RedactedPeerKey
		}
		if len(view.Argv) > 0 {
			view.Argv[0] = r.Argv[0]
		}
	} else if r.PeerKey != "" {
		view.Argv = make([]string, len(r.Argv))
		for index, arg := range r.Argv {
			view.Argv[index] = strings.ReplaceAll(arg, r.PeerKey, RedactedPeerKey)
		}
	}
	return json.Marshal(view)
}

// ChatFileRequestType identifies the runtime's private file request on the
// authenticated peer stream.
const ChatFileRequestType = "chat.file.request"

// MarshalJSON keeps the journal cursor in execution SSE while dropping the
// private request body. Internal consumers still read the original Event.
func (e Event) MarshalJSON() ([]byte, error) {
	type public Event
	if e.Stream == "peer" {
		var request struct {
			Type string `json:"type"`
		}
		body, err := base64.StdEncoding.DecodeString(e.Data)
		if err == nil && json.Unmarshal(body, &request) == nil && request.Type == ChatFileRequestType {
			e.Data = base64.StdEncoding.EncodeToString([]byte(`{"type":"chat.file.request"}`))
		}
	}
	return json.Marshal(public(e))
}
