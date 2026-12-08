package telegram

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

type agentNoticeKey struct {
	state  string
	reason string
	since  string
}

type agentNotice struct {
	key        agentNoticeKey
	generation int
}

const waitingNoticeState = "waiting"

// Routine telemetry must not split a Thinking run or replace its anchor.
func (s *outputSink) sendAgentStatus(ctx context.Context, current conversation.Conversation, event conversation.Event) delivery.Result {
	history := s.activity()
	next, text := history.agentStatusChange(current, event)
	if next.key.state == "" {
		return delivery.Result{Outcome: delivery.Ignored}
	}
	result := delivery.Result{Outcome: delivery.Ignored}
	if text != "" && next.key != history.status[event.Role].key {
		result = s.sendFeedNotice(ctx, current, event, text, nil)
		if result.Outcome != delivery.Delivered {
			return result
		}
	}
	history.applyAgentStatus(event, next, text)
	return result
}

func (history *activityHistory) observeAgentStatus(current conversation.Conversation, event conversation.Event) {
	next, text := history.agentStatusChange(current, event)
	if next.key.state != "" {
		history.applyAgentStatus(event, next, text)
	}
}

func (history *activityHistory) agentStatusChange(current conversation.Conversation, event conversation.Event) (agentNotice, string) {
	role := event.Role
	if !role.Valid() || (role == conversation.Peer && !current.Paired()) {
		return agentNotice{}, ""
	}
	previous := history.status[role]
	turn, _ := history.placement.OpenTurn(role)
	if event.Generation > 0 && event.Generation < max(previous.generation, turn.Generation) {
		return agentNotice{}, ""
	}
	name := chatintegrations.AgentDisplayName(current.View(role).Spec)
	key, text := statusNotice(event, name, previous.key)
	return agentNotice{key: key, generation: max(event.Generation, previous.generation)}, text
}

func (history *activityHistory) applyAgentStatus(event conversation.Event, next agentNotice, text string) {
	role := event.Role
	if history.status == nil {
		history.status = make(map[conversation.Role]agentNotice, 2)
	}
	previous := history.status[role]
	history.status[role] = next
	if next.key == previous.key {
		return
	}
	activity := event.AnchorEvent()
	if activity.Kind == anchorplacement.RoleReset {
		history.placement.ApplyBoundary(activity)
	} else if text != "" {
		history.placement.Observe(activity)
	}
	if next.key.state == waitingNoticeState || next.key.state == string(conversation.AgentStarting) {
		history.placement.ClearAnchor(role)
	}
}

func statusNotice(event conversation.Event, name string, previous agentNoticeKey) (agentNoticeKey, string) {
	state, reason := eventString(event, "state"), eventString(event, "reason")
	if isRoutineAgentStatus(event) {
		return agentNoticeKey{}, ""
	}
	if waiting, present := event.Data["waiting"]; present {
		if wait := chatintegrations.EventDocument(waiting); wait != nil {
			cause, _ := wait["cause"].(string)
			since, _ := wait["since"].(string)
			if cause != "" {
				return agentNoticeKey{state: waitingNoticeState, reason: cause, since: since}, chatintegrations.AgentWaitingNotice(name, cause)
			}
			return agentNoticeKey{}, ""
		}
		switch state {
		case "", string(conversation.AgentPending), string(conversation.AgentStarting), string(conversation.AgentRestarting):
			if previous.state == waitingNoticeState {
				return agentNoticeKey{state: string(conversation.AgentStarting)}, name + " is starting."
			}
			return agentNoticeKey{}, ""
		}
	}
	key := agentNoticeKey{state: state}
	switch state {
	case string(conversation.AgentRestarting):
		key.reason = reason
		if key.reason == "" {
			key.reason = "process_exited"
		}
		return key, chatintegrations.AgentRestartNotice(name, reason)
	case string(conversation.AgentUnavailable):
		key.reason = reason
		return key, chatintegrations.AgentUnavailableNotice(name, reason, event.Role, "your next message sent with /peer tries to start it again.")
	case string(conversation.AgentReady), string(conversation.AgentWorking), string(conversation.AgentIdle), string(conversation.AgentStopped), "exited":
		return key, ""
	default:
		return agentNoticeKey{}, ""
	}
}

func isRoutineAgentStatus(event conversation.Event) bool {
	return event.Type == conversation.EventAgentStatus &&
		(eventString(event, "reason") == "agent_error" || eventString(event, "reason") == "unanswered_request")
}
