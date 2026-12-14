package mattermost

import (
	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// OutputCheckpoint carries the thread state committed with the cursor.
type OutputCheckpoint struct {
	delivery.Checkpoint
	Threads OutputThreads
}

// OutputThreads is scoped to the link's current Mattermost bot and owner
// binding. Rebinding a server can leave its room links in place.
type OutputThreads struct {
	BotID   string       `bson:"bot_id"`
	OwnerID string       `bson:"owner_id"`
	Primary OutputThread `bson:"primary"`
	Peer    OutputThread `bson:"peer"`
}

type OutputThread struct {
	RootID      string `bson:"root_id,omitempty"`
	TurnOpen    bool   `bson:"turn_open,omitempty"`
	TurnID      string `bson:"turn_id,omitempty"`
	ExecutionID string `bson:"execution_id,omitempty"`
	Generation  int    `bson:"generation,omitempty"`
}

func (s *eventSender) threadSnapshot(owner string) OutputThreads {
	return OutputThreads{
		BotID: s.worker.config.BotID, OwnerID: owner,
		Primary: s.outputThread(conversation.Primary), Peer: s.outputThread(conversation.Peer),
	}
}

func (s *eventSender) outputThread(role conversation.Role) OutputThread {
	turn, open := s.placement.OpenTurn(role)
	return OutputThread{RootID: s.placement.Anchor(role), TurnOpen: open,
		TurnID: turn.ID, ExecutionID: turn.ExecutionID, Generation: turn.Generation}
}

func (s *eventSender) restoreThreads(threads OutputThreads, owner string) {
	s.placement = anchorplacement.Placement[conversation.Role, string]{}
	if threads.BotID == "" || threads.OwnerID == "" || threads.BotID != s.worker.config.BotID || threads.OwnerID != owner {
		return
	}
	s.restoreThread(conversation.Primary, threads.Primary)
	s.restoreThread(conversation.Peer, threads.Peer)
}

func (s *eventSender) restoreThread(role conversation.Role, thread OutputThread) {
	if thread.RootID != "" {
		// Let inbound routing verify the post's author and generation as usual.
		s.placement.SetAnchor(role, thread.RootID)
	}
	if thread.TurnOpen {
		s.placement.RestoreTurn(role, anchorplacement.Turn{ID: thread.TurnID, ExecutionID: thread.ExecutionID, Generation: thread.Generation})
	}
}

// A confirmed replacement notice settles the event without rendering its
// card again. Its thread boundary still belongs in the cursor update.
func (s *eventSender) settleSkippedThreadEvent(current conversation.Conversation, event conversation.Event) {
	s.placement.BreakThinking()
	s.applyUnrenderedBoundary(current, event)
}

func (s *eventSender) applyUnrenderedBoundary(current conversation.Conversation, event conversation.Event) {
	role := event.Role
	switch event.Type {
	case conversation.EventAgentTurn:
		s.placement.ApplyBoundary(event.AnchorEvent())
		if eventText(event, "phase") == "completed" {
			s.placement.EndTurn(role)
		}
	case conversation.EventAgentStatus:
		if !role.Valid() || (role == conversation.Peer && !current.Paired()) {
			return
		}
		wait, waiting := event.Data["waiting"]
		state := conversation.AgentState(eventText(event, "state"))
		if eventDocument(wait) != nil || (!waiting && state == conversation.AgentRestarting) {
			s.placement.ClearAnchor(role)
		} else if waiting && (state == "" || state == conversation.AgentPending || state == conversation.AgentStarting || state == conversation.AgentRestarting) {
			if _, shown := s.waits[role]; shown {
				delete(s.waits, role)
				s.placement.ClearAnchor(role)
			}
		}
	default:
		s.placement.ApplyBoundary(event.AnchorEvent())
	}
}
