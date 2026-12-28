package chatintegrations

import (
	"context"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/installation"
)

func TestChatMessageFilterUsesAgentSourcesAndTheToolAxis(t *testing.T) {
	const (
		peer    = installation.ChatMessagePeer
		tools   = installation.ChatMessageTools
		between = installation.ChatMessageBetweenAgents
		system  = installation.ChatMessageSystem
		all     = peer | tools | between | system
	)
	role := conversation.Peer
	pair := map[string]any{"from": "primary", "to": "peer"}
	cases := []struct {
		event conversation.Event
		block installation.ChatMessageFilter
	}{
		{conversation.Event{Type: conversation.EventUserInput, Role: role}, 0},
		{conversation.Event{Type: conversation.EventAgentFileExport, Role: role}, 0},
		{conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary}, 0},
		{conversation.Event{Type: conversation.EventAgentText, Role: role}, peer},
		{conversation.Event{Type: conversation.EventAgentText}, system},
		{conversation.Event{Type: conversation.EventUserQuestion, Role: conversation.Primary}, 0},
		{conversation.Event{Type: conversation.EventAgentTool}, system | tools},
		{conversation.Event{Type: conversation.EventAgentTool, Role: role}, peer | tools},
		{conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary}, tools},
		{conversation.Event{Type: conversation.EventAgentReasoning, Role: role}, peer},
		{conversation.Event{Type: conversation.EventAgentReasoning, Role: conversation.Primary}, 0},
		{conversation.Event{Type: conversation.EventAgentTodo, Role: role}, peer},
		{conversation.Event{Type: conversation.EventAgentTurn, Role: role}, peer},
		{conversation.Event{Type: conversation.EventAgentCompact, Role: role}, peer},
		{conversation.Event{Type: conversation.EventMessage, Data: pair}, between},
		{conversation.Event{Type: conversation.EventMessageRefused, Data: map[string]any{"from": "peer", "to": "primary"}}, between},
		{conversation.Event{Type: conversation.EventSandboxMessage, Role: conversation.Primary}, between},
		{conversation.Event{Type: conversation.EventSandboxMessageRefused, Role: role}, between},
		{conversation.Event{Type: conversation.EventAgentStatus, Role: role}, system},
	}
	for _, tc := range cases {
		for _, disabled := range []installation.ChatMessageFilter{0, peer, tools, between, system, all} {
			got, err := allowsChatMessage(t.Context(), disabled, nil, tc.event)
			if want := (disabled & tc.block) == 0; err != nil || got != want {
				t.Errorf("%s (%s, mask %d): visible=%v, want %v, error=%v", tc.event.Type, tc.event.Role, disabled, got, want, err)
			}
		}
	}
}

func TestChatMessageUpdatesFollowOriginalSource(t *testing.T) {
	cases := []struct {
		name     string
		message  conversation.Message
		disabled installation.ChatMessageFilter
		want     bool
	}{
		{"owner to peer", conversation.Message{To: conversation.Peer},
			installation.ChatMessagePeer | installation.ChatMessageSystem, true},
		{"peer to primary", conversation.Message{From: conversation.Peer, To: conversation.Primary}, installation.ChatMessageBetweenAgents, false},
		{"sandbox to primary", conversation.Message{Outside: &conversation.OutsideOrigin{}}, installation.ChatMessageBetweenAgents, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := func(_ context.Context, id string) (conversation.Message, error) {
				if id != "original" {
					return conversation.Message{}, errors.New("wrong original message identity")
				}
				return tc.message, nil
			}
			for _, kind := range []string{conversation.EventMessageDelivered, conversation.EventMessageDropped, conversation.EventMessageUnknown} {
				event := conversation.Event{Type: kind, Data: map[string]any{"message_id": "original"}}
				got, err := allowsChatMessage(t.Context(), tc.disabled, reader, event)
				if err != nil || got != tc.want {
					t.Fatalf("%s: visible=%v, want %v, error=%v", kind, got, tc.want, err)
				}
			}
		})
	}
}

func TestChatFilterDoesNotLookupUnpublishedMessageUpdates(t *testing.T) {
	for _, kind := range []string{conversation.EventMessageSending, conversation.EventMessageRequeued, conversation.EventMessageEdited} {
		event := conversation.Event{Type: kind, Data: map[string]any{"message_id": "original"}}
		if visible, err := allowsChatMessage(t.Context(), installation.ChatMessageBetweenAgents, nil, event); !visible || err != nil {
			t.Fatalf("%s was not ignored by the filter: visible=%v, error=%v", kind, visible, err)
		}
	}
}

func TestChatOutputFilterKeepsOriginalDecisionAfterMessageRetention(t *testing.T) {
	var filter OutputMessageFilter
	reads := 0
	lookup := func(context.Context, string) (conversation.Message, error) {
		reads++
		if reads == 1 {
			return conversation.Message{To: conversation.Peer}, nil
		}
		return conversation.Message{}, conversation.ErrNotFound
	}
	event := conversation.Event{Seq: 1, Type: conversation.EventMessageUnknown, Data: map[string]any{"message_id": "original"}}
	initial := installation.ChatMessageBetweenAgents
	current := initial | installation.ChatMessageSystem

	if visible, applied, err := filter.ForEvent(t.Context(), event, initial, lookup); !visible || applied != initial || err != nil {
		t.Fatalf("initial delivery: visible=%v, mask=%v, err=%v", visible, applied, err)
	}
	if visible, applied, err := filter.ForEvent(t.Context(), event, current, lookup); !visible || applied != initial || err != nil || reads != 1 {
		t.Fatalf("retry changed the original decision: visible=%v, mask=%v, reads=%v, err=%v", visible, applied, reads, err)
	}
	event.Seq++
	if visible, applied, err := filter.ForEvent(t.Context(), event, current, lookup); visible || applied != current || err != nil || reads != 2 {
		t.Fatalf("next event reused the old decision: visible=%v, mask=%v, reads=%v, err=%v", visible, applied, reads, err)
	}
}
