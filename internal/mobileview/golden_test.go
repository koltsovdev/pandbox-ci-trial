package mobileview

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

var update = flag.Bool("update", false, "rewrite the golden mobile examples in testdata")

// Golden compares value, encoded as the server sends it, with the example
// in testdata. The examples are the mobile contract; the app's parsing
// tests use copies of them, each naming the commit it was copied from. A
// change here is a change of that contract. Run
// `go test ./internal/mobileview -update` to rewrite them deliberately.
func Golden(t *testing.T, dir, name string, value any) {
	t.Helper()
	got, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join(dir, name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v (run with -update to create it)", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s differs from the encoded value:\n%s", path, got)
	}
}

func exampleTime(minute int) time.Time {
	return time.Date(2026, 12, 2, 12, minute, 0, 0, time.UTC)
}

// exampleSession sets every field the view can carry.
func exampleSession() session.Record {
	enabled := true
	ready := exampleTime(2)
	report := session.CloseReport{Clean: false, ModifiedFiles: []string{"internal/app/main.go"}, UntrackedFiles: []string{"notes.txt"},
		IgnoredFiles: []string{"build/out.log"}, LocalCommits: []string{"3f2a1c0 Fix the build"}, Stashes: []string{},
		AheadBy: 1, HasUpstream: true}
	record := session.Record{ID: "session-7f3c", Title: "Fix the build", Status: session.StateReady, ReadyForWork: true,
		LaunchMode: session.LaunchHeadless, ViewRevision: 42, CreatedAt: exampleTime(0), UpdatedAt: exampleTime(5), FirstWorkReadyAt: &ready,
		DisplayIdentity: &session.DisplayIdentity{Name: "Amber", ColorKey: "amber", PaletteVersion: 1, Background: "#F5A524", Foreground: "#1A1A1A"},
		RepositoryID:    "gitlab:1234", RepositoryPath: "group/project", ProfileID: "profile-1a2b",
		AgentSelection: &session.AgentSelection{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"},
		Tools:          []session.Tool{{Name: "go", Version: "1.26.1"}, {Name: "node", Version: "24.3.0"}},
		Recap:          &recap.Record{Summary: "Build fixed; tests running.", UpdatedAt: exampleTime(4)}, RecapEnabled: &enabled,
		RuntimeReachable: true, ActiveExecutions: 1,
		Provisioning: &session.ProvisioningProjection{State: "ready"},
		Recovery:     &session.RecoveryProjection{State: "recovered", ReasonCode: "runtime_restarted"},
	}
	record.Lifecycle.PendingDelete = &session.DeleteIntent{OperationID: "op-b", RequestedAt: exampleTime(6)}
	record.Lifecycle.LastDeleteResult = &session.DeleteResult{OperationID: "op-a", Outcome: "rejected", Reason: "workspace_not_clean",
		Report: &report, CompletedAt: exampleTime(3)}
	return record
}

func exampleProfile() environment.Profile {
	percentage := 60
	next, started, exit := exampleTime(9), exampleTime(7), 1
	definition := environment.Definition{ComponentOrder: []string{"tool:go", "service:mongo"},
		Tools:    []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}},
		Services: []environment.ServiceChoice{{ID: "mongo", Selector: environment.Selector{Kind: environment.SelectLatest}}}}
	ready := &environment.Resolution{ValidUntil: exampleTime(30), EnvironmentFingerprint: "5b0c97d2e41f",
		Tools:    []environment.Tool{{ID: "go", Version: "1.26.1"}},
		Services: []environment.Service{{ID: "mongo", Version: "8.0.4", MongoMode: "replica_set"}},
		Browser:  &environment.BrowserChoice{ID: "chromium", Version: "140.0.7339.80"}}
	desired := *ready
	desired.EnvironmentFingerprint = "c81e60a7f935"
	return environment.Profile{ID: "profile-1a2b", Name: "Go and Mongo", Revision: 3, Status: "preparing",
		CreatedAt: exampleTime(0), UpdatedAt: exampleTime(8), Definition: definition,
		Candidate: &environment.Candidate{Definition: definition, State: "verifying"},
		Admission: &environment.Admission{State: "admitted", NextAttemptAt: &next},
		Preparation: &environment.Preparation{Identity: "prep-9c1d", ProfileRevision: 3, State: "running", Stage: "service_images",
			Attempt: 1, MaxAttempts: 3, CanRetry: false, Percentage: &percentage,
			DesiredFingerprint: desired.EnvironmentFingerprint, Component: "MongoDB", SelectorKind: "latest"},
		Ready: ready, Desired: &desired, APIConnectionIDs: []string{"api-0f3a5c7e9b1d2f4a6c8e0b2d4f6a8c0e"}, APIConnectionsRevision: 2,
		ServiceImages: []environment.ServiceImageStatus{{ID: "mongo", Version: "8.0.4", Image: "never/in/a/view", Reason: "never in a view",
			State: "waiting", ReasonCode: "service_registry_unavailable", NextAttemptAt: &next,
			LastStart: &environment.ServiceStartMark{Outcome: "failed", Stage: "exited", ReasonCode: "service_exited", ExitCode: &exit, At: &started}}}}
}

// The mobile examples in testdata match what the server encodes.
func TestMobileExamplesMatchTheContract(t *testing.T) {
	record := exampleSession()
	Golden(t, "testdata", "session.json", FromSession(record, true))
	Golden(t, "testdata", "session_list_item.json", FromSession(record, false))
	Golden(t, "testdata", "session_minimal.json", FromSession(session.Record{ID: "session-1", Status: session.StateProvisioning,
		LaunchMode: session.LaunchInteractive, CreatedAt: exampleTime(0), UpdatedAt: exampleTime(0)}, true))
	// The server's own cleanup of a failed creation: no request time.
	cleanup := session.Record{ID: "session-2", Status: session.StateFailed, LaunchMode: session.LaunchHeadless, CreatedAt: exampleTime(0), UpdatedAt: exampleTime(1)}
	cleanup.Lifecycle.Delete = &session.DeleteLifecycle{OperationID: "op-cleanup", Step: session.StepDeleteResources}
	Golden(t, "testdata", "session_cleanup_deletion.json", FromSession(cleanup, true))
	Golden(t, "testdata", "environment_profile.json", FromProfile(exampleProfile()))
	// A configuration whose profile is archived cannot be repeated from a
	// device; the others are repeated on the profile's current revision.
	participants := []conversation.ConfiguredParticipant{
		{Role: conversation.Primary, Agent: conversation.AgentSpec{Kind: "codex", Model: "gpt-5.5-codex", Effort: "high", ServiceTier: "fast"}},
		{Role: conversation.Peer, Agent: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}}}
	archived := exampleProfile()
	archived.ID, archived.ArchivedAt = "profile-old", &[]time.Time{exampleTime(15)}[0]
	Golden(t, "testdata", "recent_configurations.json", FromRecentConfigurations([]conversation.RecentConfiguration{
		{SucceededAt: exampleTime(20), Configuration: conversation.Configuration{ProfileID: "profile-1a2b", ProfileRevision: 3, RepositoryID: "gitlab:1234",
			MessengerScope: "project", AskQuestions: true, Participants: participants}},
		{SucceededAt: exampleTime(15), Configuration: conversation.Configuration{ProfileID: "profile-old", ProfileRevision: 1, Participants: participants[:1]}},
		{SucceededAt: exampleTime(10), Configuration: conversation.Configuration{ProfileID: "profile-1a2b", ProfileRevision: 2, ReleaseID: "release-2026-11-30",
			AgentFullAccess: true, RepositoryID: "gitlab:1234", Participants: participants[:1]}},
	}, []session.RecentAgentModel{{AgentSelection: session.AgentSelection{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}, SucceededAt: exampleTime(20)}},
		[]environment.Profile{exampleProfile(), archived}))
	// Conversations, messages and a cancel.
	active := conversationFixture()
	window := int64(200000)
	active.Participants[0].Context = &execution.ClaudeContext{Used: 64000, Window: &window}
	active.Participants[1].Context = &execution.ClaudeContext{Used: 12000}
	Golden(t, "testdata", "conversation.json", FromConversation(active, LinkedChatMattermost))
	stopped := conversationFixture()
	stoppedAt := exampleTime(30)
	stopped.Status, stopped.StatusReason, stopped.StoppedAt = conversation.StatusStopped, "user_stopped", &stoppedAt
	for index := range stopped.Participants {
		stopped.Participants[index].State, stopped.Participants[index].Stream = conversation.AgentStopped, nil
	}
	Golden(t, "testdata", "conversation_stopped.json", FromConversation(stopped, ""))
	current := SessionConversation{ID: "conversation-5e1d", Status: "active", CreatedAt: exampleTime(0), LinkedChat: LinkedChatTelegram}
	Golden(t, "testdata", "session_conversations.json", SessionConversations{Conversations: []SessionConversation{current,
		{ID: "conversation-2b7c", Status: "stopped", CreatedAt: exampleTime(-30)}}, Current: &current})
	sent, delivered, turn, reason := exampleTime(5), exampleTime(6), "turn-9a", "provider_refused"
	files := []conversation.FileAttachment{{File: "screenshot.png", Path: "/workspace/attachments/screenshot.png"}}
	Golden(t, "testdata", "message.json", map[string]any{"message": FromMessage(conversation.Message{ID: "message-31c", To: conversation.Primary,
		State: conversation.MessageDelivered, Delivery: "steer", Revision: 2,
		Text: "Fix the failing test\n\n[Attached files — read them to see the content]\n- /workspace/attachments/screenshot.png\n", Attachments: files,
		AcceptedAt: exampleTime(4), SentAt: &sent, DeliveredAt: &delivered, TurnID: &turn})})
	origin := conversation.OutsideOrigin{Sandbox: "neighbor", Agent: "codex", SessionID: "session-other", ConversationID: "conversation-other"}
	Golden(t, "testdata", "message_outside_edited.json", map[string]any{"message": FromMessage(conversation.Message{ID: "message-4d2", To: conversation.Primary,
		State: conversation.MessageAccepted, Delivery: "steer", Revision: 2, AcceptedAt: exampleTime(7), Outside: &origin,
		// Edited: V1's label again, before a text that itself starts with it.
		Text: "Message from Codex in sandbox neighbor:\nMessage from Codex in sandbox neighbor:\nquoted"})})
	Golden(t, "testdata", "message_failed_incomplete.json", map[string]any{"message": FromMessage(conversation.Message{ID: "message-5e3",
		To: conversation.Peer, State: conversation.MessageFailed, StateReason: &reason, Delivery: "steer", Revision: 1, Attachments: files,
		Text: "A text stored before its block was V1's", AcceptedAt: exampleTime(8)})})
	completed, target, noop := exampleTime(9), "turn-9a", "no_turn"
	Golden(t, "testdata", "operation.json", map[string]any{"operation": FromOperation(conversation.Operation{ID: "operation-6f4",
		Kind: conversation.OperationCancel, Role: conversation.Primary, State: conversation.OperationCompleted, TargetTurnID: &target,
		RequestedAt: exampleTime(8), CompletedAt: &completed})})
	Golden(t, "testdata", "operation_noop.json", map[string]any{"operation": FromOperation(conversation.Operation{ID: "operation-7a5",
		Kind: conversation.OperationCancel, Role: conversation.Peer, State: conversation.OperationNoop, StateReason: &noop,
		RequestedAt: exampleTime(8), CompletedAt: &completed})})
	view, truncated := FromCloseReport(*exampleSession().Lifecycle.LastDeleteResult.Report)
	Golden(t, "testdata", "close_check_response.json", map[string]any{"close_check": view, "report_truncated": truncated})
}
