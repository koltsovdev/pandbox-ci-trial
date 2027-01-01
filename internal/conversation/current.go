package conversation

// CurrentConversation is the index of the conversation a sandbox's chat opens,
// -1 for none. The conversation routes and the session list both ask it: the
// list must count the messages of the chat the reader can open.
//
// On an upgraded installation, the open-sandbox index still identifies any
// existing launch. Multiple closed historical records have no default.
func CurrentConversation(items []HistoryConversation) int {
	open, openCount, canonical := -1, 0, -1
	for i, item := range items {
		if item.Canonical {
			canonical = i
		}
		if !item.Status.Terminal() {
			open, openCount = i, openCount+1
		}
	}
	if openCount == 1 {
		return open
	}
	if canonical >= 0 {
		return canonical
	}
	if len(items) == 1 {
		return 0
	}
	return -1
}
