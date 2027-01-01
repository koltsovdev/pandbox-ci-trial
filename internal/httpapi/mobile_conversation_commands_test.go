package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/mobileview"
)

const (
	commandsMessagePath = "/v1/conversations/p1/messages"
	commandsCancelPath  = "/v1/conversations/p1/participants/primary/cancel"
	commandsStopPath    = "/v1/conversations/p1/stop"
	// commandsRawPath is V1's path of an attachment; a device never
	// receives it.
	commandsRawPath = "/workspace/attachments/screenshot.png"
)

func commandsTime(minutes int) time.Time {
	return time.Date(2026, 12, 2, 12, minutes, 0, 0, time.UTC)
}

// keyedCommands answers sends and cancels as the conversation service
// does with keys (conversation/inbox_test.go, cancel_test.go): the first
// request of a key admits once, a repeat with the same content answers
// what it admitted, other content is an idempotency conflict. A
// conversation of another owner is not found.
type keyedCommands struct {
	*pairServiceFixture
	mu         sync.Mutex
	admitted   int
	stops      int
	sendKeys   map[string]conversation.SendRequest
	cancelKeys map[string]conversation.OperationRequestInput
}

func newKeyedCommands() *keyedCommands {
	fixture := newPairServiceFixture()
	fixture.pair.SessionID, fixture.pair.EventSeq = "session-1", 40
	fixture.pair.CreatedAt, fixture.pair.UpdatedAt = commandsTime(0), commandsTime(1)
	turn := "turn-9a"
	fixture.message = conversation.Message{ID: "message-31c", To: conversation.Primary, State: conversation.MessageAccepted, Delivery: "steer", Revision: 1,
		Text:        "Fix the failing test\n\n[Attached files — read them to see the content]\n- " + commandsRawPath + "\n",
		Attachments: []conversation.FileAttachment{{File: "screenshot.png", Path: commandsRawPath}}, AcceptedAt: commandsTime(2)}
	fixture.operation = conversation.Operation{ID: "operation-6f4", Kind: conversation.OperationCancel, Role: conversation.Primary,
		State: conversation.OperationRequested, TargetTurnID: &turn, RequestedAt: commandsTime(3), Generation: 4,
		Request: &conversation.OperationRequest{}}
	return &keyedCommands{pairServiceFixture: fixture, sendKeys: map[string]conversation.SendRequest{}, cancelKeys: map[string]conversation.OperationRequestInput{}}
}

// stoppedPair is the conversation as a stop by its owner leaves it.
func stoppedPair(c conversation.Conversation) conversation.Conversation {
	stoppedAt := commandsTime(4)
	c.Status, c.StatusReason, c.StoppedAt, c.UpdatedAt, c.EventSeq = conversation.StatusStopped, "user_stopped", &stoppedAt, stoppedAt, c.EventSeq+3
	c.Participants = slices.Clone(c.Participants)
	for index := range c.Participants {
		c.Participants[index].State, c.Participants[index].Stream = conversation.AgentStopped, nil
	}
	return c
}

func (k *keyedCommands) Stop(ctx context.Context, owner, id string) (conversation.Conversation, error) {
	k.mu.Lock()
	k.stops++
	k.mu.Unlock()
	if _, err := k.Get(ctx, owner, id); err != nil {
		return conversation.Conversation{}, err
	}
	k.pairServiceFixture.mu.Lock()
	defer k.pairServiceFixture.mu.Unlock()
	return stoppedPair(k.pair), nil
}

func (k *keyedCommands) SendMessage(ctx context.Context, request conversation.SendRequest) (conversation.Message, error) {
	m, err := k.pairServiceFixture.SendMessage(ctx, request)
	if err != nil {
		return m, err
	}
	if request.OwnerID != k.pair.OwnerID || request.ConversationID != k.pair.ID {
		return conversation.Message{}, conversation.ErrNotFound
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if first, seen := k.sendKeys[request.IdempotencyKey]; seen {
		if first.To != request.To || first.Text != request.Text || first.Delivery != request.Delivery || !slices.Equal(first.Attachments, request.Attachments) {
			return conversation.Message{}, conversation.ErrIdempotencyConflict
		}
		return m, nil
	}
	k.sendKeys[request.IdempotencyKey] = request
	k.admitted++
	return m, nil
}

func (k *keyedCommands) RequestOperation(ctx context.Context, in conversation.OperationRequestInput) (conversation.Operation, error) {
	o, err := k.pairServiceFixture.RequestOperation(ctx, in)
	if err != nil {
		return o, err
	}
	if in.OwnerID != k.pair.OwnerID || in.ConversationID != k.pair.ID {
		return conversation.Operation{}, conversation.ErrNotFound
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if first, seen := k.cancelKeys[in.IdempotencyKey]; seen {
		if first.Role != in.Role || first.ExpectedTurnID != in.ExpectedTurnID {
			return conversation.Operation{}, conversation.ErrIdempotencyConflict
		}
		return o, nil
	}
	k.cancelKeys[in.IdempotencyKey] = in
	k.admitted++
	return o, nil
}

func (k *keyedCommands) counts() (sends, operations, admitted int) {
	k.pairServiceFixture.mu.Lock()
	sends, operations = len(k.sends), len(k.operations)
	k.pairServiceFixture.mu.Unlock()
	k.mu.Lock()
	defer k.mu.Unlock()
	return sends, operations, k.admitted
}

// commandsHandler serves the conversation API behind the gate; the
// conversation is linked to Telegram.
func commandsHandler(f *mobileHTTPFixture, service ConversationService) (gated, mux http.Handler) {
	routes := http.NewServeMux()
	conversationAPI{service: service, sessions: sessionAPI{auth: f.authAPI()}, keepalive: time.Hour, revalidate: time.Hour, streams: newDeviceSlots(1),
		telegramLinks: func(context.Context, string) (map[string]bool, error) { return map[string]bool{"p1": true}, nil }}.register(routes)
	return mobileGate{service: f.service, mux: routes, available: true, next: routes}, routes
}

func commandRequest(method, target, key, body string) *http.Request {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	var r *http.Request
	if reader == nil {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, reader)
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return r
}

const (
	commandsSendBody   = `{"to":"primary","text":"Fix the failing test","attachments":[{"file":"screenshot.png"}]}`
	commandsCancelBody = `{"expected_turn_id":"turn-9a"}`
)

// oldAnswer is a success answer as these handlers wrote it before devices
// were admitted, for everyone.
func oldAnswer(status int, body any) *httptest.ResponseRecorder {
	result := httptest.NewRecorder()
	writeJSON(result, status, body)
	return result
}

func sameAnswer(t *testing.T, name string, got, want *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Fatalf("%s changed:\n%d %s\nwant\n%d %s", name, got.Code, got.Body.String(), want.Code, want.Body.String())
	}
	for _, header := range []string{"Content-Type", "Cache-Control", "Retry-After"} {
		if got.Header().Get(header) != want.Header().Get(header) {
			t.Fatalf("%s: %s = %q, want %q", name, header, got.Header().Get(header), want.Header().Get(header))
		}
	}
}

// mobileOnly decodes a device's answer and checks it names nothing of V1's
// records: no attachment path, payload, generation, provider answer or
// snapshot field. (A participant's generation is part of the mobile
// conversation; an operation's is not.)
func mobileOnly(t *testing.T, result *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	if result.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("device answer is cacheable: %q", result.Header().Get("Cache-Control"))
	}
	for _, raw := range []string{commandsRawPath, "/workspace/", `"answer"`, `"target_end"`, `"payload_ref"`, `"from_web"`, `"owner_id"`, `"inbox"`, `"service_controlled"`} {
		if strings.Contains(result.Body.String(), raw) {
			t.Fatalf("device answer carries %s: %s", raw, result.Body.String())
		}
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(result.Body.Bytes(), &body); err != nil {
		t.Fatalf("device answer %q: %v", result.Body.String(), err)
	}
	return body
}

func jsonOf(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// The three commands answer a device with the mobile views, and the
// browser and a service token byte for byte as before.
func TestMobileCommandsAnswerTheMobileViews(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	_, serviceToken, err := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	service := newKeyedCommands()
	handler, _ := commandsHandler(f, service)
	stopped := stoppedPair(service.pair)

	for _, tc := range []struct {
		name, method, target, body string
		status                     int
		field                      string
		device                     func() any
		old                        func() any
	}{
		{"send", http.MethodPost, commandsMessagePath, commandsSendBody, http.StatusAccepted, "message",
			func() any { return mobileview.FromMessage(service.message) }, func() any { return messageJSON(service.message) }},
		{"cancel", http.MethodPost, commandsCancelPath, commandsCancelBody, http.StatusAccepted, "operation",
			func() any { return mobileview.FromOperation(service.operation) }, func() any { return service.operation }},
		{"stop", http.MethodPost, commandsStopPath, "", http.StatusOK, "conversation",
			func() any { return mobileview.FromConversation(stopped, mobileview.LinkedChatTelegram) }, func() any { return stopped.Snapshot() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := serveWith(handler, withBearer(commandRequest(tc.method, tc.target, "device-"+tc.name, tc.body), token))
			if device.Code != tc.status {
				t.Fatalf("device = %d %s", device.Code, device.Body.String())
			}
			body := mobileOnly(t, device)
			if len(body) != 1 || string(body[tc.field]) != jsonOf(t, tc.device()) {
				t.Fatalf("device body = %s, want the %s view %s", device.Body.String(), tc.field, jsonOf(t, tc.device()))
			}
			want := oldAnswer(tc.status, map[string]any{tc.field: tc.old()})

			browser := serveWith(handler, withBrowser(commandRequest(tc.method, tc.target, "browser-"+tc.name, tc.body), f.browser, true))
			sameAnswer(t, "browser "+tc.name, browser, want)

			automation := serveWith(handler, withBearer(commandRequest(tc.method, tc.target, "service-"+tc.name, tc.body), serviceToken))
			sameAnswer(t, "service "+tc.name, automation, want)
		})
	}
	// What the service received: the device's owner, its key, and the
	// same content as the browser's.
	if len(service.sends) != 3 || len(service.operations) != 3 {
		t.Fatalf("sends %d, operations %d", len(service.sends), len(service.operations))
	}
	deviceSend, browserSend := service.sends[0], service.sends[1]
	if deviceSend.OwnerID != auth.OwnerID || deviceSend.IdempotencyKey != "device-send" || deviceSend.ConversationID != "p1" {
		t.Fatalf("device send = %+v", deviceSend)
	}
	deviceSend.IdempotencyKey, browserSend.IdempotencyKey = "", ""
	if jsonOf(t, deviceSend) != jsonOf(t, browserSend) {
		t.Fatalf("device send %+v differs from the browser's %+v", deviceSend, browserSend)
	}
	if cancel := service.operations[0]; cancel.OwnerID != auth.OwnerID || cancel.IdempotencyKey != "device-cancel" || cancel.ExpectedTurnID != "turn-9a" ||
		cancel.Role != conversation.Primary || cancel.Kind != conversation.OperationCancel {
		t.Fatalf("device cancel = %+v", cancel)
	}
}

// The device's message is quoted in a linked chat as the browser's is
// (one user_input event marked from_web, which the Telegram and Mattermost
// senders quote once), a service token's is not. The mark comes from the
// authenticated kind, never from the request.
func TestMobileMessageIsQuotedInALinkedChatAsTheWebs(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	_, serviceToken, err := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	service := newKeyedCommands()
	handler, _ := commandsHandler(f, service)
	serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsMessagePath, "k-device", commandsSendBody), token))
	serveWith(handler, withBrowser(commandRequest(http.MethodPost, commandsMessagePath, "k-browser", commandsSendBody), f.browser, true))
	serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsMessagePath, "k-service", commandsSendBody), serviceToken))
	// A repeat of the device's key admits nothing: the chat still gets one
	// quote.
	serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsMessagePath, "k-device", commandsSendBody), token))
	if _, _, admitted := service.counts(); admitted != 3 {
		t.Fatalf("admitted = %d, want 3", admitted)
	}
	var marks []bool
	for _, send := range service.sends {
		marks = append(marks, send.FromWeb)
	}
	if !slices.Equal(marks, []bool{true, true, false, true}) {
		t.Fatalf("from_web of device, browser, service, device repeat = %v", marks)
	}
	// A request cannot claim the mark.
	claimed := serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsMessagePath, "k-claim", `{"to":"primary","text":"x","from_web":true}`), serviceToken))
	wantError(t, claimed, http.StatusBadRequest, "invalid_json")
	// The event the service stores for such a message is what the chat
	// senders quote, once.
	event := conversation.Event{Type: conversation.EventUserInput, Data: map[string]any{"text": "Fix the failing test", "from_web": service.sends[0].FromWeb}}
	if event.WebInputText() != "Fix the failing test" {
		t.Fatal("a device message is not web input to the chat senders")
	}
}

// A device's key makes the command once: the answer of a repeat whose
// first answer was lost is the same mobile view, without a second
// admission; the same key with other content is a conflict in the error
// envelope. A device must send a key.
func TestMobileCommandKeysReplayAndConflict(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	service := newKeyedCommands()
	handler, _ := commandsHandler(f, service)
	for _, tc := range []struct{ name, target, body, other string }{
		{"send", commandsMessagePath, commandsSendBody, `{"to":"primary","text":"Something else"}`},
		{"cancel", commandsCancelPath, commandsCancelBody, `{"expected_turn_id":"turn-other"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, before := service.counts()
			// The first answer is lost on the way to the phone.
			lost := serveWith(handler, withBearer(commandRequest(http.MethodPost, tc.target, "K-"+tc.name, tc.body), token))
			again := serveWith(handler, withBearer(commandRequest(http.MethodPost, tc.target, "K-"+tc.name, tc.body), token))
			if lost.Code != http.StatusAccepted || again.Code != http.StatusAccepted || !bytes.Equal(lost.Body.Bytes(), again.Body.Bytes()) {
				t.Fatalf("repeat = %d %s, first %d %s", again.Code, again.Body.String(), lost.Code, lost.Body.String())
			}
			mobileOnly(t, again)
			if _, _, admitted := service.counts(); admitted != before+1 {
				t.Fatalf("a repeated key admitted %d commands", admitted-before)
			}
			conflict := serveWith(handler, withBearer(commandRequest(http.MethodPost, tc.target, "K-"+tc.name, tc.other), token))
			wantEnvelope(t, conflict, http.StatusConflict, "idempotency_conflict")
			if tc.name == "send" {
				goldenMobileError(t, "error_idempotency_conflict.json", conflict)
			}
			sends, operations, _ := service.counts()
			missing := serveWith(handler, withBearer(commandRequest(http.MethodPost, tc.target, "", tc.body), token))
			wantEnvelope(t, missing, http.StatusBadRequest, "idempotency_key_required")
			if s, o, _ := service.counts(); s != sends || o != operations {
				t.Fatal("a command without a key reached the service")
			}
		})
	}
}

// wantEnvelope checks a device's error is the envelope alone:
// {"error":{"code","message"}}.
func wantEnvelope(t *testing.T, result *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	body := mobileOnly(t, result)
	var envelope map[string]string
	if len(body) != 1 || json.Unmarshal(body["error"], &envelope) != nil || len(envelope) != 2 || envelope["message"] == "" {
		t.Fatalf("device error = %s", result.Body.String())
	}
	wantError(t, result, status, code)
}

// A device cancels only the turn it saw: without expected_turn_id the
// cancel would take whatever turn runs now. The browser and a service
// token may still omit it.
func TestMobileCancelNamesTheTurn(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	_, serviceToken, err := f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:write"})
	if err != nil {
		t.Fatal(err)
	}
	service := newKeyedCommands()
	handler, _ := commandsHandler(f, service)
	for index, body := range []string{"", `{}`, `{"expected_turn_id":""}`, `{"expected_turn_id":"  "}`} {
		result := serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsCancelPath, "no-turn-"+string(rune('a'+index)), body), token))
		wantEnvelope(t, result, http.StatusBadRequest, "invalid_request")
		if index == 0 {
			goldenMobileError(t, "error_cancel_without_turn.json", result)
		}
	}
	if _, operations, _ := service.counts(); operations != 0 {
		t.Fatalf("a device cancel without a turn reached the service %d times", operations)
	}
	browser := serveWith(handler, withBrowser(commandRequest(http.MethodPost, commandsCancelPath, "browser-any", ""), f.browser, true))
	automation := serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsCancelPath, "service-any", `{}`), serviceToken))
	if browser.Code != http.StatusAccepted || automation.Code != http.StatusAccepted {
		t.Fatalf("browser %d %s, service %d %s", browser.Code, browser.Body.String(), automation.Code, automation.Body.String())
	}
	if _, operations, _ := service.counts(); operations != 2 || service.operations[0].ExpectedTurnID != "" {
		t.Fatalf("operations = %+v", service.operations)
	}
}

// Who may run the commands: a revoked device gets 401 with its reason, a
// conversation of another owner is not found, and a device token that
// bypasses the gate is not a service token; none of them reaches the
// service, and the stop has no Origin check a device would fail.
func TestMobileCommandsRefuseOtherCallers(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token, revoked := f.signIn(), f.signIn()
	if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(revoked)); err != nil {
		t.Fatal(err)
	}
	service := newKeyedCommands()
	handler, mux := commandsHandler(f, service)
	commands := []struct{ target, body string }{{commandsMessagePath, commandsSendBody}, {commandsCancelPath, commandsCancelBody}, {commandsStopPath, ""}}
	for _, command := range commands {
		wantMobile401(t, serveWith(handler, withBearer(commandRequest(http.MethodPost, command.target, "revoked", command.body), revoked)), "revoked")
		bypass := serveWith(mux, withBearer(commandRequest(http.MethodPost, command.target, "bypass", command.body), token))
		wantError(t, bypass, http.StatusUnauthorized, "unauthorized")
	}
	if sends, operations, _ := service.counts(); sends != 0 || operations != 0 || service.stops != 0 {
		t.Fatalf("a refused caller reached the service: sends %d, operations %d, stops %d", sends, operations, service.stops)
	}
	service.pair.OwnerID = "someone-else"
	for _, command := range commands {
		foreign := serveWith(handler, withBearer(commandRequest(http.MethodPost, command.target, "foreign", command.body), token))
		wantEnvelope(t, foreign, http.StatusNotFound, "not_found")
	}
}

// Every refusal of the three commands reaches a device as the error
// envelope, with the same bytes the browser gets; only a refusal about
// the message itself carries it, as the mobile view.
func TestMobileCommandErrorsAreEnvelopes(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	service := newKeyedCommands()
	handler, _ := commandsHandler(f, service)
	shared := []struct {
		err        error
		status     int
		code       string
		retryAfter string
	}{
		{conversation.ErrNotFound, 404, "not_found", ""},
		{conversation.ErrInvalidInput, 400, "invalid_request", ""},
		{conversation.ErrStopped, 409, "conversation_stopped", ""},
		{conversation.ErrRecovering, 503, "conversation_recovering", "5"},
		{conversation.ErrBacklog, 503, "conversation_backlog", "5"},
		{conversation.ErrUnconfirmed, 503, "conversation_unconfirmed", "2"},
		{context.DeadlineExceeded, 503, "conversation_busy", ""},
		{errors.New("store down"), 503, "conversation_unavailable", ""},
	}
	type branch struct {
		err        error
		status     int
		code       string
		retryAfter string
	}
	send := []branch{
		{conversation.ErrIdempotencyConflict, 409, "idempotency_conflict", ""},
		{conversation.ErrMessageTooLarge, 413, "message_too_large", ""},
		{conversation.ErrUnsupportedCommand, 400, "unsupported_command", ""},
		{conversation.ErrInboxFull, 429, "inbox_full", "5"},
		{conversation.ErrTurnNotCancelable, 409, "turn_not_cancelable", ""},
		{conversation.ErrTurnUnknown, 503, "turn_unknown", "2"},
		{conversation.ErrUnavailable, 409, "conversation_not_active", ""},
		{conversation.ErrMessageNotPending, 409, "message_not_pending", ""},
		{conversation.ErrRevisionConflict, 409, "revision_conflict", ""},
	}
	cancel := []branch{
		{conversation.ErrIdempotencyConflict, 409, "idempotency_conflict", ""},
		{conversation.ErrOperationInProgress, 409, "operation_in_progress", ""},
		{conversation.ErrTurnChanged, 409, "turn_changed", ""},
		{conversation.ErrTurnNotCancelable, 409, "turn_not_cancelable", ""},
		{conversation.ErrTurnUnknown, 503, "turn_unknown", "2"},
		{conversation.ErrUnavailable, 409, "conversation_not_active", ""},
	}
	stop := []branch{}
	for _, b := range shared {
		send = append(send, branch(b))
		cancel = append(cancel, branch(b))
		stop = append(stop, branch(b))
	}
	goldens := map[string]string{
		"send conversation_not_active":  "error_conversation_not_active.json",
		"send conversation_unconfirmed": "error_conversation_unconfirmed.json",
		"cancel turn_changed":           "error_turn_changed.json",
	}
	run := func(command, target, body string, branches []branch, fail func(error)) {
		for _, b := range branches {
			name := command + " " + b.code
			fail(b.err)
			device := serveWith(handler, withBearer(commandRequest(http.MethodPost, target, "k-"+name, body), token))
			browser := serveWith(handler, withBrowser(commandRequest(http.MethodPost, target, "k-"+name, body), f.browser, true))
			fail(nil)
			if device.Code != b.status || device.Header().Get("Retry-After") != b.retryAfter {
				t.Fatalf("%s: device %d Retry-After %q, want %d %q", name, device.Code, device.Header().Get("Retry-After"), b.status, b.retryAfter)
			}
			if b.code == "message_not_pending" || b.code == "revision_conflict" {
				body := mobileOnly(t, device)
				if len(body) != 2 || string(body["message"]) != jsonOf(t, mobileview.FromMessage(service.message)) {
					t.Fatalf("%s: device body = %s", name, device.Body.String())
				}
				wantError(t, device, b.status, b.code)
				continue
			}
			wantEnvelope(t, device, b.status, b.code)
			if device.Code != browser.Code || !bytes.Equal(device.Body.Bytes(), browser.Body.Bytes()) || device.Header().Get("Retry-After") != browser.Header().Get("Retry-After") {
				t.Fatalf("%s: device %s, browser %s", name, device.Body.String(), browser.Body.String())
			}
			if golden := goldens[name]; golden != "" {
				goldenMobileError(t, golden, device)
			}
		}
	}
	run("send", commandsMessagePath, commandsSendBody, send, func(err error) { service.messageErr = err })
	run("cancel", commandsCancelPath, commandsCancelBody, cancel, func(err error) { service.operationErr = err })
	run("stop", commandsStopPath, "", stop, func(err error) { service.getErr = err })

	// The handlers' own refusals, before the service.
	for _, request := range []*http.Request{
		commandRequest(http.MethodPost, commandsMessagePath, "k-bad", `{"to":`),
		commandRequest(http.MethodPost, commandsMessagePath, "k-unknown", `{"to":"primary","text":"x","path":"/etc"}`),
		commandRequest(http.MethodPost, commandsCancelPath, "k-bad", `[`),
	} {
		wantEnvelope(t, serveWith(handler, withBearer(request, token)), http.StatusBadRequest, "invalid_json")
	}
	large := commandRequest(http.MethodPost, commandsMessagePath, "k-large", `{"to":"primary","text":"`+strings.Repeat("x", maxMessageBody)+`"}`)
	wantEnvelope(t, serveWith(handler, withBearer(large, token)), http.StatusRequestEntityTooLarge, "message_too_large")
}

// The device's accepted answers, produced by the real gate and handlers,
// match the examples in testdata.
func TestMobileCommandExamplesMatchTheContract(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	service := newKeyedCommands()
	handler, _ := commandsHandler(f, service)
	goldenMobileError(t, "message_send_accepted.json", serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsMessagePath, "k1", commandsSendBody), token)))
	goldenMobileError(t, "operation_cancel_accepted.json", serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsCancelPath, "k2", commandsCancelBody), token)))
	goldenMobileError(t, "conversation_stop.json", serveWith(handler, withBearer(commandRequest(http.MethodPost, commandsStopPath, "", ""), token)))
}
