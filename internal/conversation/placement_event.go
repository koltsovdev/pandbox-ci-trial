package conversation

import (
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/anchorplacement"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func (e Event) AnchorEvent() anchorplacement.Event[Role] {
	phase, _ := e.Data["phase"].(string)
	status, _ := e.Data["status"].(string)
	placement := anchorplacement.Event[Role]{
		Seq: e.Seq, Role: e.Role, Phase: phase, Status: status,
		Turn: anchorplacement.Turn{ID: e.TurnID, ExecutionID: e.ExecutionID, Generation: e.Generation},
	}
	switch e.Type {
	case EventAgentContext, EventAgentBackground, EventAgentStream, EventAgentNoticeDelivered:
		placement.Kind = anchorplacement.Telemetry
	case EventAgentReasoning, EventAgentText:
		placement.Kind = anchorplacement.Thinking
		if e.Type == EventAgentText {
			placement.Kind = anchorplacement.Text
		}
		text, _ := e.Data["text"].(string)
		placement.VisibleText = strings.TrimSpace(text) != ""
	case EventMessage:
		from, _ := e.Data["from"].(string)
		to, _ := e.Data["to"].(string)
		if e.Role.Valid() && Role(from) == e.Role && Role(to) == e.Role.Other() {
			placement.Kind = anchorplacement.AgentMessage
			text, _ := e.Data["text"].(string)
			placement.VisibleText = strings.TrimSpace(text) != ""
		}
	case EventAgentTool:
		placement.Kind = anchorplacement.Tool
		id, _ := e.Data["tool_id"].(string)
		placement.Tool = anchorplacement.ToolInvocation[Role]{ConversationID: e.ConversationID, Role: e.Role, Turn: placement.Turn, ID: id}
	case EventAgentTurn:
		placement.Kind = anchorplacement.TurnBoundary
	case EventUserInput:
		placement.Kind = anchorplacement.OwnerInput
	case EventAgentOutputGap:
		// The journal still contains the preceding anchor. A retention
		// hole is detected separately from the sequence and floor.
		placement.Kind = anchorplacement.Boundary
	case EventAgentProcess:
		placement.Kind = anchorplacement.ProcessStart
	case EventConversationStatus, legacyEventPairStatus:
		if Status(status).Terminal() || status == string(StatusActive) && e.Data["reason"] == "idle_stopped" {
			placement.Kind = anchorplacement.Reset
		}
	case EventAgentStatus:
		switch e.Data["state"] {
		case string(AgentStopped), string(AgentIdle), string(AgentRestarting), string(AgentUnavailable), "exited":
			placement.Kind = anchorplacement.RoleReset
		}
	}
	return placement
}

func (e Event) ToolStartedAt() time.Time {
	switch started := e.Data["started_at"].(type) {
	case time.Time:
		return started
	case bson.DateTime:
		return started.Time()
	case string:
		parsed, _ := time.Parse(time.RFC3339Nano, started)
		return parsed
	}
	return time.Time{}
}

type historyPosition struct {
	Placement anchorplacement.HistoryPlacement
	Reference anchorplacement.Reference[Role]
	Outgoing  []anchorplacement.HistoryEdge[Role]
}

func historyPlacements(window HistoryWindow, query HistoryQuery) map[uint64]historyPosition {
	positions := make(map[uint64]historyPosition, len(window.Events))
	state := anchorplacement.NewHistory[Role](window.Floor == 0)
	var previous uint64
	place := func(event Event) historyPosition {
		if event.Seq <= window.Floor {
			return historyPosition{}
		}
		if event.Seq != previous+1 {
			state = anchorplacement.NewHistory[Role](false)
		}
		previous = event.Seq
		placement, ref := state.Place(event.AnchorEvent())
		return historyPosition{Placement: placement, Reference: ref}
	}
	record := func(event Event, outgoing bool) {
		position := place(event)
		if outgoing {
			position.Outgoing = state.Outgoing()
		}
		positions[event.Seq] = position
	}
	for i := len(window.Context) - 1; i >= 0; i-- {
		place(window.Context[i])
	}
	state.BeginPage()
	if query.After == nil {
		for i := len(window.Events) - 1; i >= 0; i-- {
			record(window.Events[i], i == 0)
		}
	} else {
		for _, event := range window.Events {
			record(event, true)
		}
	}
	return positions
}
