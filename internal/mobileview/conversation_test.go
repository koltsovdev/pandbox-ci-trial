package mobileview

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// conversationFixture is an active pair: a Codex primary running a turn a
// cancel can stop, and a ready Claude peer; the snapshot carries markers
// in what a device must not receive.
func conversationFixture() conversation.Conversation {
	started := exampleTime(3)
	idle := 600
	c := conversation.Conversation{ID: "conversation-5e1d", SessionID: "session-7f3c", Status: conversation.StatusActive, EventSeq: 120,
		CreatedAt: exampleTime(0), UpdatedAt: exampleTime(4), IdleSeconds: &idle, Messenger: secret, MessengerScope: secret,
		Participants: []conversation.Participant{
			{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-5.5-codex", Effort: "high", ServiceTier: secret},
				State: conversation.AgentWorking, Generation: 2, TurnID: "turn-9a", TurnKind: "user", TurnStartedAt: &started,
				TurnMessages: []string{"0f8fad5b-d9cb-469f-a165-70867728950e"}, ConversationID: secret, ConversationStarted: true, ExecutionID: secret,
				Stream:      &conversation.StreamHealth{State: conversation.StreamAttached, RuntimeIncarnation: secret},
				ActiveTools: []conversation.ActiveTool{{ID: secret, Name: "Bash", Input: secret}}},
			{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"},
				State: conversation.AgentReady, Generation: 1, ExecutionID: secret,
				Stream: &conversation.StreamHealth{State: conversation.StreamReconnecting}},
		},
		Inbox: []conversation.InboxEntry{{ID: secret, To: conversation.Primary, State: conversation.MessageAccepted}},
	}
	return c
}

// The conversation view carries only its allowlist.
func TestConversationViewCarriesOnlyItsAllowlist(t *testing.T) {
	view := FromConversation(conversationFixture(), LinkedChatMattermost)
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{secret, "execution_id", "native_conversation_id", "active_tools", "inbox", "usage_totals", "idle_seconds",
		"service_controlled", "messenger", "operations", "selection", "observation", "context"} {
		if strings.Contains(string(encoded), marker) {
			t.Fatalf("the view carries %q: %s", marker, encoded)
		}
	}
	primary, peer := view.Participants[0], view.Participants[1]
	if primary.Turn == nil || primary.Turn.ID != "turn-9a" || !primary.CanCancel || !primary.CanSend || primary.Connection != "attached" {
		t.Fatalf("primary = %+v %+v", primary, primary.Turn)
	}
	if peer.Turn != nil || peer.CanCancel || !peer.CanSend || peer.Connection != "reconnecting" {
		t.Fatalf("peer = %+v", peer)
	}
	if !view.Actions.CanSend || !view.Actions.CanStop || view.LinkedChat != "mattermost" {
		t.Fatalf("actions = %+v linked = %q", view.Actions, view.LinkedChat)
	}
}

// The actions follow the rules the commands are refused by.
func TestConversationActionsFollowTheRefusals(t *testing.T) {
	cases := []struct {
		name                        string
		change                      func(*conversation.Conversation)
		send, stop, primary, cancel bool
		blocked                     string
	}{
		{"active", func(*conversation.Conversation) {}, true, true, true, true, ""},
		{"provisioning: a message waits for the sandbox", func(c *conversation.Conversation) { c.Status = conversation.StatusProvisioning }, true, true, true, false, ""},
		{"stopping", func(c *conversation.Conversation) { c.StopStatus = conversation.StatusStopped }, false, false, false, false, "stopping"},
		{"stopped", func(c *conversation.Conversation) { c.Status = conversation.StatusStopped }, false, false, false, false, "stopped"},
		{"service controlled", func(c *conversation.Conversation) { c.ServiceControlled = true }, false, true, false, false, "service_controlled"},
		{"primary stopped", func(c *conversation.Conversation) { c.Participants[0].State = conversation.AgentStopped }, true, true, false, false, ""},
		{"all stopped", func(c *conversation.Conversation) {
			for i := range c.Participants {
				c.Participants[i].State = conversation.AgentStopped
			}
		}, false, true, false, false, "agent_stopped"},
		{"controlled and stopping", func(c *conversation.Conversation) {
			c.ServiceControlled, c.StopStatus = true, conversation.StatusStopped
		}, false, false, false, false, "service_controlled"},
		{"controlled and failed", func(c *conversation.Conversation) {
			c.ServiceControlled, c.Status = true, conversation.StatusFailed
		}, false, false, false, false, "stopped"},
		{"a cancel open", func(c *conversation.Conversation) {
			c.Operations = []conversation.Operation{{ID: "op", Kind: conversation.OperationCancel, Role: conversation.Primary}}
		}, true, true, true, false, ""},
	}
	for _, tc := range cases {
		c := conversationFixture()
		tc.change(&c)
		view := FromConversation(c, "")
		hasReason := slices.Contains(keys(t, view.Actions), "send_blocked")
		if view.Actions.SendBlocked != tc.blocked || hasReason == view.Actions.CanSend {
			t.Errorf("%s: actions %+v, want send_blocked %q", tc.name, view.Actions, tc.blocked)
		}
		primary := view.Participants[0]
		if view.Actions.CanSend != tc.send || view.Actions.CanStop != tc.stop || primary.CanSend != tc.primary || primary.CanCancel != tc.cancel {
			t.Errorf("%s: actions %+v, primary send %v cancel %v", tc.name, view.Actions, primary.CanSend, primary.CanCancel)
		}
	}
	// A Codex turn the provider answered is cancelable; its id comes with it.
	c := conversationFixture()
	c.Participants[0].State = conversation.AgentReady
	if primary := FromConversation(c, "").Participants[0]; !primary.CanCancel || primary.Turn == nil || primary.Turn.ID != "turn-9a" {
		t.Fatalf("answered turn: %+v %+v", primary, primary.Turn)
	}
}

func outsideOrigin() conversation.OutsideOrigin {
	return conversation.OutsideOrigin{Sandbox: "neighbor", Agent: "codex", SessionID: secret, ConversationID: secret}
}

const outsideLabel = "Message from Codex in sandbox neighbor:"

// A message's text is the user's: without the attachment block, without
// the label of another sandbox, a text that itself starts with the label
// keeping it; a text without exactly those is sent whole as incomplete.
func TestMessageTextIsTheUsers(t *testing.T) {
	const file = "1234567812344abc8def123456789abc-a.png"
	files := []conversation.FileAttachment{{File: file, Path: "/workspace/attachments/" + file}}
	block := "\n\n[Attached files — read them to see the content]\n- /workspace/attachments/" + file + "\n"
	cases := []struct {
		name       string
		message    conversation.Message
		text       string
		incomplete bool
	}{
		{"plain", conversation.Message{Text: "hello"}, "hello", false},
		{"with a file", conversation.Message{Text: "hello" + block, Attachments: files}, "hello", false},
		{"a block the user wrote", conversation.Message{Text: "hello" + block + block, Attachments: files}, "hello" + block, false},
		{"from another sandbox", conversation.Message{Text: outsideLabel + "\nhello", Outside: &[]conversation.OutsideOrigin{outsideOrigin()}[0]}, "hello", false},
		{"another sandbox's text starting with the label", conversation.Message{Text: outsideLabel + "\n" + outsideLabel + "\nquoted",
			Outside: &[]conversation.OutsideOrigin{outsideOrigin()}[0]}, outsideLabel + "\nquoted", false},
		{"a block that is not V1's", conversation.Message{Text: "hello", Attachments: files}, "hello", true},
		{"a label of another source", conversation.Message{Text: "Message from Codex in sandbox elsewhere:\nhello",
			Outside: &[]conversation.OutsideOrigin{outsideOrigin()}[0]}, "Message from Codex in sandbox elsewhere:\nhello", true},
	}
	for _, tc := range cases {
		view := FromMessage(tc.message)
		if len(tc.message.Attachments) != 0 && (len(view.Attachments) != 1 || view.Attachments[0] != (Attachment{File: file, Name: "a.png"})) {
			t.Errorf("%s: attachments = %+v", tc.name, view.Attachments)
		}
		if view.Text != tc.text || (view.Incomplete != nil) != tc.incomplete {
			t.Errorf("%s: text %q incomplete %+v; want %q %v", tc.name, view.Text, view.Incomplete, tc.text, tc.incomplete)
		}
		if tc.incomplete && view.Incomplete.ReasonCode != IncompleteTextComposed {
			t.Errorf("%s: reason %q", tc.name, view.Incomplete.ReasonCode)
		}
		// Files are named, never given a path; another sandbox's session
		// and conversation are not sent.
		encoded, _ := json.Marshal(view)
		if strings.Contains(string(encoded), `"path"`) || strings.Contains(string(encoded), secret) {
			t.Errorf("%s: the view carries a path or a foreign identifier: %s", tc.name, encoded)
		}
	}
}

func TestParticipantAgentMatchesCurrentProcess(t *testing.T) {
	p := conversationFixture().Snapshot().Participants[0]
	requested := SessionAgent{Kind: p.Agent.Kind, Model: p.Agent.Model, Effort: p.Agent.Effort}
	current := SessionAgent{Kind: "codex", Model: "gpt-5.5", Effort: "medium"}
	p.Selection = &conversation.RunningSelection{Generation: p.Generation, ExecutionID: p.ExecutionID,
		Selection: conversation.Selection{Model: current.Model, Effort: current.Effort}}
	if got := participantAgent(p); got != current {
		t.Errorf("participant execution: got %+v, want %+v", got, current)
	}
	p.Process = &conversation.ProcessInfo{Generation: p.Generation, ExecutionID: "new-run"}
	if got := participantAgent(p); got != requested {
		t.Errorf("previous execution: got %+v, want %+v", got, requested)
	}
	p.Selection.ExecutionID = p.Process.ExecutionID
	if got := participantAgent(p); got != current {
		t.Errorf("process execution: got %+v, want %+v", got, current)
	}
	p.Selection.Generation--
	if got := participantAgent(p); got != requested {
		t.Errorf("previous generation: got %+v, want %+v", got, requested)
	}
}

func TestConversationContextFollowsCodexModelChange(t *testing.T) {
	c := conversationFixture()
	p := &c.Participants[0]
	model, effort := "gpt-5.5", "medium"
	p.Confirmed = conversation.Confirmation{Model: &model, Effort: &effort}
	p.Context = &execution.ClaudeContext{Model: p.Spec.Model, Used: 100}
	primary := FromConversation(c, "").Participants[0]
	want := SessionAgent{Kind: "codex", Model: model, Effort: effort}
	if primary.Agent != want {
		t.Fatalf("agent = %+v, want %+v", primary.Agent, want)
	}
	if primary.Context != nil {
		t.Errorf("previous model usage = %+v", primary.Context)
	}
	p.Context = &execution.ClaudeContext{Model: model, Used: 200}
	if got := FromConversation(c, "").Participants[0].Context; got == nil || got.Used != 200 {
		t.Errorf("current model usage = %+v", got)
	}
}

func TestConversationContextMeasurement(t *testing.T) {
	window, threshold, limit, zero := int64(200000), int64(160000), int64(120000), int64(0)
	for _, tc := range []struct {
		name        string
		measurement *execution.ClaudeContext
		want        string
	}{
		{"absent", nil, "null"},
		{"unknown", &execution.ClaudeContext{Used: -1}, "null"},
		{"measured zero", &execution.ClaudeContext{Used: 0}, `{"used":0}`},
		{"above limit", &execution.ClaudeContext{Used: 180000, Limit: &limit, PercentageBase: "threshold", Threshold: &threshold, Window: &window}, `{"used":180000,"limit":120000,"percentage_base":"threshold"}`},
		{"threshold", &execution.ClaudeContext{Used: 1, PercentageBase: "threshold", Threshold: &threshold, Window: &window}, `{"used":1,"limit":160000,"percentage_base":"threshold"}`},
		{"missing threshold", &execution.ClaudeContext{Used: 1, PercentageBase: "threshold", Window: &window}, `{"used":1}`},
		{"window", &execution.ClaudeContext{Used: 1, PercentageBase: "window", Threshold: &threshold, Window: &window}, `{"used":1,"limit":200000,"percentage_base":"window"}`},
		{"unknown base", &execution.ClaudeContext{Used: 1, PercentageBase: "other", Window: &window}, `{"used":1,"limit":200000}`},
		{"nonpositive", &execution.ClaudeContext{Used: 1, Limit: &zero, PercentageBase: "window", Window: &window}, `{"used":1}`},
	} {
		c := conversationFixture()
		c.Participants[0].Context = tc.measurement
		got, err := json.Marshal(FromConversation(c, "").Participants[0].Context)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: %s %v", tc.name, got, err)
		}
	}
}

func TestConversationDetailsExposeOnlyTheMessengerPositionAndQuestionSetting(t *testing.T) {
	c := conversationFixture()
	if view := DetailedConversation(c, ""); view.Messenger != "" || !strings.Contains(encoded(t, view), `"asks_questions":false`) || strings.Contains(encoded(t, view), secret) {
		t.Fatal(encoded(t, view))
	}
	c.Configuration = &conversation.Configuration{AskQuestions: true}
	for _, tc := range []struct{ legacy, scope, want string }{
		{"", "", "off"}, {"", "project", "project"}, {"on", "", "all"}, {"unsupported", "project", "unsupported"},
	} {
		c.Messenger, c.MessengerScope = tc.legacy, tc.scope
		view := DetailedConversation(c, LinkedChatTelegram)
		if !view.AsksQuestions || view.Messenger != tc.want || strings.Join(keys(t, view), " ") != "actions asks_questions created_at event_seq id linked_chat messenger participants session_id state_seq status updated_at" {
			t.Fatal(encoded(t, view))
		}
	}
}
