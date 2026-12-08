package recap

// ConversationSource is the persisted binding that authorizes a chat recap.
// The primary thread determines cadence; both bindings fence publication.
type ConversationSource struct {
	ID       string
	Stopping bool
	Primary  AgentSource
	Peer     AgentSource
}

type AgentSource struct {
	Kind       string
	Thread     string
	Generation int
}
