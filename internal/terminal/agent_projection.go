package terminal

// SemanticAgent contains presentation state. Observation revisions and clocks
// remain in the durable record for CAS, but never invalidate a read model.
func SemanticAgent(value *AgentMetadata) *AgentMetadata {
	if value == nil {
		return nil
	}
	result := *value
	result.ObservedAt = nil
	result.Revision = 0
	return &result
}
