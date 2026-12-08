package mattermost

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestStatusPostUsesTheFreshRoomSnapshot(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	postRoomCommand(w, r, "status-first", "", "status")
	f.snapshot.Participants[1].Spec.Model = "gpt-6.2-astra"
	postRoomCommand(w, r, "status-second", "", " \t/StAtUs\n")
	messages := f.messages()
	if len(f.sent) != 0 || len(messages) != 2 || !strings.Contains(messages[0], "GPT-6.1 Sol") ||
		!strings.Contains(messages[1], "GPT-6.2 Astra") || r.interaction != nil {
		t.Fatalf("expected fresh status, without ordinary input or a room post: %v", messages)
	}
}

func TestStatusShowsOnlyTheCurrentLinkAccessPause(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	link := f.link.link
	checkpoint, err := f.link.MattermostCheckpoint(t.Context(), link)
	if err != nil {
		t.Fatal(err)
	}
	recovery := w.recoveryFor(link, checkpoint.Generation, w.boundUser())
	recovery.beginAccessPause(1, outputAccessDenied)
	r.outputRecovery.Store(recovery)
	postRoomCommand(w, r, "status-paused", "", "status")
	f.link.mu.Lock()
	f.link.cursor.Generation = "relinked"
	f.link.mu.Unlock()
	postRoomCommand(w, r, "status-relinked", "", "status")
	messages := f.messages()
	if len(messages) != 2 || !strings.Contains(messages[0], "Chat delivery is paused") ||
		strings.Contains(messages[0], "Resume output") || strings.Contains(messages[1], "Chat delivery is paused") ||
		r.interaction != nil {
		t.Fatalf("status rendered stale or interactive delivery state: %v", messages)
	}
}

func TestStatusPostLeavesOtherMessagesForTheAgent(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	for _, wire := range []string{
		`{"message":"status","root_id":"thread-root"}`,
		`{"message":"status please"}`,
		`{"message":"//status"}`,
	} {
		var p post
		if err := json.Unmarshal([]byte(wire), &p); err != nil {
			t.Fatal(err)
		}
		if w.handleRoomCommand(t.Context(), r, f.link.link, p, commandWord(p)) || len(f.messages()) != 0 {
			t.Fatalf("ordinary post was intercepted as Status: %s", wire)
		}
	}
}

func TestAttachedStatusIsHandledAsCommand(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	w.onPost(r, post{ID: "status-with-file", UserID: "new-owner", ChannelID: r.id, Message: " /StaTus ", FileIDs: []string{"unused-file"}})
	messages := f.messages()
	if len(f.sent) != 0 || len(messages) != 1 || !strings.Contains(messages[0], "Primary · Claude") {
		t.Fatalf("attached command reached ordinary input: messages=%v sends=%v", messages, f.sent)
	}
}

func TestStatusPostConsumesTheCommandWithoutReadingAnUnauthorizedRoom(t *testing.T) {
	for _, test := range []struct {
		name, user string
		member     bool
	}{
		{"owner outside the channel", "new-owner", false},
		{"another channel member", "other-user", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, r := newRoomSettingsFixture(t, true)
			f.ownerMember.Store(test.member)
			w.onPost(r, post{ID: "status-post", UserID: test.user, ChannelID: r.id, Message: "status"})
			if f.reads != 0 || len(f.messages()) != 0 || len(f.sent) != 0 {
				t.Fatalf("status accessed the room without authorization: reads=%d, messages=%v, sends=%v", f.reads, f.messages(), f.sent)
			}
		})
	}
}

func TestStatusPostReportsUnconfirmedMembershipAndKeepsCurrentForm(t *testing.T) {
	f, w, r := newRoomSettingsFixture(t, true)
	postRoomCommand(w, r, "model", "peer-root", "model")
	button := roomButton(t, w, r, "Confirm")
	reads := f.reads
	f.memberError.Store(true)
	postRoomCommand(w, r, "status", "", "status")
	messages := f.messages()
	if f.reads != reads || len(f.sent) != 0 || len(messages) != 2 || !strings.Contains(messages[1], "could not verify access") {
		t.Fatalf("expected a retry notice without reading or sending: reads=%d messages=%v sends=%v", f.reads, messages, f.sent)
	}
	if roomButton(t, w, r, "Confirm") != button {
		t.Fatal("the active form was replaced")
	}
}

func TestSoloStatusThreadIsNotSentToTheAgent(t *testing.T) {
	p := post{ID: "reply", UserID: "new-owner", ChannelID: "room", RootID: "thread-root", Message: "status"}
	f := fileFixture(t, p, nil, true, false)
	f.worker.onPost(f.worker.room(p.ChannelID), p)
	if notice := inboundReceive(t, f.notices); !strings.HasPrefix(notice, "Only top-level messages") || len(f.input) != 0 {
		t.Fatalf("Solo thread: notice=%q admissions=%d", notice, len(f.input))
	}
}

func TestRoomStatusReportsLegacyDetailsAndKeepsRawFailuresOut(t *testing.T) {
	now := time.Date(2026, time.November, 21, 12, 0, 0, 0, time.UTC)
	started := now.Add(-42 * time.Second)
	duration, zero := int64(3100), int64(0)
	snapshot := conversation.Snapshot{ID: "status-room", Status: "active",
		Participants: []conversation.ParticipantSnapshot{
			{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.2-sol", Effort: "medium"},
				State: conversation.AgentWorking, StateReason: "private state reason", NativeConversationID: "native-thread-id-more",
				ActiveTools: []conversation.ActiveTool{{Input: "secret tool input"}}, Process: &conversation.ProcessInfo{StartedAt: &started, CLIVersion: "0.176.0"},
				Stream:      &conversation.StreamHealth{State: conversation.StreamAttached},
				LastTurn:    &conversation.LastTurn{Status: "failed", DurationMS: &duration, Failure: "private error", Selection: conversation.Selection{Model: "gpt-6.1-sol", Effort: "low"}},
				UsageTotals: conversation.UsageTotals{Usage: conversation.Usage{InputTokens: &zero}, Incomplete: []string{"input_tokens"}}},
			{Role: conversation.Peer, Agent: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"},
				State: conversation.AgentReady, BackgroundTasks: []string{"one"},
				Stream: &conversation.StreamHealth{State: conversation.StreamReconnecting, Since: started},
				Observation: &execution.Observation{PendingBoundary: "provider_model_request_pending", PendingSince: &started,
					PendingOperations: []appRuntime.PendingOperation{{Boundary: "provider_model_request_pending"}}}},
		}}
	cards := statusCards(snapshot, "carme", now)
	if len(cards) != 2 || cards[0].Title != "Primary · Codex" || cards[1].Title != "Peer · Claude" {
		t.Fatalf("status attachments = %+v", cards)
	}
	for i, want := range []map[string]string{
		{"Project": "`/workspace/repo`", "Model": "GPT-6.2 Sol", "Reasoning": "Medium",
			"Sandbox": "carme", "Uptime": "42s", "Version": "v0.176.0", "Thread": "native-thread-id-more",
			"Connection to the agent": "connected", "Connection to Pandbox": "connected",
			"Last turn": "failed · 3.1s · GPT-6.1 Sol · Low · unknown in / unknown out",
			"Tokens In": "≈0 (incomplete)", "Tokens Out": "unknown"},
		{"Model": "Opus 5.5", "Activity": "Working", "Tokens In": "unknown", "Tokens Out": "unknown",
			"Connection to the agent": "lost since 11:59:18 UTC, reconnecting",
			"Observation":             "waiting for the model since 11:59:18 UTC (42s as of 12:00:00 UTC) · 1 known pending operation"},
	} {
		got := make(map[string]string)
		for _, field := range cards[i].Fields {
			got[field.Title] = field.Value
		}
		for field, value := range want {
			if got[field] != value {
				t.Errorf("%s %s = %q, want %q", cards[i].Title, field, got[field], value)
			}
		}
	}
	for _, private := range []string{"private", "secret"} {
		if strings.Contains(fmt.Sprint(cards), private) {
			t.Errorf("status exposed %q in %+v", private, cards)
		}
	}
}
