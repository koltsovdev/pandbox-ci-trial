package installation

import "testing"

func TestChatMessageFilterPersistedBits(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  ChatMessageFilter
		want ChatMessageFilter
	}{
		{"peer", ChatMessagePeer, 1},
		{"tools", ChatMessageTools, 2},
		{"peers", ChatMessageBetweenAgents, 4},
		{"system", ChatMessageSystem, 8},
	} {
		if tc.got != tc.want {
			t.Errorf("stored %s bit = %d, want %d", tc.name, tc.got, tc.want)
		}
	}
}
