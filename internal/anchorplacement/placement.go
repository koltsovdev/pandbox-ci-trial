// Package anchorplacement tracks the association between agent events and
// their presentation roots. It is independent of the journal and providers.
package anchorplacement

type Role interface {
	~string
	Valid() bool
}

// Turn identifies the exact agent turn within one conversation.
type Turn struct {
	ID          string `json:"turn_id,omitempty"`
	ExecutionID string `json:"execution_id,omitempty"`
	Generation  int    `json:"generation,omitempty"`
}

// ToolInvocation names one call even when its completion arrives in a later
// turn, or another participant reuses the same provider tool ID.
type ToolInvocation[R Role] struct {
	ConversationID string
	Role           R
	Turn
	ID string
}

func (tool ToolInvocation[R]) Identified() bool {
	hasScope := tool.Turn.ID != "" || (tool.ExecutionID != "" && tool.Generation > 0)
	return tool.Role.Valid() && tool.ID != "" && hasScope
}

// Placement holds confirmed anchors for one link. Adapters choose their root
// type and persist only the parts already covered by their checkpoint.
// The ordered reader owns all access to this state.
type Placement[R Role, Anchor comparable] struct {
	anchors     map[R]Anchor
	turns       map[R]Turn
	tools       map[ToolInvocation[R]]Anchor
	thinking    thinkingRun[R, Anchor]
	generations map[R]int
}

type thinkingRun[R Role, Anchor comparable] struct {
	role   R
	turn   Turn
	anchor Anchor
}

func (p *Placement[R, A]) Anchor(role R) A {
	return p.anchors[role]
}

func (p *Placement[R, A]) SetAnchor(role R, anchor A) {
	if p.anchors == nil {
		p.anchors = make(map[R]A, 2)
	}
	p.anchors[role] = anchor
}

func (p *Placement[R, A]) ClearAnchor(role R) {
	delete(p.anchors, role)
}

func (p *Placement[R, A]) ClearAnchors() {
	clear(p.anchors)
	p.BreakThinking()
}

func (p *Placement[R, A]) OpenTurn(role R) (Turn, bool) {
	turn, ok := p.turns[role]
	return turn, ok
}

func (p *Placement[R, A]) RestoreTurn(role R, turn Turn) {
	if p.turns == nil {
		p.turns = make(map[R]Turn, 2)
	}
	p.turns[role] = turn
	p.noteGeneration(role, turn.Generation)
}

func (p *Placement[R, A]) noteGeneration(role R, generation int) {
	if !role.Valid() || generation <= p.generations[role] {
		return
	}
	if p.generations == nil {
		p.generations = make(map[R]int, 2)
	}
	p.generations[role] = generation
}

// StartTurn makes a repeated start for an identified turn harmless.
func (p *Placement[R, A]) StartTurn(role R, turn Turn) {
	if open, ok := p.OpenTurn(role); ok && open == turn && turn.ID != "" {
		return
	}
	p.ClearAnchor(role)
	p.RestoreTurn(role, turn)
}

func (p *Placement[R, A]) EndTurn(role R) {
	p.ClearAnchor(role)
	delete(p.turns, role)
}

func (p *Placement[R, A]) TurnAnchor(event Event[R]) A {
	if turn, ok := p.OpenTurn(event.Role); ok && turn == event.Turn {
		return p.Anchor(event.Role)
	}
	var absent A
	return absent
}

// ReplyAnchor implements the rule that Primary answers open a root and
// Peer answers continue the existing Peer root when there is one.
func (p *Placement[R, A]) ReplyAnchor(role R) A {
	if role == "peer" {
		return p.Anchor(role)
	}
	var absent A
	return absent
}

func (p *Placement[R, A]) Observe(event Event[R]) {
	if event.Kind != Thinking && event.Kind != Telemetry {
		p.BreakThinking()
	}
	if event.Kind == Thinking || event.Kind == Text || event.Kind == AgentMessage ||
		(event.Kind == Tool && event.Phase == "started") {
		p.noteGeneration(event.Role, event.Turn.Generation)
	}
}

// ApplyBoundary handles boundaries independent of how an adapter displays
// them. A delayed exit of an older process must leave newer work in place.
func (p *Placement[R, A]) ApplyBoundary(event Event[R]) bool {
	if event.Kind == ProcessStart {
		if !event.Role.Valid() || event.Turn.Generation <= p.generations[event.Role] {
			return false
		}
		p.noteGeneration(event.Role, event.Turn.Generation)
		p.BreakThinking()
		p.EndTurn(event.Role)
		return true
	}
	p.Observe(event)
	switch event.Kind {
	case OwnerInput, Reset:
		p.ClearAnchors()
		return true
	case RoleReset:
		if turn, open := p.OpenTurn(event.Role); open && event.Turn.Generation > 0 &&
			turn.Generation > event.Turn.Generation {
			return false
		}
		p.EndTurn(event.Role)
		return true
	case TurnBoundary:
		if event.Phase == "started" {
			p.StartTurn(event.Role, event.Turn)
			return true
		}
	}
	return false
}

func (p *Placement[R, A]) BreakThinking() {
	p.thinking = thinkingRun[R, A]{}
}

func (p *Placement[R, A]) ThinkingAnchor(event Event[R]) A {
	if !event.Role.Valid() || p.thinking.role != event.Role || p.thinking.turn != event.Turn {
		p.BreakThinking()
	}
	return p.thinking.anchor
}

func (p *Placement[R, A]) SetThinkingAnchor(event Event[R], anchor A) {
	p.thinking = thinkingRun[R, A]{role: event.Role, turn: event.Turn, anchor: anchor}
	p.SetAnchor(event.Role, anchor)
}

// BindTool preserves the first confirmed placement for a tool invocation.
func (p *Placement[R, A]) BindTool(tool ToolInvocation[R], anchor A) {
	if !tool.Identified() {
		return
	}
	if p.tools == nil {
		p.tools = make(map[ToolInvocation[R]]A)
	}
	if _, exists := p.tools[tool]; !exists {
		p.tools[tool] = anchor
	}
}

func (p *Placement[R, A]) ToolAnchor(tool ToolInvocation[R]) (A, bool) {
	anchor, ok := p.tools[tool]
	return anchor, ok
}

func (p *Placement[R, A]) CompleteTool(tool ToolInvocation[R]) {
	if tool.Identified() {
		var absent A
		if p.tools == nil {
			p.tools = make(map[ToolInvocation[R]]A)
		}
		p.tools[tool] = absent
	}
}

func (p *Placement[R, A]) ForgetTool(tool ToolInvocation[R]) {
	delete(p.tools, tool)
}
