package anchorplacement

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

type AnchorKind string

const (
	ThinkingAnchor AnchorKind = "thinking"
	TextAnchor     AnchorKind = "text"
	WorkingAnchor  AnchorKind = "working"
	Standalone     AnchorKind = "standalone"
)

type Part string

const (
	Root         Part = "root"
	ThinkingPart Part = "thinking"
	TextPart     Part = "text"
	ToolStart    Part = "tool_start"
	ToolResult   Part = "tool_result"
	Outcome      Part = "outcome"
	Continuation Part = "continuation"
)

type Reference[R Role] struct {
	Seq  uint64     `json:"seq"`
	Kind AnchorKind `json:"kind"`
	Role R          `json:"role,omitempty"`
}

type HistoryPlacement struct {
	AnchorSeq         uint64     `json:"anchor_seq,omitempty"`
	AnchorKind        AnchorKind `json:"anchor_kind,omitempty"`
	Part              Part       `json:"part"`
	ToolStartSeq      uint64     `json:"tool_start_seq,omitempty"`
	ToolInvocationRef string     `json:"tool_invocation_ref,omitempty"`
	Inherited         EdgeKind   `json:"inherited,omitempty"`
	InheritedBefore   uint64     `json:"inherited_before,omitempty"`
	ChildPart         Part       `json:"child_part,omitempty"`
}

type EdgeKind string

const (
	TurnEdge     EdgeKind = "turn"
	ThinkingEdge EdgeKind = "thinking"
)

// HistoryEdge records the outgoing anchor at the end of a history page.
// An inherited edge with no scope passes through the incoming scope unchanged.
type HistoryEdge[R Role] struct {
	Role       R          `json:"role"`
	Kind       EdgeKind   `json:"kind"`
	Scope      *Turn      `json:"scope,omitempty"`
	AnchorSeq  uint64     `json:"anchor_seq,omitempty"`
	AnchorKind AnchorKind `json:"anchor_kind,omitempty"`
	Inherited  EdgeKind   `json:"inherited,omitempty"`
}

func (tool ToolInvocation[R]) historyReference() string {
	// Quote each variable-length component so provider IDs cannot cross a
	// scope boundary. The response carries only the opaque digest.
	scope := fmt.Sprintf("%q:%q:%q:%q:%d:%q", tool.ConversationID, tool.Role, tool.Turn.ID, tool.ExecutionID, tool.Generation, tool.ID)
	digest := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(digest[:])
}

type historyBinding[R Role] struct {
	Reference[R]
	toolStartSeq uint64
	inherited    EdgeKind
}

func (b historyBinding[R]) place(part Part) HistoryPlacement {
	placement := HistoryPlacement{AnchorSeq: b.Seq, AnchorKind: b.Kind, Part: part, ToolStartSeq: b.toolStartSeq}
	if b.Seq == 0 {
		placement.Part = Continuation
		placement.Inherited = b.inherited
		placement.ChildPart = part
	}
	return placement
}

// History derives placement while replaying an ordered, bounded window. At
// the edge of a partial prefix, a missing anchor is unknown until the stream
// establishes a new root or boundary for that role.
type History[R Role] struct {
	state           Placement[R, historyBinding[R]]
	known           map[R]bool
	unknownThinking bool
}

func NewHistory[R Role](completePrefix bool) History[R] {
	return History[R]{
		known:           map[R]bool{"primary": completePrefix, "peer": completePrefix},
		unknownThinking: !completePrefix,
	}
}

// BeginPage rebases an inherited Thinking root that is no longer a run
// onto the incoming turn anchor. The preceding page can still prove it.
func (h *History[R]) BeginPage() {
	for _, role := range []R{"primary", "peer"} {
		anchor := h.state.Anchor(role)
		if anchor.inherited == ThinkingEdge && h.state.thinking.role != role {
			anchor.inherited = TurnEdge
			h.state.SetAnchor(role, anchor)
		}
	}
}

func (h *History[R]) Place(event Event[R]) (HistoryPlacement, Reference[R]) {
	boundary := h.state.ApplyBoundary(event)
	if event.Kind != Thinking && event.Kind != Telemetry && (event.Kind != ProcessStart || boundary) {
		h.unknownThinking = false
	}
	root := historyBinding[R]{Reference: Reference[R]{Seq: event.Seq, Kind: Standalone, Role: event.Role}}
	binding, part := root, Root
	switch event.Kind {
	case OwnerInput, Reset:
		h.known["primary"], h.known["peer"] = true, true
	case RoleReset, ProcessStart:
		if boundary {
			h.known[event.Role] = true
		}
	case TurnBoundary:
		if boundary {
			h.known[event.Role] = true
		}
		binding, part = h.placeTurn(event, root)
	case Thinking, Text, AgentMessage, Tool:
		if event.Role.Valid() {
			binding, part = h.placeActivity(event, root)
		}
	}
	placement := binding.place(part)
	if event.Kind == Tool && (event.Phase == "started" || event.Phase == "completed") && event.Tool.Identified() {
		placement.ToolInvocationRef = event.Tool.historyReference()
	}
	return placement, binding.Reference
}

func (h *History[R]) placeTurn(event Event[R], root historyBinding[R]) (historyBinding[R], Part) {
	if event.Phase != "completed" {
		return root, Root
	}
	turn, open := h.state.OpenTurn(event.Role)
	anchor := h.state.TurnAnchor(event)
	if anchor.Seq == 0 && anchor.inherited == "" && !h.known[event.Role] && !open {
		anchor.inherited = TurnEdge
	}
	if open && turn == event.Turn {
		h.state.EndTurn(event.Role)
	}
	if !open || turn == event.Turn {
		h.known[event.Role] = true
	}
	follow := event.Status == "completed" || event.Status == "interrupted"
	if !follow {
		return root, Root
	}
	if anchor.Seq != 0 || anchor.inherited != "" {
		return anchor, Outcome
	}
	return root, Root
}

func (h *History[R]) placeActivity(event Event[R], root historyBinding[R]) (historyBinding[R], Part) {
	if event.Kind == Tool && event.Phase == "completed" {
		binding, _ := h.state.ToolAnchor(event.Tool)
		return binding, ToolResult
	}
	turn, open := h.state.OpenTurn(event.Role)
	if open && turn != event.Turn {
		h.state.StartTurn(event.Role, event.Turn)
		h.known[event.Role] = true
	} else if !open {
		h.state.RestoreTurn(event.Role, event.Turn)
	}
	switch event.Kind {
	case Thinking:
		anchor := h.state.ThinkingAnchor(event)
		if !event.VisibleText {
			return root, Root
		}
		if anchor.Seq != 0 || anchor.inherited != "" {
			return anchor, ThinkingPart
		}
		if h.unknownThinking {
			h.unknownThinking = false
			anchor.inherited = ThinkingEdge
			h.state.SetThinkingAnchor(event, anchor)
			return anchor, ThinkingPart
		}
		h.unknownThinking = false
		root.Kind = ThinkingAnchor
		h.state.SetThinkingAnchor(event, root)
		h.known[event.Role] = true
	case Text, AgentMessage:
		if !event.VisibleText {
			return root, Root
		}
		root.Kind = TextAnchor
		if event.Kind == Text && event.Role == "peer" {
			if reply := h.state.ReplyAnchor(event.Role); reply.Seq != 0 || reply.inherited != "" {
				return reply, TextPart
			}
			if !h.known[event.Role] {
				reply := historyBinding[R]{inherited: TurnEdge}
				h.state.SetAnchor(event.Role, reply)
				return reply, TextPart
			}
			root.Kind = WorkingAnchor
		}
		h.state.SetAnchor(event.Role, root)
		h.known[event.Role] = true
		return root, TextPart
	case Tool:
		if event.Phase != "started" {
			return root, Root
		}
		if original, ok := h.state.ToolAnchor(event.Tool); ok {
			return original, ToolStart
		}
		binding := h.state.TurnAnchor(event)
		if binding.Seq == 0 && binding.inherited == "" {
			if h.known[event.Role] {
				root.Kind = WorkingAnchor
				binding = root
			} else {
				binding.inherited = TurnEdge
			}
			h.state.SetAnchor(event.Role, binding)
		}
		binding.toolStartSeq = event.Seq
		h.state.BindTool(event.Tool, binding)
		return binding, ToolStart
	}
	return root, Root
}

func (h *History[R]) Outgoing() []HistoryEdge[R] {
	var edges []HistoryEdge[R]
	add := func(role R, kind EdgeKind, scope *Turn, binding historyBinding[R]) {
		edges = append(edges, HistoryEdge[R]{Role: role, Kind: kind, Scope: scope,
			AnchorSeq: binding.Seq, AnchorKind: binding.Kind, Inherited: binding.inherited})
	}
	for _, role := range []R{"primary", "peer"} {
		if turn, ok := h.state.OpenTurn(role); ok {
			anchor := h.state.Anchor(role)
			if anchor.Seq != 0 || anchor.inherited != "" {
				add(role, TurnEdge, &turn, anchor)
			}
		} else if !h.known[role] {
			add(role, TurnEdge, nil, historyBinding[R]{inherited: TurnEdge})
		}
	}
	if run := h.state.thinking; run.role.Valid() {
		add(run.role, ThinkingEdge, &run.turn, run.anchor)
	} else if h.unknownThinking {
		for _, role := range []R{"primary", "peer"} {
			add(role, ThinkingEdge, nil, historyBinding[R]{inherited: ThinkingEdge})
		}
	}
	return edges
}
