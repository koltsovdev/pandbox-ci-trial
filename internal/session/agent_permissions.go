package session

// The common permission choice belongs to the accepted initial provider only.
// Installing both CLIs does not authorize either one's future conversations.
func selectedAgentKind(request CreateRequest) string {
	if request.LaunchMode == LaunchHeadless && request.AgentSelection != nil {
		return request.AgentSelection.Kind
	}
	if request.InitialTerminal != nil {
		return request.InitialTerminal.LaunchKind
	}
	return ""
}
