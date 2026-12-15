//go:build integration

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestSessionRecapFencesAndTerminalRebinding(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	sandbox := session.Record{ID: "recap-session", OwnerID: "owner", IdempotencyKey: "recap-create", RequestFingerprint: strings.Repeat("a", 64), Capabilities: []string{}, Status: session.StateReady, RuntimeReachable: true, ContainerID: "container", RuntimeIncarnation: "runtime", SandboxImage: "sha256:fixture", Lifecycle: session.NewLifecycle("recap-session", now), CreatedAt: now, UpdatedAt: now}
	saved, outcome, err := store.InsertSessionIntentRecord(ctx, sandbox, 0)
	if err != nil || outcome != session.LifecycleApplied {
		t.Fatal(outcome, err)
	}
	sandbox = saved
	value := &recap.Record{Summary: "Исправляем вход.", ThreadID: "private-thread", SourceExecutionID: "private-execution",
		UpdatedAt: now, CadenceBucket: 1, IdleEvent: "private-event", Cadence: &recap.Cadence{LastCompleted: "private-marker", Count: 4}}
	if ok, err := store.SaveSessionRecap(ctx, sandbox, nil, value); !ok || err != nil {
		t.Fatal(ok, err)
	}
	reread, err := store.SessionByID(ctx, sandbox.ID)
	if err != nil || reread.Recap == nil || reread.Recap.CadenceBucket != 1 ||
		reread.Recap.Cadence == nil || *reread.Recap.Cadence != *value.Cadence {
		t.Fatal(reread, err)
	}
	encoded, _ := json.Marshal(reread)
	if strings.Contains(string(encoded), "private-") {
		t.Fatal("private recap checkpoint leaked")
	}
	next := recap.Cadence{LastCompleted: "private-next", Count: 5}
	if ok, err := store.AdvanceRecapCadence(ctx, sandbox, nil, nil, reread.Recap, next); !ok || err != nil {
		t.Fatal("failed to advance the private checkpoint", ok, err)
	}
	advanced, err := store.SessionByID(ctx, sandbox.ID)
	if err != nil || advanced.Recap == nil || advanced.Recap.Cadence == nil || *advanced.Recap.Cadence != next ||
		advanced.Recap.Summary != reread.Recap.Summary || !advanced.Recap.UpdatedAt.Equal(reread.Recap.UpdatedAt) ||
		advanced.Recap.CadenceBucket != reread.Recap.CadenceBucket || advanced.ViewRevision != reread.ViewRevision {
		t.Fatal("cadence-only checkpoint changed the published recap", err)
	}
	if ok, err := store.AdvanceRecapCadence(ctx, sandbox, nil, nil, reread.Recap, recap.Cadence{LastCompleted: "stale-next", Count: 6}); ok || err != nil {
		t.Fatal("stale cadence checkpoint overwrote newer progress", ok, err)
	}
	stale := sandbox
	stale.RuntimeIncarnation = "old-runtime"
	if ok, err := store.SaveSessionRecap(ctx, stale, nil, value); ok || err != nil {
		t.Fatal("stale runtime wrote recap", ok, err)
	}
	tab := terminal.Record{ID: "recap-tab", Columns: 80, Rows: 24, RequestFingerprint: strings.Repeat("b", 64), ProcessProfileID: "profile", ProcessProfileDigest: strings.Repeat("c", 64), OwnerID: sandbox.OwnerID, SessionID: sandbox.ID, OperationID: "open", Generation: 1, State: terminal.StateRunning, RuntimeIncarnation: "runtime", LaunchKind: "codex", Title: "Codex", Argv: []string{"codex"}, Environment: []string{}, WorkingDir: "/workspace/repo", CreatedAt: now, Agent: &terminal.AgentMetadata{Kind: "codex", Binding: "thread-1", Activity: "idle", Revision: 1}}
	if _, err := store.InsertTerminal(ctx, tab); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.SaveSessionRecap(ctx, sandbox, &tab, value); !ok || err != nil {
		t.Fatal(ok, err)
	}
	metadata := *tab.Agent
	metadata.Revision++
	metadata.BindingState, metadata.ObserverState, metadata.ObservedAt = "bound", "available", &now
	if ok, err := store.UpdateTerminalAgent(ctx, tab.ID, tab.State, tab.Generation, tab.RuntimeIncarnation, metadata); !ok || err != nil {
		t.Fatal(ok, err)
	}
	current, err := store.TerminalByID(ctx, tab.ID)
	if err != nil || current.Recap == nil || current.RecapRevision != 1 ||
		current.Recap.Cadence == nil || *current.Recap.Cadence != *value.Cadence {
		t.Fatal("heartbeat erased recap", err)
	}
	metadata.Binding = "thread-2"
	metadata.Revision++
	later := now.Add(time.Second)
	metadata.ObservedAt = &later
	if ok, err := store.UpdateTerminalAgent(ctx, tab.ID, tab.State, tab.Generation, tab.RuntimeIncarnation, metadata); !ok || err != nil {
		t.Fatal(ok, err)
	}
	current, err = store.TerminalByID(ctx, tab.ID)
	if err != nil || current.Recap != nil || current.RecapRevision != 2 {
		t.Fatal("new conversation retained old recap", err)
	}
	if current.FirstAgentBoundAt == nil || !current.FirstAgentBoundAt.Equal(now) {
		t.Fatal("later bindings changed the first confirmed launch time", current.FirstAgentBoundAt)
	}
	if ok, err := store.SaveSessionRecap(ctx, sandbox, &tab, value); ok || err != nil {
		t.Fatal("old binding overwrote new conversation", ok, err)
	}
	offTab, err := store.UpdateTerminalRecapSetting(ctx, current, false)
	if err != nil || recap.Enabled(offTab.RecapEnabled) {
		t.Fatal("could not turn off tab recap", offTab.RecapEnabled, err)
	}
	onTab, err := store.UpdateTerminalRecapSetting(ctx, offTab, true)
	if err != nil || !recap.Enabled(onTab.RecapEnabled) {
		t.Fatal("could not turn tab recap back on", onTab.RecapEnabled, err)
	}
	if ok, err := store.SaveSessionRecap(ctx, sandbox, &current, value); ok || err != nil {
		t.Fatal("tab off-on admitted late output", ok, err)
	}
	if ok, err := store.SaveSessionRecap(ctx, sandbox, &onTab, value); !ok || err != nil {
		t.Fatal("current enabled tab could not publish", ok, err)
	}
	_, err = store.lifecycleCollection().UpdateOne(ctx, bson.M{"_id": sandbox.ID}, bson.M{"$set": bson.M{"status": session.StateDeleting}})
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := store.SaveSessionRecap(ctx, sandbox, nil, value); ok {
		t.Fatal("closing session accepted recap")
	}
	t.Run("headless_toggle_and_conversation_fence", func(t *testing.T) {
		sandbox.ID, sandbox.IdempotencyKey, sandbox.LaunchMode = "chat-recap", "chat-create", session.LaunchHeadless
		sandbox.Lifecycle = session.NewLifecycle(sandbox.ID, now)
		original, outcome, err := store.InsertSessionIntentRecord(ctx, sandbox, 0)
		if err != nil || outcome != session.LifecycleApplied {
			t.Fatal(outcome, err)
		}
		room := conversation.Conversation{ID: "recap-room", OwnerID: sandbox.OwnerID, SessionID: sandbox.ID,
			IdempotencyKey: "recap-room", Fingerprint: strings.Repeat("d", 64), Status: conversation.StatusActive,
			Revision: 1, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex"},
				State: conversation.AgentIdle, ConversationStarted: true, ConversationID: "the-thread", Generation: 1}}}
		if ok, err := store.InsertConversation(ctx, room); !ok || err != nil {
			t.Fatal(ok, err)
		}
		binding, err := store.RecapConversationSource(ctx, sandbox.OwnerID, sandbox.ID)
		if err != nil || binding.Primary.Thread != "the-thread" || binding.Primary.Kind != "codex" {
			t.Fatal(binding, err)
		}
		if ok, err := store.SaveConversationRecap(ctx, original, binding, value); !ok || err != nil {
			t.Fatal("could not persist original recap", ok, err)
		}
		header, endHeader, err := store.BeginRecapHeader(ctx, sandbox.OwnerID, sandbox.ID, value.Summary)
		if err != nil || header == nil {
			t.Fatal("could not register the current header", err)
		}
		defer endHeader()
		run, end, err := store.BeginRecapGeneration(ctx, original, []*terminal.Record{nil})
		if err != nil || run == nil {
			t.Fatal("legacy enabled source did not admit generation", err)
		}
		defer end()
		off, err := store.UpdateSessionRecapSetting(ctx, original, false)
		if err != nil || off.RecapEnabled == nil || *off.RecapEnabled || off.RecapSettingRevision != 1 || run.Err() == nil {
			t.Fatalf("off did not persist and cancel: %+v, %v, run=%v", off.RecapEnabled, err, run.Err())
		}
		if header.Err() == nil {
			t.Fatal("off did not cancel a registered header")
		}
		if stale, _, err := store.BeginRecapHeader(ctx, sandbox.OwnerID, sandbox.ID, value.Summary); err != nil || stale != nil {
			t.Fatal("off admitted stale queued recap text", err)
		}
		confirmed, err := store.UpdateSessionRecapSetting(ctx, original, true)
		if !errors.Is(err, recap.ErrRevisionConflict) || confirmed.RecapEnabled == nil || *confirmed.RecapEnabled {
			t.Fatal("stale toggle did not return the saved value", confirmed.RecapEnabled, err)
		}
		on, err := store.UpdateSessionRecapSetting(ctx, off, true)
		if err != nil || on.RecapEnabled == nil || !*on.RecapEnabled || on.RecapSettingRevision != 2 {
			t.Fatal("on did not persist", on.RecapEnabled, err)
		}
		if ok, err := store.SaveConversationRecap(ctx, original, binding, value); ok || err != nil {
			t.Fatal("off-on admitted late output", ok, err)
		}

		room.Revision++
		room.Participants[0].Generation++
		room.Participants[0].ConversationID = "new-thread"
		if ok, err := store.ReplaceConversation(ctx, room); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := store.SaveConversationRecap(ctx, on, binding, value); ok || err != nil {
			t.Fatal("replaced primary admitted late output", ok, err)
		}
		current, err := store.RecapConversationSource(ctx, sandbox.OwnerID, sandbox.ID)
		if err != nil || current.Primary.Generation != 2 {
			t.Fatal(current, err)
		}
		if ok, err := store.SaveConversationRecap(ctx, on, current, value); !ok || err != nil {
			t.Fatal("current primary could not publish", ok, err)
		}
		room.Revision++
		room.Status = conversation.StatusStopped
		if ok, err := store.ReplaceConversation(ctx, room); !ok || err != nil {
			t.Fatal(ok, err)
		}
		room.ID, room.IdempotencyKey, room.Status, room.Revision = "another-room", "another-room", conversation.StatusActive, 1
		if ok, err := store.InsertConversation(ctx, room); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if ok, err := store.SaveConversationRecap(ctx, on, current, value); ok || err != nil {
			t.Fatal("new chat admitted previous chat output", ok, err)
		}
		t.Run("lost_toggle_acknowledgement", func(t *testing.T) {
			admin := store.client.Database("admin")
			err := admin.RunCommand(ctx, bson.D{{Key: "configureFailPoint", Value: "failCommand"},
				{Key: "mode", Value: bson.M{"times": 1}}, {Key: "data", Value: bson.M{
					"failCommands":      bson.A{"findAndModify"},
					"writeConcernError": bson.M{"code": 64, "errmsg": "fixture lost recap toggle acknowledgement"},
				}}}).Err()
			var command mongo.CommandError
			if errors.As(err, &command) && command.Code == 59 && os.Getenv("PANDBOX_E2E_FAMILY") == "" {
				t.Skip("local Mongo has no failCommand fixture")
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = admin.RunCommand(context.Background(), bson.D{{Key: "configureFailPoint", Value: "failCommand"}, {Key: "mode", Value: "off"}}).Err()
			})
			saved, err := store.UpdateSessionRecapSetting(ctx, on, false)
			if err != nil || saved.RecapEnabled == nil || *saved.RecapEnabled || saved.RecapSettingRevision != 3 {
				t.Fatalf("lost ACK did not confirm the one committed toggle: flag=%v revision=%d err=%v", saved.RecapEnabled, saved.RecapSettingRevision, err)
			}
		})
	})
	t.Run("owner_default_is_revisioned", func(t *testing.T) {
		if _, err := store.InstallationID(ctx); err != nil {
			t.Fatal(err)
		}
		first, err := store.LoadRecapDefault(ctx, "owner")
		if err != nil || first.Enabled || first.Revision != 0 {
			t.Fatal(first, err)
		}
		saved, err := store.SaveRecapDefault(ctx, "owner", 0, true)
		if err != nil || !saved.Enabled || saved.Revision != 1 {
			t.Fatal(saved, err)
		}
		if _, err := store.SaveRecapDefault(ctx, "owner", 0, false); !errors.Is(err, recap.ErrRevisionConflict) {
			t.Fatal("default accepted stale CAS", err)
		}
		if other, err := store.LoadRecapDefault(ctx, "another-owner"); err != nil || other != (recap.Setting{}) {
			t.Fatal("default crossed owners", other, err)
		}
	})
}
