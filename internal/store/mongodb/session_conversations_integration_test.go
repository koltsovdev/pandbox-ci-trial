//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestSessionConversationsBatchProjectsLatestOwnerConversation(t *testing.T) {
	store := pairMongoStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	seedProviderSandbox(t, store, "pair", now)
	seedProviderSandbox(t, store, "solo", now)
	seedProviderSandbox(t, store, "empty", now)
	seedProviderSandbox(t, store, "api", now)
	seedProviderSandbox(t, store, "conflict", now)
	create := func(id, session, owner, reason string, offset time.Duration, paired bool) {
		t.Helper()
		participants := []conversation.Participant{{Role: conversation.Primary}}
		if paired {
			participants = append(participants, conversation.Participant{Role: conversation.Peer})
		}
		value := conversation.Conversation{
			ID: id, SessionID: session, OwnerID: owner, IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64),
			Status: conversation.StatusStopped, StatusReason: reason, Participants: participants, Revision: 1,
			CreatedAt: now.Add(offset), UpdatedAt: now.Add(offset), ActivityAt: now.Add(2 * offset),
		}
		if reason == "not_admitted" {
			value.Status = conversation.StatusFailed
		}
		if ok, err := store.InsertConversation(t.Context(), value); err != nil || !ok {
			t.Fatalf("insert %s: %v %v", id, ok, err)
		}
	}
	create("old-solo", "pair", "owner", "", time.Second, false)
	create("active-pair", "pair", "owner", "", 2*time.Second, true)
	create("foreign", "pair", "other", "", 3*time.Second, false)
	create("sealed-key", "pair", "owner", "not_admitted", 4*time.Second, false)
	create("current-solo", "solo", "owner", "", 3*time.Second, false)
	create("plain-api", "api", "owner", "", time.Second, false)
	create("foreign-api", "api", "other", "", 2*time.Second, false)
	create("ambiguous", "conflict", "owner", "", time.Second, false)
	create("belongs-to-other", "empty", "other", "", time.Second, true)
	create("without-owner-sandbox", "unknown", "owner", "", time.Second, true)

	ids := []string{"pair", "empty", "unknown"}
	for i := range 125 {
		ids = append(ids, fmt.Sprintf("absent-%d", i))
	}
	ids = append(ids, "solo", "api", "conflict") // next bounded batch
	links := chatintegrations.ConversationLinks{
		Mattermost: map[string]bool{"old-solo": true, "foreign-api": true, "ambiguous": true},
		Telegram:   map[string]bool{"current-solo": true, "sealed-key": true, "ambiguous": true},
	}
	got, err := store.SessionConversations(t.Context(), "owner", ids, links)
	if err != nil || len(got) != 4 || got["pair"].Mode != "pair" || !got["pair"].ActivityAt.Equal(now.Add(4*time.Second)) ||
		got["solo"].Mode != "solo" || !got["solo"].ActivityAt.Equal(now.Add(6*time.Second)) ||
		got["pair"].Integration != chatintegrations.IntegrationMattermost || got["solo"].Integration != chatintegrations.IntegrationTelegram ||
		got["api"].Integration != chatintegrations.IntegrationAPI || got["conflict"].Integration != chatintegrations.IntegrationUnknown {
		t.Fatalf("metadata = %+v, err = %v", got, err)
	}
	foreign, err := store.SessionConversations(t.Context(), "other", ids, links)
	if err != nil || len(foreign) != 0 {
		t.Fatalf("foreign metadata = %+v, err = %v", foreign, err)
	}
	links.Unavailable = true
	got, err = store.SessionConversations(t.Context(), "owner", []string{"pair", "api"}, links)
	if err != nil || got["pair"].Integration != chatintegrations.IntegrationMattermost || got["api"].Integration != chatintegrations.IntegrationUnknown {
		t.Fatalf("metadata during a link read failure = %+v, err = %v", got, err)
	}
}

type activityWorkspaceSource struct {
	*Store
	failed atomic.Bool
}

func (*activityWorkspaceSource) ListTerminals(context.Context, string, string) ([]terminal.Record, int, string, error) {
	return nil, 0, "", nil
}

func (s *activityWorkspaceSource) SessionConversations(ctx context.Context, owner string, ids []string) (map[string]workspace.SessionConversation, error) {
	if s.failed.Load() {
		return nil, errors.New("metadata read failed")
	}
	return s.Store.SessionConversations(ctx, owner, ids, chatintegrations.ConversationLinks{Mattermost: map[string]bool{"open": true}})
}

func TestOpenConversationActivityThroughWorkspace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := pairMongoStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	room := seedProviderSandbox(t, store, "activity-room", now)
	pending := now.Add(-3 * time.Minute)
	observation := &appRuntime.ExecutionObservation{ExecutionID: "provider", State: "progressing", PendingBoundary: "provider_tool_pending", PendingSince: &pending}
	if _, err := store.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": room.ID}, bson.M{"$set": bson.M{
		"launch_mode": session.LaunchHeadless, "title": "Build a preview", "active_executions": 1, "execution_observation": observation,
	}}); err != nil {
		t.Fatal(err)
	}
	current := conversation.Conversation{ID: "open", OwnerID: room.OwnerID, SessionID: room.ID, OpenSession: room.ID, Status: conversation.StatusActive,
		IdempotencyKey: "open", Fingerprint: strings.Repeat("f", 64), Revision: 1, CreatedAt: now, ActivityAt: now, Participants: []conversation.Participant{{
			Role: conversation.Primary, State: conversation.AgentWorking, ExecutionID: "provider", Spec: conversation.AgentSpec{Kind: "claude"},
		}}}
	history := current.Clone()
	history.ID, history.IdempotencyKey, history.OpenSession, history.Status, history.CreatedAt = "history", "history", "", conversation.StatusStopped, now.Add(time.Second)
	history.Participants[0].State, history.Participants[0].ExecutionID = conversation.AgentIdle, "retired"
	for _, record := range []conversation.Conversation{current, history} {
		if ok, err := store.InsertConversation(ctx, record); err != nil || !ok {
			t.Fatalf("insert %s: %t %v", record.ID, ok, err)
		}
	}
	adapter := &activityWorkspaceSource{Store: store}
	cfg := workspace.DefaultConfig()
	cfg.RefreshEvery, cfg.ActivityEvery = time.Hour, 10*time.Millisecond
	manager, err := workspace.NewManager(ctx, adapter, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	stream, err := manager.Subscribe(ctx, room.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	read := func(frameType string) workspace.Session {
		t.Helper()
		for {
			raw, err := stream.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var frame struct {
				Type, Kind, ID string
				Data           json.RawMessage
			}
			if err := json.Unmarshal(raw, &frame); err != nil {
				t.Fatal(err)
			}
			if frame.Type == frameType && frame.Kind == "session" && frame.ID == room.ID {
				var row workspace.Session
				if err := json.Unmarshal(frame.Data, &row); err != nil {
					t.Fatal(err)
				}
				if row.ActiveExecutions != 1 || row.LastActivityAt == nil || !row.LastActivityAt.Equal(now) {
					t.Fatalf("process count or ordering time changed: %s", frame.Data)
				}
				return row
			}
		}
	}
	assertWorking := func(row workspace.Session, want, boundObservation bool) {
		t.Helper()
		if row.ConversationActivity == nil || row.ConversationActivity.Working == nil || *row.ConversationActivity.Working != want ||
			(row.ExecutionObservation != nil) != boundObservation {
			t.Fatalf("working=%v, bound observation=%v: %+v", want, boundObservation, row)
		}
	}
	save := func() workspace.Session {
		t.Helper()
		current.Revision++
		if ok, err := store.ReplaceConversation(ctx, current); err != nil || !ok {
			t.Fatalf("save: %t %v", ok, err)
		}
		manager.InvalidateConversationActivity(room.OwnerID, room.ID)
		return read("resource.upsert")
	}
	assertWorking(read("snapshot.chunk"), true, true)
	p := &current.Participants[0]
	p.State = conversation.AgentReady
	assertWorking(save(), false, false)
	current.Participants = append(current.Participants, conversation.Participant{Role: conversation.Peer, State: conversation.AgentWorking, ExecutionID: "peer-provider"})
	assertWorking(save(), true, false) // The Ready primary's progress is not the peer's work.
	current.Participants = current.Participants[:1]
	p = &current.Participants[0]
	p.Background = []string{"background command"}
	assertWorking(save(), true, true)
	p.Background, p.Gapped, p.ExecutionID = nil, false, "replacement"
	assertWorking(save(), false, false)
	p.Gapped = true // Claude cannot rule out background work after a gap.
	assertWorking(save(), true, false)
	p.Gapped = false
	assertWorking(save(), false, false)
	p.BackgroundOverflow = true
	assertWorking(save(), true, false)
	adapter.failed.Store(true)
	manager.InvalidateConversationActivity(room.OwnerID, room.ID)
	if row := read("resource.upsert"); !row.RuntimeReachable || row.ConversationActivity == nil || row.ConversationActivity.Working != nil || row.ExecutionObservation != nil {
		t.Fatalf("failed metadata read: %+v", row)
	}
	adapter.failed.Store(false)
	current.Status, current.OpenSession = conversation.StatusStopped, ""
	if row := save(); row.ConversationActivity != nil {
		t.Fatalf("standalone sandbox: %+v", row)
	}
}
