//go:build integration

package mongodb

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// Recovery selects a close that is stopping the sandbox's
// conversation; the admission fence also sees one waiting for its answer
// and one whose sandbox is deleted.
func TestPendingTabClosesSelectStoppingAndTheFenceSeesTheQuestion(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	for _, state := range []terminal.CloseState{terminal.CloseStopping, terminal.CloseClosing, terminal.CloseDeleting, terminal.CloseQuestion, terminal.CloseKept, terminal.CloseClosed, terminal.CloseFailed, terminal.CloseDeleted} {
		op := terminal.CloseOperation{ID: "close-" + string(state), OwnerID: "owner", SessionID: "sandbox", Key: string(state), State: state, CreatedAt: time.Now().UTC()}
		if err := store.SaveTabClose(ctx, op); err != nil {
			t.Fatal(err)
		}
	}
	states := func(filter terminal.CloseFilter) []string {
		t.Helper()
		ops, err := store.PendingTabCloses(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, op := range ops {
			got = append(got, string(op.State))
		}
		slices.Sort(got)
		return got
	}
	if got := states(terminal.CloseFilter{}); !slices.Equal(got, []string{"closing", "deleting", "stopping"}) {
		t.Fatalf("recovery selects %v", got)
	}
	if got := states(terminal.CloseFilter{OwnerID: "owner", SessionID: "sandbox", Fencing: true}); !slices.Equal(got, []string{"closing", "deleted", "deleting", "question", "stopping"}) {
		t.Fatalf("the fence sees %v", got)
	}
	if got := states(terminal.CloseFilter{OwnerID: "owner", SessionID: "other", Fencing: true}); len(got) != 0 {
		t.Fatalf("another sandbox's closes: %v", got)
	}
}

// The open conversation a sandbox close stops, by its owner and
// status, also one stored before open_session; none once it ended.
func TestOpenConversationIDOnFindsTheOwnersOpenConversation(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	insert := func(id, owner, sandbox string, status conversation.Status) {
		t.Helper()
		c := conversation.Conversation{ID: id, OwnerID: owner, IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64), SessionID: sandbox,
			Status: status, Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt", Effort: "high"}, State: conversation.AgentPending}}}
		if inserted, err := store.InsertConversation(ctx, c); err != nil || !inserted {
			t.Fatalf("insert %s = %v %v", id, inserted, err)
		}
	}
	insert("ended", "owner", "sandbox-a", conversation.StatusStopped)
	insert("failed", "owner", "sandbox-a", conversation.StatusFailed)
	if id, err := store.OpenConversationIDOn(ctx, "owner", "sandbox-a"); err != nil || id != "" {
		t.Fatalf("ended only = %q %v", id, err)
	}
	insert("other-owner", "other", "sandbox-b", conversation.StatusActive)
	if id, err := store.OpenConversationIDOn(ctx, "owner", "sandbox-b"); err != nil || id != "" {
		t.Fatalf("another owner's = %q %v", id, err)
	}
	// Stored by a release before open_session: found by its status.
	if _, err := store.database.Collection(ConversationsCollection).InsertOne(ctx, bson.M{"_id": "legacy", "owner_id": "owner", "idempotency_key": "legacy",
		"fingerprint": strings.Repeat("f", 64), "session_id": "sandbox-a", "status": "active", "revision": 1, "event_seq": 0,
		"agents": bson.A{bson.M{"role": "primary", "state": "ready"}}, "created_at": now, "updated_at": now, "activity_at": now}); err != nil {
		t.Fatal(err)
	}
	if id, err := store.OpenConversationIDOn(ctx, "owner", "sandbox-a"); err != nil || id != "legacy" {
		t.Fatalf("a conversation stored before open_session = %q %v", id, err)
	}
}

// storeConversations is the conversation engine on the store, as the
// Manager binds it to a sandbox close: the close looks its
// open conversation up in Mongo.
func storeConversations(t *testing.T, store *Store) terminal.Option {
	t.Helper()
	engine := conversation.NewService(store, nil, nil, nil)
	t.Cleanup(engine.Close)
	return terminal.WithCloseConversations(engine)
}

// closeFenceSandboxes is the sandbox service of a create that the close
// fence refuses: it returns the closing sandbox.
type closeFenceSandboxes struct{ record session.Record }

func (s closeFenceSandboxes) Create(context.Context, session.CreateRequest) (session.Record, error) {
	return s.record, nil
}
func (s closeFenceSandboxes) Get(context.Context, string, string) (session.Record, error) {
	return s.record, nil
}
func (s closeFenceSandboxes) List(context.Context, string) ([]session.Record, error) {
	return []session.Record{s.record}, nil
}

// The terminal service is the
// conversation engine's close fence; while a close of the sandbox waits for
// its answer, or once it deleted the sandbox, a create is refused with
// ErrSandboxClosing (not a panic) and stores nothing.
func TestTheTerminalCloseFenceRefusesAConversationCreate(t *testing.T) {
	store, tabs, _, _, record := closeRecoveryFixture(t)
	engine := conversation.NewService(store, closeFenceSandboxes{record}, nil, nil)
	t.Cleanup(engine.Close)
	engine.SetSessionFence(tabs)
	claude, _ := agents.Lookup("claude")
	for _, state := range []terminal.CloseState{terminal.CloseQuestion, terminal.CloseDeleted} {
		op := terminal.CloseOperation{ID: "close-" + string(state), OwnerID: "owner", SessionID: record.ID, Key: string(state), State: state, CreatedAt: time.Now().UTC()}
		if err := store.SaveTabClose(t.Context(), op); err != nil {
			t.Fatal(err)
		}
		key := "create-" + string(state)
		_, err := engine.Create(t.Context(), conversation.CreateRequest{OwnerID: "owner", IdempotencyKey: key, ProfileID: "profile", ProfileRevision: 1,
			Primary: conversation.AgentSpec{Kind: "claude", Model: claude.Models[0].ID, Effort: "high"}})
		if !errors.Is(err, conversation.ErrSandboxClosing) {
			t.Fatalf("create beside a %s close = %v", state, err)
		}
		if _, err := store.ConversationByIdempotencyKey(t.Context(), "owner", key); !errors.Is(err, conversation.ErrNotFound) {
			t.Fatalf("a refused create was stored: %v", err)
		}
		if err := store.database.Collection("tab_closes").FindOneAndDelete(t.Context(), bson.M{"_id": op.ID}).Err(); err != nil {
			t.Fatal(err)
		}
	}
}
