package mobileview

// RepositorySources says which repository hosts the owner has connected.
type RepositorySources struct {
	Sources []RepositorySource `json:"sources"`
}

type RepositorySource struct {
	Kind      string `json:"kind"`
	Connected bool   `json:"connected"`
}

// NewRepositorySources lists every host the server knows, connected or not.
func NewRepositorySources(gitlab, github bool) RepositorySources {
	return RepositorySources{Sources: []RepositorySource{{Kind: "gitlab", Connected: gitlab}, {Kind: "github", Connected: github}}}
}

// AgentConnection is an agent's connection for the create form. CanLaunch
// alone decides whether the agent can start; the state and its reason only
// choose the words. The account, the key's expiry and the provider's text
// are not here. A running check always names its stage.
type AgentConnection struct {
	State        string `json:"state"`
	ReasonCode   string `json:"reason_code,omitempty"`
	CanLaunch    bool   `json:"can_launch"`
	CheckRunning bool   `json:"check_running"`
	CheckStage   string `json:"check_stage,omitempty"`
}

func NewAgentConnection(state, reason string, canLaunch bool, checkStage string) AgentConnection {
	if state == "" {
		state = UnknownCode
	}
	return AgentConnection{State: Code(state), ReasonCode: Code(reason), CanLaunch: canLaunch,
		CheckRunning: checkStage != "", CheckStage: Code(checkStage)}
}
