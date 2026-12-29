//go:build integration

package mongodb

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/httpapi"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

type closeAdmissionDependencies struct{}

func (closeAdmissionDependencies) Check(context.Context) error { return nil }

// closeAdmissionAPI is the Manager's HTTP API on Mongo with the production
// conversation engine bound to the terminal service's close fence.
// The post method creates a conversation with the service token.
type closeAdmissionAPI struct {
	store   *Store
	handler http.Handler
	token   string
}

func newCloseAdmissionAPI(t *testing.T) closeAdmissionAPI {
	t.Helper()
	store, tabs, preferences, runtime, _ := closeRecoveryFixture(t)
	sessions, err := session.NewService(store, runtime, terminalOpenBoundaryProvisioner{}, terminalOpenBoundaryImages{})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	executions, err := execution.NewService(store, sessions, runtime, 1, logger)
	if err != nil {
		t.Fatal(err)
	}
	engine := conversation.NewService(store, sessions, executions, logger)
	t.Cleanup(engine.Close)
	engine.SetSessionFence(tabs)
	if err := engine.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, token, err := preferences.CreateServiceToken(t.Context(), "close-admission", []string{"sessions:write", "sessions:read", "executions:write"})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := httpapi.NewHandler(httpapi.HandlerConfig{Readiness: httpapi.NewReadiness(), Dependencies: closeAdmissionDependencies{},
		DependencyCheckTimeout: time.Second, Auth: preferences, Sessions: sessions, Executions: executions, Terminals: tabs, Conversations: engine, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	return closeAdmissionAPI{store: store, handler: handler, token: token}
}

// sandbox stores a headless sandbox of owner in state (ready for work when
// ready) with the agents of a conversation.
func (a closeAdmissionAPI) sandbox(t *testing.T, id, owner string, state session.State) {
	t.Helper()
	codex, _ := agents.Lookup(agents.Codex)
	now := time.Now().UTC().Truncate(time.Millisecond)
	record := session.Record{ID: id, OwnerID: owner, ContainerID: "container-" + id, Capabilities: []string{codex.Capability}, IdempotencyKey: id,
		RequestFingerprint: strings.Repeat("c", 64), Status: state, RuntimeReachable: true, LaunchMode: session.LaunchHeadless, SandboxImage: "sha256:base",
		Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
	if outcome, err := a.store.InsertSessionIntent(t.Context(), record, 0); err != nil || outcome != session.LifecycleApplied {
		t.Fatalf("insert sandbox %s = %s %v", id, outcome, err)
	}
}

// closing stores a close of the owner's sandbox in state.
func (a closeAdmissionAPI) closing(t *testing.T, sandbox string, state terminal.CloseState) {
	t.Helper()
	op := terminal.CloseOperation{ID: "close-" + sandbox, OwnerID: auth.OwnerID, SessionID: sandbox, Key: "close-" + sandbox, State: state, Last: true, CreatedAt: time.Now().UTC()}
	if err := a.store.SaveTabClose(t.Context(), op); err != nil {
		t.Fatal(err)
	}
}

// adopt posts an adoption of sandbox with key and returns the answer.
func (a closeAdmissionAPI) adopt(t *testing.T, sandbox, key string) *httptest.ResponseRecorder {
	t.Helper()
	codex, _ := agents.Lookup(agents.Codex)
	body := `{"session_id":"` + sandbox + `","participants":[{"role":"primary","agent":{"kind":"codex","model":"` + codex.Models[0].ID +
		`","effort":"high"},"native_conversation_id":"11111111-1111-4111-8111-111111111111"}]}`
	return a.post("/v1/conversations", key, body)
}

func (a closeAdmissionAPI) post(path, key, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+a.token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, r)
	return w
}

func answers(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if w.Code != status || !strings.Contains(w.Body.String(), code) {
		t.Fatalf("answer = %d %s, want %d %s", w.Code, w.Body.String(), status, code)
	}
}

// An adoption
// of a sandbox whose close is under way answers 409 sandbox_closing even
// where it would be busy (its conversation still open while the close is
// stopping, deleting, deleted) and in a question without a conversation;
// another owner's sandbox is not found; a key accepted before the close is
// replayed (202, the same conversation).
func TestConversationAdmissionBesideASandboxCloseOverHTTP(t *testing.T) {
	api := newCloseAdmissionAPI(t)
	now := time.Now().UTC().Truncate(time.Millisecond)

	api.sandbox(t, "stopping", auth.OwnerID, session.StateReady)
	live := conversation.Conversation{ID: "live", OwnerID: auth.OwnerID, IdempotencyKey: "live", Fingerprint: strings.Repeat("f", 64), SessionID: "stopping",
		OpenSession: "stopping", Status: conversation.StatusActive, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
		Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high"}, State: conversation.AgentIdle}}}
	if inserted, err := api.store.InsertConversation(t.Context(), live); err != nil || !inserted {
		t.Fatalf("live conversation = %v %v", inserted, err)
	}
	answers(t, api.adopt(t, "stopping", "a-stopping-before"), http.StatusConflict, "sandbox_busy")
	api.closing(t, "stopping", terminal.CloseStopping)
	answers(t, api.adopt(t, "stopping", "a-stopping"), http.StatusConflict, "sandbox_closing")

	for _, c := range []struct {
		state   session.State
		closing terminal.CloseState
	}{{session.StateDeleting, terminal.CloseDeleting}, {session.StateDeleted, terminal.CloseDeleted}, {session.StateReady, terminal.CloseQuestion}} {
		id := string(c.closing)
		api.sandbox(t, id, auth.OwnerID, c.state)
		api.closing(t, id, c.closing)
		answers(t, api.adopt(t, id, "a-"+id), http.StatusConflict, "sandbox_closing")
	}

	api.sandbox(t, "foreign", "other", session.StateReady)
	api.closing(t, "foreign", terminal.CloseQuestion)
	answers(t, api.adopt(t, "foreign", "a-foreign"), http.StatusNotFound, "not_found")

	api.sandbox(t, "replayed", auth.OwnerID, session.StateReady)
	accepted := api.adopt(t, "replayed", "a-replayed")
	answers(t, accepted, http.StatusAccepted, `"id"`)
	api.closing(t, "replayed", terminal.CloseStopping)
	again := api.adopt(t, "replayed", "a-replayed")
	answers(t, again, http.StatusAccepted, `"id"`)
	if conversationID(accepted.Body.String()) != conversationID(again.Body.String()) {
		t.Fatalf("a replay answered another conversation: %s / %s", accepted.Body.String(), again.Body.String())
	}
	answers(t, api.adopt(t, "replayed", "a-replayed-new"), http.StatusConflict, "sandbox_closing")
}

func conversationID(body string) string {
	_, rest, _ := strings.Cut(body, `"id":"`)
	id, _, _ := strings.Cut(rest, `"`)
	return id
}
