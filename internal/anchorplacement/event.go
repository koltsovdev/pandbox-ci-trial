package anchorplacement

type Kind uint8

const (
	Boundary Kind = iota
	Telemetry
	Thinking
	Text
	AgentMessage
	Tool
	TurnBoundary
	OwnerInput
	Reset
	RoleReset
	ProcessStart
)

// Event contains the metadata needed to place one event, independently of
// the event's storage or rendered content.
type Event[R Role] struct {
	Seq         uint64
	Kind        Kind
	Role        R
	Turn        Turn
	Tool        ToolInvocation[R]
	Phase       string
	Status      string
	VisibleText bool
}
