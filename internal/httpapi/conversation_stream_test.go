package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type pairServiceFixture struct {
	controlledConversationService
	mu        sync.Mutex
	pair      conversation.Conversation
	events    []conversation.Event
	wake      chan struct{}
	createErr error
	getErr    error
	created   conversation.CreateRequest
	released  atomic.Int32
	// reads are the places MarkRead got; readErr fails it.
	reads   []uint64
	readErr error
	// message commands: the requests seen, and the answer each gets.
	sends      []conversation.SendRequest
	edits      []string
	message    conversation.Message
	messageErr error
	// operations records RequestOperation calls; operation and
	// operationErr answer them.
	operations        []conversation.OperationRequestInput
	operation         conversation.Operation
	operationErr      error
	selectionRequests []conversation.SelectionChangeRequest
	selectionResult   conversation.SelectionChangeResult
	selectionErr      error
	messengerRequests [][4]string
	messengerResult   conversation.MessengerChangeResult
	messengerErr      error
	// recent answers RecentConfigurations for recentOwner, recentErr fails it.
	recent           []conversation.RecentConfiguration
	recentOwner      string
	recentErr        error
	recentModels     []session.RecentAgentModel
	recentModelOwner string
}

func newPairServiceFixture() *pairServiceFixture {
	return &pairServiceFixture{pair: conversation.Conversation{ID: "p1", OwnerID: "owner", Status: conversation.StatusActive, Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}, State: conversation.AgentReady},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}, State: conversation.AgentReady},
	}}, wake: make(chan struct{})}
}

func (f *pairServiceFixture) Create(_ context.Context, request conversation.CreateRequest) (conversation.Conversation, error) {
	f.created = request
	return f.pair, f.createErr
}
func (f *pairServiceFixture) Get(_ context.Context, owner, id string) (conversation.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if owner != f.pair.OwnerID || id != f.pair.ID {
		return conversation.Conversation{}, conversation.ErrNotFound
	}
	return f.pair, f.getErr
}
func (f *pairServiceFixture) SendMessage(_ context.Context, request conversation.SendRequest) (conversation.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, request)
	return f.message, f.messageErr
}
func (f *pairServiceFixture) Message(_ context.Context, owner, id, messageID string) (conversation.Message, error) {
	return f.message, f.messageErr
}
func (f *pairServiceFixture) EditMessage(_ context.Context, request conversation.EditRequest) (conversation.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edits = append(f.edits, fmt.Sprintf("%s:%s:%d", request.MessageID, request.Text, request.ExpectedRevision))
	return f.message, f.messageErr
}
func (f *pairServiceFixture) CancelMessage(_ context.Context, owner, id, messageID string) (conversation.Message, error) {
	return f.message, f.messageErr
}
func (f *pairServiceFixture) RequestOperation(_ context.Context, in conversation.OperationRequestInput) (conversation.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.operations = append(f.operations, in)
	return f.operation, f.operationErr
}
func (f *pairServiceFixture) ChangeParticipantSelection(_ context.Context, in conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.selectionRequests = append(f.selectionRequests, in)
	return f.selectionResult, f.selectionErr
}
func (f *pairServiceFixture) ChangeMessenger(_ context.Context, owner, id string, mode, expected session.MessengerMode) (conversation.MessengerChangeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messengerRequests = append(f.messengerRequests, [4]string{owner, id, string(mode), string(expected)})
	return f.messengerResult, f.messengerErr
}
func (f *pairServiceFixture) Stop(_ context.Context, owner, id string) (conversation.Conversation, error) {
	if _, err := f.Get(context.Background(), owner, id); err != nil {
		return conversation.Conversation{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pair.Status = conversation.StatusStopped
	return f.pair, nil
}
func (f *pairServiceFixture) Events(_ context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.pair
	if id != p.ID || owner != p.OwnerID {
		return nil, nil, conversation.Conversation{}, conversation.ErrNotFound
	}
	out := []conversation.Event{}
	for _, event := range f.events {
		if event.Seq > after && len(out) < limit {
			out = append(out, event)
		}
	}
	return out, f.wake, p, nil
}
func (f *pairServiceFixture) ReleaseWaiter(string, <-chan struct{}) { f.released.Add(1) }
func (f *pairServiceFixture) RecentConfigurations(_ context.Context, owner string) ([]conversation.RecentConfiguration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentOwner = owner
	return f.recent, f.recentErr
}
func (f *pairServiceFixture) RecentAgentModels(_ context.Context, owner string) ([]session.RecentAgentModel, error) {
	f.recentModelOwner = owner
	return f.recentModels, nil
}

// publish appends an event and wakes waiting streams, like conversation.Service.
func (f *pairServiceFixture) publish(event conversation.Event, terminal bool) {
	f.mu.Lock()
	f.events = append(f.events, event)
	f.pair.EventSeq = event.Seq
	if terminal {
		f.pair.Status = conversation.StatusStopped
	}
	wake := f.wake
	f.wake = make(chan struct{})
	f.mu.Unlock()
	close(wake)
}

type revocableTokenStore struct {
	archiveTokenStore
	revoked atomic.Bool
}

func (s *revocableTokenStore) ServiceTokenByHash(ctx context.Context, hash string) (auth.ServiceToken, error) {
	if s.revoked.Load() {
		return auth.ServiceToken{}, auth.ErrInvalidCredentials
	}
	return s.archiveTokenStore.ServiceTokenByHash(ctx, hash)
}

// conversationTestHandler serves the conversation API over the fixture with
// a service token of the given scopes, which a test can revoke.
func conversationTestHandler(t *testing.T, fixture *pairServiceFixture, scopes ...string) (*http.ServeMux, *revocableTokenStore) {
	t.Helper()
	tokens := &revocableTokenStore{archiveTokenStore: archiveTokenStore{scopes: scopes}}
	service, err := auth.NewService(tokens)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	conversationAPI{service: fixture, sessions: sessionAPI{auth: authAPI{service: service}}, keepalive: 3 * time.Second, revalidate: 10 * time.Second}.register(mux)
	return mux, tokens
}

func pairCall(t *testing.T, mux http.Handler, method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer token")
	r.Header.Set("Content-Type", "application/json")
	for key, value := range header {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

// The stream resumes after Last-Event-ID, closes the backlog with one
// caught_up frame, wakes for a new event, keeps a quiet connection alive and
// ends after the last event of a stopped conversation.
func TestConversationEventsStreamResumesWakesAndEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		for seq := uint64(1); seq <= 3; seq++ {
			fixture.events = append(fixture.events, conversation.Event{Seq: seq, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "t"}})
		}
		fixture.pair.EventSeq = 3
		mux := conversationTestMux(t, fixture, "sessions:read")
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/v1/conversations/p1/events", nil)
		r.Header.Set("Authorization", "Bearer token")
		r.Header.Set("Last-Event-ID", "1")
		done := make(chan struct{})
		go func() { defer close(done); mux.ServeHTTP(w, r) }()
		synctest.Wait()
		fixture.publish(conversation.Event{Seq: 4, Type: conversation.EventMessage, Role: conversation.Primary, Data: map[string]any{"from": "primary", "to": "peer", "text": "Message ø"}}, false)
		synctest.Wait()
		time.Sleep(4 * time.Second)
		fixture.publish(conversation.Event{Seq: 5, Type: conversation.EventConversationStatus, Data: map[string]any{"status": "stopped"}}, true)
		<-done
		body := w.Body.String()
		if strings.Contains(body, "id: 1\n") || !strings.Contains(body, "id: 2\nevent: conversation\n") || !strings.Contains(body, "id: 4\nevent: conversation\n") || !strings.Contains(body, ": keepalive") {
			t.Fatalf("stream = %s", body)
		}
		if caught := strings.Index(body, "event: caught_up\n"); strings.Count(body, "event: caught_up\n") != 1 || caught < strings.Index(body, "id: 3\n") || caught > strings.Index(body, "id: 4\n") {
			t.Fatalf("caught_up must follow the backlog once: %s", body)
		}
		end := strings.Index(body, "event: end\ndata: ")
		if end < strings.Index(body, "id: 5\n") || w.Header().Get("Content-Type") != "text/event-stream" {
			t.Fatalf("stream must end after the last event: %s", body)
		}
		var frame struct {
			Seq  uint64         `json:"seq"`
			Data map[string]any `json:"data"`
		}
		line := body[strings.Index(body, "id: 4\nevent: conversation\ndata: ")+len("id: 4\nevent: conversation\ndata: "):]
		if err := json.Unmarshal([]byte(line[:strings.Index(line, "\n")]), &frame); err != nil || frame.Seq != 4 || frame.Data["text"] != "Message ø" {
			t.Fatalf("frame = %+v %v", frame, err)
		}
	})
}

// Credentials are rechecked while a quiet stream stays open: a revoked token
// closes it and releases its event waiter.
func TestConversationEventsStreamStopsWhenTokenIsRevoked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		mux, tokens := conversationTestHandler(t, fixture, "sessions:read")
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/v1/conversations/p1/events?after=0", nil)
		r.Header.Set("Authorization", "Bearer token")
		done := make(chan struct{})
		go func() { defer close(done); mux.ServeHTTP(w, r) }()
		time.Sleep(25 * time.Second)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("a quiet stream must stay open")
		default:
		}
		tokens.revoked.Store(true)
		time.Sleep(11 * time.Second)
		<-done
		if fixture.released.Load() == 0 {
			t.Fatal("the event waiter must be released")
		}
	})
	fixture := newPairServiceFixture()
	mux := conversationTestMux(t, fixture, "sessions:read")
	if w := pairCall(t, mux, "GET", "/v1/conversations/p1/events", "", map[string]string{"Last-Event-ID": "x"}); w.Code != 400 {
		t.Fatalf("bad cursor = %d", w.Code)
	}
	if w := pairCall(t, mux, "GET", "/v1/conversations/other/events", "", nil); w.Code != 404 {
		t.Fatalf("missing conversation = %d", w.Code)
	}
}

// slowStreamRecorder takes 100ms per write, like a slow client, and calls
// onWrite with each frame before it is written.
type slowStreamRecorder struct {
	*httptest.ResponseRecorder
	onWrite func(string)
}

func (w slowStreamRecorder) Write(data []byte) (int, error) {
	w.onWrite(string(data))
	time.Sleep(100 * time.Millisecond)
	return w.ResponseRecorder.Write(data)
}

// A long backlog is revalidated between frames, like a quiet stream.
func TestConversationEventsBacklogStopsWhenTokenIsRevoked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const backlog = 300 // 30 seconds of slow writes, three revalidation periods
		fixture := newPairServiceFixture()
		for seq := uint64(1); seq <= backlog; seq++ {
			fixture.events = append(fixture.events, conversation.Event{Seq: seq, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": "t"}})
		}
		fixture.pair.EventSeq, fixture.pair.Status = backlog, conversation.StatusStopped
		mux, tokens := conversationTestHandler(t, fixture, "sessions:read")
		w := slowStreamRecorder{ResponseRecorder: httptest.NewRecorder(), onWrite: func(frame string) {
			if strings.HasPrefix(frame, "id: 1\n") {
				tokens.revoked.Store(true)
			}
		}}
		r := httptest.NewRequest("GET", "/v1/conversations/p1/events?after=0", nil)
		r.Header.Set("Authorization", "Bearer token")
		mux.ServeHTTP(w, r)
		body := w.Body.String()
		if strings.Contains(body, "event: end") || strings.Contains(body, fmt.Sprintf("id: %d\n", backlog)) || fixture.released.Load() == 0 {
			t.Fatalf("a revoked stream kept replaying %d frames", strings.Count(body, "event: conversation"))
		}
	})
}

// The stream publishes every step of a delivery as it is stored, an unknown
// delivery included.
func TestConversationEventsPublishEveryDeliveryStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		kinds := []string{conversation.EventUserInput, conversation.EventMessageSending, conversation.EventMessageRequeued,
			conversation.EventMessageEdited, conversation.EventMessageUnknown}
		for seq, kind := range kinds {
			event := conversation.Event{ConversationID: "p1", Seq: uint64(seq + 1), Type: kind, Role: conversation.Peer, Data: map[string]any{"message_id": "m1", "to": "peer"}}
			if kind == conversation.EventMessageUnknown {
				event.Data = map[string]any{"message_id": "m1", "to": "peer", "reason": "process_exited"}
			}
			fixture.events = append(fixture.events, event)
		}
		fixture.pair.EventSeq, fixture.pair.Status = 5, conversation.StatusStopped
		w := pairCall(t, conversationTestMux(t, fixture, "sessions:read"), "GET", "/v1/conversations/p1/events", "", nil)
		frames := sseFrames(w.Body.String(), "conversation")
		if len(frames) != len(kinds) {
			t.Fatalf("stream:\n%s", w.Body.String())
		}
		for index, kind := range kinds {
			if frames[index]["type"] != kind || frames[index]["seq"] != float64(index+1) {
				t.Fatalf("frame %d = %v, want %s", index+1, frames[index], kind)
			}
		}
		if data, _ := frames[4]["data"].(map[string]any); data["reason"] != "process_exited" || data["message_id"] != "m1" {
			t.Fatalf("unknown delivery = %v", frames[4])
		}
	})
}

func TestConversationEventsResumeCompletePlanSnapshots(t *testing.T) {
	fixture := newPairServiceFixture()
	for i, tc := range []struct {
		role  conversation.Role
		items bson.A
	}{
		{conversation.Primary, bson.A{bson.D{{Key: "text", Value: "first"}, {Key: "status", Value: "pending"}}}},
		{conversation.Peer, bson.A{
			bson.D{{Key: "text", Value: "check"}, {Key: "status", Value: "completed"}},
			bson.D{{Key: "text", Value: "report"}, {Key: "status", Value: "in_progress"}},
		}},
		{conversation.Primary, bson.A{}},
	} {
		fixture.events = append(fixture.events, conversation.Event{
			ConversationID: "p1", Seq: uint64(i + 1), Type: conversation.EventAgentTodo,
			Role: tc.role, Agent: "codex", Generation: 2, ExecutionID: string(tc.role) + "-exec",
			TurnID: string(tc.role) + "-turn", Full: true, Data: map[string]any{"items": tc.items},
		})
	}
	fixture.pair.EventSeq, fixture.pair.Status = 3, conversation.StatusStopped
	w := pairCall(t, conversationTestMux(t, fixture, "sessions:read"), http.MethodGet,
		"/v1/conversations/p1/events", "", map[string]string{"Last-Event-ID": "1"})
	frames := sseFrames(w.Body.String(), "conversation")
	if w.Code != http.StatusOK || len(frames) != 2 {
		t.Fatalf("resume did not send seq 2 and 3: %d %s", w.Code, w.Body.String())
	}
	if frames[0]["seq"] != float64(2) || frames[0]["role"] != "peer" ||
		frames[0]["type"] != conversation.EventAgentTodo || frames[0]["agent"] != "codex" ||
		frames[0]["generation"] != float64(2) || frames[0]["execution_id"] != "peer-exec" || frames[0]["turn_id"] != "peer-turn" {
		t.Fatalf("bad peer Plan envelope: %v", frames[0])
	}
	payload, _ := json.Marshal(frames[0]["data"].(map[string]any)["items"])
	if string(payload) != `[{"status":"completed","text":"check"},{"status":"in_progress","text":"report"}]` {
		t.Fatalf("peer steps lost or reordered: %s", payload)
	}
	clear, ok := frames[1]["data"].(map[string]any)["items"].([]any)
	if frames[1]["seq"] != float64(3) || frames[1]["role"] != "primary" ||
		frames[1]["type"] != conversation.EventAgentTodo || !ok || len(clear) != 0 {
		t.Fatalf("empty replacement not streamed: %v", frames[1])
	}
}

// The old pair entry (/v1/pairs) is gone from the production handler: its
// paths get the answer of any missing API route, 404 for GET from the
// reserved /v1/ prefix and 405 with Allow for other methods, while the
// conversation routes registered next to it answer.
func TestRemovedPairRoutesAnswerAsMissingRoutes(t *testing.T) {
	authentication, err := auth.NewService(&archiveTokenStore{scopes: []string{"sessions:read", "sessions:write"}})
	if err != nil {
		t.Fatal(err)
	}
	config := readyHandlerConfig(NewReadiness(), "")
	config.Auth, config.Sessions, config.Conversations = authentication, &session.Service{}, newPairServiceFixture()
	handler, err := NewHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	key := map[string]string{"Idempotency-Key": "k1"}
	if w := pairCall(t, handler, "GET", "/v1/conversations/p1", "", nil); w.Code != 200 {
		t.Fatalf("the handler must serve conversations: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/v1/pairs/p1", "/v1/pairs/p1/events"} {
		if w := pairCall(t, handler, "GET", path, "", nil); w.Code != 404 || !strings.Contains(w.Body.String(), "API route not found") {
			t.Fatalf("GET %s = %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/v1/pairs", "/v1/pairs/p1/input", "/v1/pairs/p1/continue", "/v1/pairs/p1/stop"} {
		if w := pairCall(t, handler, "POST", path, `{"text":"hello"}`, key); w.Code != 405 || w.Header().Get("Allow") == "" {
			t.Fatalf("POST %s = %d Allow=%q %s", path, w.Code, w.Header().Get("Allow"), w.Body.String())
		}
	}
}

func TestConversationEventsOpenWhileTheMessengerProjectionIsUnconfirmed(t *testing.T) {
	fixture := newPairServiceFixture()
	fixture.getErr = conversation.ErrUnconfirmed
	fixture.publish(conversation.Event{Seq: 1, Type: conversation.EventConversationStatus, Data: map[string]any{"status": "stopped"}}, true)
	mux := conversationTestMux(t, fixture, "sessions:read")
	if w := pairCall(t, mux, http.MethodGet, "/v1/conversations/p1", "", nil); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("the snapshot requires confirmation: %d %s", w.Code, w.Body.String())
	}
	if w := pairCall(t, mux, http.MethodGet, "/v1/conversations/p1/events", "", nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "event: conversation") {
		t.Fatalf("the event stream can open: %d %s", w.Code, w.Body.String())
	}
}

func (f *pairServiceFixture) SessionConversations(_ context.Context, owner, id string) ([]conversation.HistoryConversation, error) {
	if owner != f.pair.OwnerID || id != "s1" {
		return nil, conversation.ErrNotFound
	}
	return []conversation.HistoryConversation{{ID: f.pair.ID, Status: f.pair.Status, Canonical: true}}, nil
}

func (f *pairServiceFixture) History(ctx context.Context, owner, id string, _ conversation.HistoryQuery) (conversation.HistoryPage, error) {
	_, err := f.Get(ctx, owner, id)
	return conversation.HistoryPage{Events: []json.RawMessage{}}, err
}

func (f *pairServiceFixture) HistoryFile(ctx context.Context, owner, id string, seq uint64) (string, []byte, error) {
	if _, err := f.Get(ctx, owner, id); err != nil {
		return "", nil, err
	}
	if seq != 1 {
		return "", nil, conversation.ErrNotFound
	}
	return "report.txt", []byte("verified content"), nil
}
