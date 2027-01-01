package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
)

func conversationTestMux(t *testing.T, fixture *pairServiceFixture, scopes ...string) *http.ServeMux {
	t.Helper()
	mux, _ := conversationTestHandler(t, fixture, scopes...)
	return mux
}

// solo makes the fixture a one-participant conversation.
func (f *pairServiceFixture) solo() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pair.Participants = f.pair.Participants[:1]
}

func TestConversationCreateHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:write", "sessions:read")
	key := map[string]string{"Idempotency-Key": "k1"}
	primary := `{"role":"primary","agent":{"kind":"codex","model":"gpt","effort":"high","service_tier":"fast"}}`
	peer := `{"role":"peer","agent":{"kind":"claude","model":"opus","effort":"medium"}}`
	body := func(participants ...string) string {
		return `{"profile_id":"profile","profile_revision":3,"repository_id":"42","task_description":"Fix it","participants":[` + strings.Join(participants, ",") + `]}`
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations", body(primary), nil); w.Code != 400 || !strings.Contains(w.Body.String(), "idempotency_key_required") {
		t.Fatalf("missing key = %d %s", w.Code, w.Body.String())
	}
	fixture.solo()
	w := pairCall(t, mux, "POST", "/v1/conversations", body(primary), key)
	var created struct {
		Conversation conversation.Snapshot `json:"conversation"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); w.Code != 202 || err != nil || created.Conversation.ID != "p1" || len(created.Conversation.Participants) != 1 || strings.Contains(w.Body.String(), "owner_id") {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	if c := fixture.created; c.OwnerID != auth.OwnerID || c.IdempotencyKey != "k1" || c.ProfileRevision != 3 || c.Primary.Kind != "codex" || c.Primary.ServiceTier != "fast" || c.Peer != nil || c.CreationOrigin != session.CreationOriginAPI {
		t.Fatalf("one-participant request = %+v", c)
	}
	if fixture.created.RespondAsync || w.Header().Get("Preference-Applied") != "" {
		t.Fatal("unexpected async preference")
	}
	async := map[string]string{"Idempotency-Key": "k1", "Prefer": "respond-async"}
	w = pairCall(t, mux, "POST", "/v1/conversations", body(primary), async)
	if w.Code != 202 || !fixture.created.RespondAsync || w.Header().Get("Preference-Applied") != "respond-async" ||
		json.Unmarshal(w.Body.Bytes(), &created) != nil || created.Conversation.ID != "p1" {
		t.Fatalf("async replay = %d %v %s", w.Code, w.Header(), w.Body.String())
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations", body(primary, peer), key); w.Code != 202 || fixture.created.Peer == nil || fixture.created.Peer.Kind != "claude" {
		t.Fatalf("two participants = %d %+v", w.Code, fixture.created)
	}
	for _, participants := range [][]string{{}, {peer}, {peer, primary}, {primary, primary}, {primary, peer, peer}} {
		if w := pairCall(t, mux, "POST", "/v1/conversations", body(participants...), key); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request") {
			t.Fatalf("participants %v = %d %s", participants, w.Code, w.Body.String())
		}
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations", `{"participants":[`+primary+`],"unknown":1}`, key); w.Code != 400 {
		t.Fatalf("unknown fields must be refused: %d", w.Code)
	}
	// Adoption: the sandbox and each participant's native conversation pass
	// through as they are; the service judges them.
	adopt := `{"session_id":"sandbox-9","participants":[{"role":"primary","agent":{"kind":"codex","model":"gpt","effort":"high"},"native_conversation_id":"thread-a"},` +
		`{"role":"peer","agent":{"kind":"claude","model":"opus","effort":"medium"},"native_conversation_id":"session-b"}]}`
	if w := pairCall(t, mux, "POST", "/v1/conversations", adopt, async); w.Code != 202 || fixture.created.RespondAsync || w.Header().Get("Preference-Applied") != "" {
		t.Fatalf("adopt = %d %s", w.Code, w.Body.String())
	}
	if c := fixture.created; c.SessionID != "sandbox-9" || c.PrimaryNative != "thread-a" || c.PeerNative != "session-b" || c.ProfileID != "" {
		t.Fatalf("adopting request = %+v", c)
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations", body(primary), key); w.Code != 202 || fixture.created.SessionID != "" || fixture.created.PrimaryNative != "" {
		t.Fatalf("a create without a sandbox names none: %d %+v", w.Code, fixture.created)
	}
	// The messenger is an option of a new sandbox. Absent and
	// false are the same request; an adoption cannot name it at all.
	if fixture.created.Messenger {
		t.Fatal("a create without the field asks for no messenger")
	}
	withOption := func(value string) string {
		return `{"profile_id":"profile","profile_revision":3,"messenger":` + value + `,"participants":[` + primary + `]}`
	}
	for value, want := range map[string]bool{"true": true, "false": false} {
		if w := pairCall(t, mux, "POST", "/v1/conversations", withOption(value), key); w.Code != 202 || fixture.created.Messenger != want {
			t.Fatalf("messenger %s = %d %+v", value, w.Code, fixture.created)
		}
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations", withOption(`"yes"`), key); w.Code != 400 {
		t.Fatalf("messenger is a boolean: %d %s", w.Code, w.Body.String())
	}
	if fixture.created.AskQuestions {
		t.Fatal("a create without the field asks for no questions")
	}
	asking := strings.Replace(body(primary), "{", `{"ask_questions":true,`, 1)
	if w := pairCall(t, mux, "POST", "/v1/conversations", asking, key); w.Code != 202 || !fixture.created.AskQuestions {
		t.Fatalf("a create with questions = %d %+v", w.Code, fixture.created)
	}
	fixture.created = conversation.CreateRequest{}
	adoptAsking := strings.Replace(adopt, "{", `{"ask_questions":true,`, 1)
	if w := pairCall(t, mux, "POST", "/v1/conversations", adoptAsking, key); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request") || fixture.created.SessionID != "" {
		t.Fatalf("an adoption with questions = %d %s", w.Code, w.Body.String())
	}
	for _, value := range []string{"true", "false"} {
		adoptWithOption := strings.Replace(adopt, `{"session_id":"sandbox-9",`, `{"session_id":"sandbox-9","messenger":`+value+`,`, 1)
		if w := pairCall(t, mux, "POST", "/v1/conversations", adoptWithOption, key); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_request") || fixture.created.SessionID != "" {
			t.Fatalf("an adoption that names the messenger (%s) = %d %s", value, w.Code, w.Body.String())
		}
	}
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{
		{conversation.ErrInvalidInput, 400, "invalid_request"},
		{conversation.ErrUnsupportedServiceTier, 400, "unsupported_selection"},
		{conversation.ErrIdempotencyConflict, 409, "idempotency_conflict"},
		{conversation.ErrNotFound, 404, "not_found"},
		{conversation.ErrSandboxBusy, 409, "sandbox_busy"},
		{conversation.ErrSandboxClosing, 409, "sandbox_closing"},
		{fmt.Errorf("%w: %w", conversation.ErrSandboxCheck, errors.New("mongo down")), 503, "sandbox_check_unavailable"},
		{&session.SandboxLimitError{Limit: 1}, 409, "sandbox_limit_reached"},
		{errors.New("mongo down"), 503, "provisioning_unavailable"},
	} {
		fixture.createErr = test.err
		w := pairCall(t, mux, "POST", "/v1/conversations", body(primary), key)
		if w.Code != test.status || !strings.Contains(w.Body.String(), test.code) {
			t.Fatalf("%v = %d %s", test.err, w.Code, w.Body.String())
		}
		if errors.Is(test.err, conversation.ErrSandboxCheck) && w.Header().Get("Retry-After") == "" {
			t.Fatal("an unread sandbox state is retried")
		}
	}
	readOnly := conversationTestMux(t, fixture, "sessions:read")
	if w := pairCall(t, readOnly, "POST", "/v1/conversations", body(primary), key); w.Code != 401 {
		t.Fatalf("read-only token = %d", w.Code)
	}
}

func TestConversationReadAndStopHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	fixture.solo()
	started := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	fixture.pair.EventSeq, fixture.pair.Unpublished = 9, 2
	a := &fixture.pair.Participants[0]
	a.State, a.TurnID, a.TurnKind, a.TurnStartedAt, a.TurnMessages = conversation.AgentWorking, "turn-1", "user", &started, []string{"m1"}
	a.ActiveTools = []conversation.ActiveTool{{ID: "tool-1", Name: "Bash", Input: "make", StartedAt: &started}}
	a.Background = []string{"task-1"}
	a.Generation, a.ExecutionID = 2, "exec-2"
	a.Stream = &conversation.StreamHealth{RuntimeIncarnation: "runtime-1", State: conversation.StreamAttached, Since: started}
	mux := conversationTestMux(t, fixture, "sessions:write", "sessions:read")
	if w := pairCall(t, mux, "GET", "/v1/conversations/missing", "", nil); w.Code != 404 || !strings.Contains(w.Body.String(), "not_found") {
		t.Fatalf("missing = %d %s", w.Code, w.Body.String())
	}
	w := pairCall(t, mux, "GET", "/v1/conversations/p1", "", nil)
	var read struct {
		Conversation map[string]any `json:"conversation"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &read); w.Code != 200 || err != nil {
		t.Fatalf("get = %d %s", w.Code, w.Body.String())
	}
	c := read.Conversation
	participant := c["participants"].([]any)[0].(map[string]any)
	turn, _ := participant["turn"].(map[string]any)
	stream, _ := participant["stream"].(map[string]any)
	tools, _ := participant["active_tools"].([]any)
	if c["state_seq"] != float64(9) || c["event_seq"] != float64(7) || participant["role"] != "primary" || participant["generation"] != float64(2) || participant["execution_id"] != "exec-2" ||
		turn["id"] != "turn-1" || turn["kind"] != "user" || stream["runtime_incarnation"] != "runtime-1" || stream["state"] != "attached" || len(tools) != 1 ||
		tools[0].(map[string]any)["tool_id"] != "tool-1" || !slices.Equal(anyStrings(participant["busy"]), []string{"turn", "background_task"}) || !slices.Equal(anyStrings(participant["background_tasks"]), []string{"task-1"}) {
		t.Fatalf("snapshot = %s", w.Body.String())
	}
	for _, private := range []string{"owner_id", "process_key", "cursor", "fingerprint", "idempotency_key"} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatalf("snapshot leaks %s: %s", private, w.Body.String())
		}
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/stop", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"stopped"`) {
		t.Fatalf("stop = %d %s", w.Code, w.Body.String())
	}
	for _, test := range []struct {
		err    error
		status int
		code   string
	}{{conversation.ErrRecovering, 503, "conversation_recovering"}, {errors.New("mongo down"), 503, "conversation_unavailable"}} {
		w := httptest.NewRecorder()
		writeConversationError(w, httptest.NewRequest("GET", "/", nil), "test", test.err)
		if w.Code != test.status || !strings.Contains(w.Body.String(), test.code) {
			t.Fatalf("%v = %d %s", test.err, w.Code, w.Body.String())
		}
	}
}

func anyStrings(value any) []string {
	var out []string
	for _, item := range value.([]any) {
		out = append(out, item.(string))
	}
	return out
}

// The conversation stream names its conversation in every frame, sends the
// status type conversation.status also for an event stored as pair.status,
// and closes each backlog with a caught_up frame.
func TestConversationEventsStreamEnvelopeAndStoredPairStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		fixture.pair.Participants[0].Generation, fixture.pair.Participants[0].ExecutionID = 1, "exec-1"
		fixture.events = []conversation.Event{
			{ConversationID: "p1", Seq: 1, Type: "pair.status", Data: map[string]any{"status": "active"}},
			{ConversationID: "p1", Seq: 2, Type: conversation.EventAgentText, Role: conversation.Primary, Agent: "claude", Generation: 1, ExecutionID: "exec-1", TurnID: "turn-1", Data: map[string]any{"text": "t"}},
			{ConversationID: "p1", Seq: 3, Type: conversation.EventConversationStatus, Data: map[string]any{"status": "stopped"}},
		}
		fixture.pair.EventSeq, fixture.pair.Status = 3, conversation.StatusStopped
		mux := conversationTestMux(t, fixture, "sessions:read")
		stream := func(path string) string {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Authorization", "Bearer token")
			mux.ServeHTTP(w, r)
			return w.Body.String()
		}
		body := stream("/v1/conversations/p1/events?after=0")
		frames := sseFrames(body, "conversation")
		if len(frames) != 3 || frames[0]["type"] != "conversation.status" || frames[2]["type"] != "conversation.status" || frames[1]["conversation_id"] != "p1" ||
			frames[1]["turn_id"] != "turn-1" || frames[1]["execution_id"] != "exec-1" || frames[1]["generation"] != float64(1) {
			t.Fatalf("conversation frames = %s", body)
		}
		caught := sseFrames(body, "caught_up")
		if len(caught) != 1 || caught[0]["seq"] != float64(3) || caught[0]["state_seq"] != float64(3) || len(caught[0]["participants"].([]any)) != 2 ||
			strings.Index(body, "event: caught_up") < strings.Index(body, "id: 3\n") || !strings.Contains(body, "event: end\ndata: {\"conversation\":") {
			t.Fatalf("caught_up = %s", body)
		}
	})
}

// sseFrames decodes the data of every frame of one event type.
func sseFrames(body, event string) []map[string]any {
	var frames []map[string]any
	for _, block := range strings.Split(body, "\n\n") {
		if !strings.Contains(block, "event: "+event+"\n") {
			continue
		}
		data := block[strings.Index(block, "data: ")+len("data: "):]
		var frame map[string]any
		if json.Unmarshal([]byte(data), &frame) == nil {
			frames = append(frames, frame)
		}
	}
	return frames
}

// Events expire after the retention period. The stream marks the missing
// seqs with a gap frame and does not wait for an expired event, also when
// every event of a stopped conversation expired.
func TestEventStreamMarksExpiredEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := func(mux http.Handler, path string) string {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", path, nil)
			r.Header.Set("Authorization", "Bearer token")
			mux.ServeHTTP(w, r)
			return w.Body.String()
		}
		fixture := newPairServiceFixture()
		fixture.events = []conversation.Event{
			{ConversationID: "p1", Seq: 4, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "kept"}},
			{ConversationID: "p1", Seq: 6, Type: conversation.EventConversationStatus, Data: map[string]any{"status": "stopped"}},
		}
		fixture.pair.EventSeq, fixture.pair.Status = 6, conversation.StatusStopped
		mux := conversationTestMux(t, fixture, "sessions:read")
		body := stream(mux, "/v1/conversations/p1/events?after=1")
		gaps := sseFrames(body, "gap")
		if len(gaps) != 2 || gaps[0]["from_seq"] != float64(2) || gaps[0]["through_seq"] != float64(3) || gaps[1]["from_seq"] != float64(5) || gaps[1]["through_seq"] != float64(5) ||
			!strings.Contains(body, "id: 3\nevent: gap\n") || len(sseFrames(body, "conversation")) != 2 || !strings.Contains(body, "event: end") {
			t.Fatalf("conversation stream = %s", body)
		}

		fixture.events = nil // every event expired
		body = stream(mux, "/v1/conversations/p1/events?after=0")
		caught := sseFrames(body, "caught_up")
		if gaps := sseFrames(body, "gap"); len(gaps) != 1 || gaps[0]["from_seq"] != float64(1) || gaps[0]["through_seq"] != float64(6) ||
			len(caught) != 1 || caught[0]["seq"] != float64(6) || !strings.Contains(body, "event: end") {
			t.Fatalf("expired conversation stream = %s", body)
		}
	})
}

// The message commands, their answers and errors
// (docs/conversation-contract.md, Commands).
func TestConversationMessagesHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:write", "sessions:read")
	key := map[string]string{"Idempotency-Key": "post-1"}
	reason := "process_exited"
	fixture.message = conversation.Message{ID: "m1", To: conversation.Primary, State: conversation.MessageUnknown, StateReason: &reason, Delivery: "steer", Revision: 2, Text: "hello"}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"hello"}`, nil); w.Code != 400 || !strings.Contains(w.Body.String(), "idempotency_key_required") {
		t.Fatalf("missing key = %d %s", w.Code, w.Body.String())
	}
	w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"hello","delivery":"steer"}`, key)
	var answer struct {
		Message map[string]any `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); w.Code != 202 || err != nil || answer.Message["id"] != "m1" || answer.Message["text"] != "hello" ||
		answer.Message["state_reason"] != "process_exited" || answer.Message["attachments"] == nil || answer.Message["received_at"] != nil {
		t.Fatalf("send = %d %s", w.Code, w.Body.String())
	}
	if _, present := answer.Message["conversation_id"]; present || len(fixture.sends) != 1 || fixture.sends[0].IdempotencyKey != "post-1" || fixture.sends[0].OwnerID != auth.OwnerID {
		t.Fatalf("send request %+v, answer %s", fixture.sends, w.Body.String())
	}
	// A text over the general JSON limit (64 KiB) is a message's to check.
	long := strings.Repeat("ø", 50000)
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"`+long+`"}`, key); w.Code != 202 || fixture.sends[1].Text != long {
		t.Fatalf("100 KB text = %d", w.Code)
	}
	// The largest text at its largest JSON escape is read, and decides
	// like the same text unescaped; a body past the bound is too large.
	astral := strings.Repeat("😀", 100000)
	escaped, _ := json.Marshal(map[string]string{"to": "primary", "text": astral})
	escaped = []byte(strings.ReplaceAll(string(escaped), "😀", `\ud83d\ude00`))
	fixture.messageErr = conversation.ErrMessageTooLarge
	before := len(fixture.sends)
	for name, body := range map[string]string{"raw": `{"to":"primary","text":"` + astral + `"}`, "escaped": string(escaped)} {
		if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", body, key); w.Code != 413 || !strings.Contains(w.Body.String(), "message_too_large") {
			t.Fatalf("%s %d bytes = %d %s", name, len(body), w.Code, w.Body.String())
		}
	}
	// Both reached the engine, which decided: the bound did not.
	if len(fixture.sends) != before+2 || fixture.sends[before].Text != astral || fixture.sends[before+1].Text != astral {
		t.Fatalf("%d of the two bodies were read", len(fixture.sends)-before)
	}
	fixture.messageErr = nil
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"`+strings.Repeat("a", maxMessageBody)+`"}`, key); w.Code != 413 || !strings.Contains(w.Body.String(), "message_too_large") {
		t.Fatalf("body over the bound = %d %s", w.Code, w.Body.String())
	}
	// The bound counts what follows the value; a second value is invalid.
	sent := len(fixture.sends)
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"x"}`+strings.Repeat(" ", maxMessageBody), key); w.Code != 413 || !strings.Contains(w.Body.String(), "message_too_large") {
		t.Fatalf("whitespace past the bound = %d %s", w.Code, w.Body.String())
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"x"} {"to":"primary","text":"y"}`, key); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_json") {
		t.Fatalf("two values = %d %s", w.Code, w.Body.String())
	}
	if len(fixture.sends) != sent {
		t.Fatalf("%d refused bodies were sent", len(fixture.sends)-sent)
	}
	// Attachments name uploaded files; V1 derives their path, a
	// client never sends one.
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"","attachments":[{"file":"screen.png"},{"file":" log.txt "},{"file":"screen.png"}]}`, key); w.Code != 202 ||
		!slices.Equal(fixture.sends[len(fixture.sends)-1].Attachments, []string{"screen.png", " log.txt ", "screen.png"}) {
		t.Fatalf("attachments = %d %+v", w.Code, fixture.sends[len(fixture.sends)-1])
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"x","attachments":[]}`, key); w.Code != 202 || fixture.sends[len(fixture.sends)-1].Attachments != nil {
		t.Fatalf("an empty list = %d %+v", w.Code, fixture.sends[len(fixture.sends)-1])
	}
	sent = len(fixture.sends)
	for _, body := range []string{`{"to":"primary","text":"x","attachments":[{"file":"a","path":"/etc/passwd"}]}`, `{"to":"primary","text":"x","attachments":["a"]}`,
		`{"to":"primary","text":"x","attachments":{"file":"a"}}`} {
		if w := pairCall(t, mux, "POST", "/v1/conversations/p1/messages", body, key); w.Code != 400 {
			t.Fatalf("%s = %d %s", body, w.Code, w.Body.String())
		}
	}
	if len(fixture.sends) != sent {
		t.Fatalf("%d refused attachment bodies were sent", len(fixture.sends)-sent)
	}
	for path, method := range map[string]string{"/v1/conversations/p1/messages/m1": "GET"} {
		if w := pairCall(t, mux, method, path, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"id":"m1"`) {
			t.Fatalf("%s %s = %d %s", method, path, w.Code, w.Body.String())
		}
	}
	if w := pairCall(t, mux, "PATCH", "/v1/conversations/p1/messages/m1", `{"text":"edited","expected_revision":1}`, nil); w.Code != 200 || fixture.edits[0] != "m1:edited:1" {
		t.Fatalf("edit = %d %v", w.Code, fixture.edits)
	}
	// An edit changes the text only; attachments is an
	// unknown field of PATCH, refused before anything is edited.
	for _, body := range []string{`{"text":"edited","expected_revision":1,"attachments":[{"file":"b.txt"}]}`, `{"text":"edited","expected_revision":1,"attachments":[]}`} {
		if w := pairCall(t, mux, "PATCH", "/v1/conversations/p1/messages/m1", body, nil); w.Code != 400 || len(fixture.edits) != 1 {
			t.Fatalf("edit %s = %d %v", body, w.Code, fixture.edits)
		}
	}
	if w := pairCall(t, mux, "DELETE", "/v1/conversations/p1/messages/m1", "", nil); w.Code != 200 {
		t.Fatalf("cancel = %d", w.Code)
	}
	for _, test := range []struct {
		err         error
		status      int
		code        string
		withMessage bool
	}{
		{conversation.ErrMessageNotPending, 409, "message_not_pending", true},
		{conversation.ErrRevisionConflict, 409, "revision_conflict", true},
		{conversation.ErrIdempotencyConflict, 409, "idempotency_conflict", false},
		{conversation.ErrSandboxClosing, 409, "sandbox_closing", false},
		{conversation.ErrStopped, 409, "conversation_stopped", false},
		{conversation.ErrUnavailable, 409, "conversation_not_active", false},
		{conversation.ErrMessageTooLarge, 413, "message_too_large", false},
		{conversation.ErrUnsupportedCommand, 400, "unsupported_command", false},
		{conversation.ErrInboxFull, 429, "inbox_full", false},
		{conversation.ErrInvalidInput, 400, "invalid_request", false},
		{conversation.ErrNotFound, 404, "not_found", false},
		{conversation.ErrBacklog, 503, "conversation_backlog", false},
		{conversation.ErrUnconfirmed, 503, "conversation_unconfirmed", false},
	} {
		fixture.messageErr = test.err
		for _, call := range [][2]string{{"POST", "/v1/conversations/p1/messages"}, {"PATCH", "/v1/conversations/p1/messages/m1"}, {"DELETE", "/v1/conversations/p1/messages/m1"}} {
			body := `{"to":"primary","text":"hello"}`
			if call[0] == "PATCH" {
				body = `{"text":"edited","expected_revision":1}`
			} else if call[0] == "DELETE" {
				body = ""
			}
			w := pairCall(t, mux, call[0], call[1], body, key)
			var refused struct {
				Error   map[string]string `json:"error"`
				Message map[string]any    `json:"message"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &refused)
			if w.Code != test.status || refused.Error["code"] != test.code || (refused.Message != nil) != test.withMessage {
				t.Fatalf("%s %s with %v = %d %s", call[0], call[1], test.err, w.Code, w.Body.String())
			}
			if test.withMessage && (refused.Message["state"] != "unknown" || refused.Message["text"] != "hello") {
				t.Fatalf("refusal carries %v", refused.Message)
			}
			if (test.status == 429 || test.status == 503) && w.Header().Get("Retry-After") == "" {
				t.Fatalf("%v without Retry-After", test.err)
			}
			// Only a send has a key to repeat.
			if test.err == conversation.ErrUnconfirmed && strings.Contains(refused.Error["message"], "Idempotency-Key") != (call[0] == "POST") {
				t.Fatalf("%s unconfirmed says %q", call[0], refused.Error["message"])
			}
		}
	}
	fixture.messageErr = nil
	for _, scopes := range [][]string{{"sessions:read"}} {
		readOnly := conversationTestMux(t, fixture, scopes...)
		if w := pairCall(t, readOnly, "POST", "/v1/conversations/p1/messages", `{"to":"primary","text":"x"}`, key); w.Code != 401 {
			t.Fatalf("send with %v = %d", scopes, w.Code)
		}
		if w := pairCall(t, readOnly, "GET", "/v1/conversations/p1/messages/m1", "", nil); w.Code != 200 {
			t.Fatalf("read with %v = %d", scopes, w.Code)
		}
	}
}

func TestConversationBrowserWritesRequireOriginAndMarkOnlyBrowserInput(t *testing.T) {
	now := time.Now().UTC()
	browserStore := &tokenActionStore{
		owner: auth.Owner{ID: auth.OwnerID, Username: "alice", SetupState: auth.SetupActive, SessionVersion: 1,
			Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}},
		session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", "browser-secret"),
			SessionVersion: 1, FactorGeneration: 1, FullLoginAt: now, PasswordVerifiedAt: now, MFAVerifiedAt: &now, ExpiresAt: now.Add(time.Hour)},
	}
	fixture := newPairServiceFixture()
	makeMux := func(store auth.Repository) *http.ServeMux {
		service, err := auth.NewService(store)
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		conversationAPI{service: fixture, sessions: sessionAPI{auth: authAPI{service: service, publicOrigin: "https://pandbox.example"}}}.register(mux)
		return mux
	}
	browser, service := makeMux(browserStore), makeMux(archiveTokenStore{scopes: []string{"sessions:write"}})
	call := func(path, body, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "request")
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "browser-secret"})
		w := httptest.NewRecorder()
		browser.ServeHTTP(w, r)
		return w
	}
	messagePath := "/v1/conversations/p1/messages"
	body := `{"to":"primary","text":"one\ntwo"}`
	for path, request := range map[string]string{
		messagePath:         body,
		"/v1/conversations": `{"participants":[{"role":"primary","agent":{"kind":"codex","model":"gpt","effort":"high"}}]}`,
	} {
		for _, origin := range []string{"", "https://elsewhere.example"} {
			if w := call(path, request, origin); w.Code != 403 || !strings.Contains(w.Body.String(), "origin_forbidden") {
				t.Fatalf("browser %s with origin %q: %d %s", path, origin, w.Code, w.Body.String())
			}
		}
		if w := call(path, request, "https://pandbox.example"); w.Code != 202 || strings.Contains(w.Body.String(), "from_web") {
			t.Fatalf("browser %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	if w := call(messagePath, `{"to":"primary","text":"x","from_web":true}`, "https://pandbox.example"); w.Code != 400 {
		t.Fatalf("body could supply provenance: %d %s", w.Code, w.Body.String())
	}
	if fixture.created.CreationOrigin != session.CreationOriginWeb {
		t.Fatalf("browser create origin = %q", fixture.created.CreationOrigin)
	}
	if w := pairCall(t, service, http.MethodPost, messagePath, body,
		map[string]string{"Origin": "https://elsewhere.example", "Idempotency-Key": "web-looking-key"}); w.Code != 202 {
		t.Fatalf("service send changed: %d %s", w.Code, w.Body.String())
	}
	if len(fixture.sends) != 2 || !fixture.sends[0].FromWeb || fixture.sends[0].Text != "one\ntwo" || fixture.sends[1].FromWeb {
		t.Fatalf("source classification: %+v", fixture.sends)
	}
}

// The cancel command, its answer and errors
// (docs/conversation-contract.md, Commands).
func TestConversationCancelHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:write", "sessions:read")
	key := map[string]string{"Idempotency-Key": "cancel-1"}
	turn := "turn-1"
	fixture.operation = conversation.Operation{ID: "o1", Kind: conversation.OperationCancel, Role: conversation.Primary, State: conversation.OperationRequested, TargetTurnID: &turn}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/participants/primary/cancel", `{}`, nil); w.Code != 400 || !strings.Contains(w.Body.String(), "idempotency_key_required") {
		t.Fatalf("missing key = %d %s", w.Code, w.Body.String())
	}
	w := pairCall(t, mux, "POST", "/v1/conversations/p1/participants/primary/cancel", `{"expected_turn_id":"turn-1"}`, key)
	var answer struct {
		Operation map[string]any `json:"operation"`
	}
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer.Operation["id"] != "o1" || answer.Operation["kind"] != "cancel" ||
		answer.Operation["state"] != "requested" || answer.Operation["target_turn_id"] != "turn-1" || answer.Operation["participant"] != "primary" {
		t.Fatalf("cancel = %d %s", w.Code, w.Body.String())
	}
	if got := fixture.operations[0]; got.Role != conversation.Primary || got.Kind != conversation.OperationCancel || got.IdempotencyKey != "cancel-1" || got.ExpectedTurnID != "turn-1" || got.ConversationID != "p1" {
		t.Fatalf("request = %+v", got)
	}
	// The body is optional.
	r := httptest.NewRequest("POST", "/v1/conversations/p1/participants/primary/cancel", nil)
	r.Header.Set("Authorization", "Bearer token")
	r.Header.Set("Idempotency-Key", "cancel-2")
	empty := httptest.NewRecorder()
	mux.ServeHTTP(empty, r)
	if empty.Code != 202 || fixture.operations[1].ExpectedTurnID != "" {
		t.Fatalf("without a body = %d %s", empty.Code, empty.Body.String())
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/participants/primary/cancel", "", map[string]string{"Idempotency-Key": "cancel-3"}); w.Code != 202 || fixture.operations[2].ExpectedTurnID != "" {
		t.Fatalf("without a body, with a JSON content type = %d %s", w.Code, w.Body.String())
	}
	if w := pairCall(t, mux, "POST", "/v1/conversations/p1/participants/primary/cancel", `{"expected":"turn-1"}`, key); w.Code != 400 || !strings.Contains(w.Body.String(), "invalid_json") {
		t.Fatalf("an unknown field = %d %s", w.Code, w.Body.String())
	}
	for err, want := range map[error]string{
		conversation.ErrTurnChanged: "409 turn_changed", conversation.ErrOperationInProgress: "409 operation_in_progress",
		conversation.ErrTurnNotCancelable: "409 turn_not_cancelable", conversation.ErrIdempotencyConflict: "409 idempotency_conflict",
		conversation.ErrTurnUnknown: "503 turn_unknown", conversation.ErrUnconfirmed: "503 conversation_unconfirmed",
		conversation.ErrStopped: "409 conversation_stopped", conversation.ErrInvalidInput: "400 invalid_request",
	} {
		fixture.operationErr = err
		w := pairCall(t, mux, "POST", "/v1/conversations/p1/participants/primary/cancel", `{}`, key)
		if got := fmt.Sprintf("%d %s", w.Code, w.Body.String()); !strings.HasPrefix(got, strings.Fields(want)[0]) || !strings.Contains(got, strings.Fields(want)[1]) {
			t.Fatalf("%v = %s, want %s", err, got, want)
		}
	}
}

// The owner's recent configurations, in the shape of a create's
// fields; an empty list is [], never null.
func TestConversationRecentConfigurationsHTTPContract(t *testing.T) {
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:read")
	at := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	if w := pairCall(t, mux, "GET", "/v1/conversations/recent-configurations", "", nil); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"configurations":[]}` {
		t.Fatalf("empty = %d %s", w.Code, w.Body.String())
	}
	fixture.recent = []conversation.RecentConfiguration{
		{OwnerID: auth.OwnerID, Key: "k1", ConversationID: "c2", SucceededAt: at.Add(time.Minute), Configuration: conversation.Configuration{
			ProfileID: "profile", ProfileRevision: 4, ReleaseID: "release-9", AgentFullAccess: true, RepositoryID: "42", Messenger: true, AskQuestions: true,
			Participants: []conversation.ConfiguredParticipant{
				{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high", ServiceTier: "fast"}},
				{Role: conversation.Peer, Agent: conversation.AgentSpec{Kind: "claude", Model: "opus", Effort: "medium"}},
			}}},
		{OwnerID: auth.OwnerID, Key: "k2", ConversationID: "c1", SucceededAt: at, Configuration: conversation.Configuration{
			ProfileID: "profile", ProfileRevision: 3,
			Participants: []conversation.ConfiguredParticipant{{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "claude", Model: "opus", Effort: "high"}}}}},
	}
	want := `{"configurations":[` +
		`{"profile_id":"profile","profile_revision":4,"release_id":"release-9","agent_full_access":true,"repository_id":"42","messenger":true,"ask_questions":true,"participants":[` +
		`{"role":"primary","agent":{"kind":"codex","model":"gpt","effort":"high","service_tier":"fast"}},` +
		`{"role":"peer","agent":{"kind":"claude","model":"opus","effort":"medium"}}],"succeeded_at":"2026-11-08T10:01:00Z"},` +
		`{"profile_id":"profile","profile_revision":3,"release_id":"","agent_full_access":false,"repository_id":"","messenger":false,"participants":[` +
		`{"role":"primary","agent":{"kind":"claude","model":"opus","effort":"high"}}],"succeeded_at":"2026-11-08T10:00:00Z"}]}`
	w := pairCall(t, mux, "GET", "/v1/conversations/recent-configurations", "", nil)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("list = %d\n%s\nwant\n%s", w.Code, w.Body.String(), want)
	}
	if fixture.recentOwner != auth.OwnerID {
		t.Fatalf("listed for %q", fixture.recentOwner)
	}
	fixture.recentModels = []session.RecentAgentModel{{
		AgentSelection: session.AgentSelection{Kind: "claude", Model: "opus", Effort: "medium"}, SucceededAt: at, SourceID: "private-terminal-id",
	}}
	w = pairCall(t, mux, "GET", "/v1/conversations/recent-configurations", "", nil)
	wantModels := strings.TrimSuffix(want, "}") + `,"models":[{"kind":"claude","model":"opus","effort":"medium","succeeded_at":"2026-11-08T10:00:00Z"}]}`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != wantModels || fixture.recentModelOwner != auth.OwnerID {
		t.Fatalf("with models = %d %s, owner %q", w.Code, w.Body.String(), fixture.recentModelOwner)
	}
	fixture.recentErr = errors.New("server selection timeout")
	if w := pairCall(t, mux, "GET", "/v1/conversations/recent-configurations", "", nil); w.Code != 503 || !strings.Contains(w.Body.String(), "conversation_unavailable") {
		t.Fatalf("store down = %d %s", w.Code, w.Body.String())
	}
	if w := pairCall(t, conversationTestMux(t, fixture, "sessions:write"), "GET", "/v1/conversations/recent-configurations", "", nil); w.Code != 401 {
		t.Fatalf("without sessions:read = %d %s", w.Code, w.Body.String())
	}
}
