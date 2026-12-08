package mattermost

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type agentStartWait struct{ cause, since string }

func (s *eventSender) postAgentStatus(ctx context.Context, current conversation.Conversation, event conversation.Event) eventResult {
	role := event.Role
	if !role.Valid() || (role == conversation.Peer && !current.Paired()) {
		return nil
	}
	state, reason := eventText(event, "state"), eventText(event, "reason")
	name := agentDisplayName(current.View(role).Spec)
	if waiting, present := event.Data["waiting"]; present {
		if wait := eventDocument(waiting); wait != nil {
			return s.postAgentWait(ctx, role, name, wait)
		}
		switch state {
		case "", string(conversation.AgentPending), string(conversation.AgentStarting), string(conversation.AgentRestarting):
			if _, shown := s.waits[role]; shown {
				result := s.agentStatusNotice(ctx, name+" is starting.")
				if result.settled() {
					delete(s.waits, role)
					s.placement.ClearAnchor(role)
				}
				return result
			}
			return nil
		}
	}
	delete(s.waits, role)
	switch state {
	case string(conversation.AgentRestarting):
		s.placement.ClearAnchor(role)
		return s.agentStatusNotice(ctx, chatintegrations.AgentRestartNotice(name, reason))
	case string(conversation.AgentUnavailable):
		return s.agentStatusNotice(ctx, chatintegrations.AgentUnavailableNotice(name, reason, role, "your next reply in a peer thread tries to start it again."))
	}
	if reason == "agent_error" {
		return s.postAgentThreadNotice(ctx, current, event, "Agent error: "+eventText(event, "message"))
	}
	return nil
}

func (s *eventSender) postAgentWait(ctx context.Context, role conversation.Role, name string, wait map[string]any) eventResult {
	cause, _ := wait["cause"].(string)
	since, _ := wait["since"].(string)
	key := agentStartWait{cause, since}
	if shown, exists := s.waits[role]; exists && shown == key {
		return nil
	}
	result := s.agentStatusNotice(ctx, chatintegrations.AgentWaitingNotice(name, cause))
	if result.settled() {
		if s.waits == nil {
			s.waits = make(map[conversation.Role]agentStartWait)
		}
		s.waits[role] = key
		s.placement.ClearAnchor(role)
	}
	return result
}

func (s *eventSender) agentStatusNotice(ctx context.Context, text string) eventResult {
	return eventResult{s.createPost(ctx, post{Message: text}, s.write, true)}
}
