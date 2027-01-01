package conversation

import "testing"

func TestCurrentConversationWithRetainedLaunches(t *testing.T) {
	canonical := HistoryConversation{ID: "canonical", Status: StatusStopped, Canonical: true}
	open := HistoryConversation{ID: "reopened", Status: StatusActive}
	otherOpen := HistoryConversation{ID: "other-open", Status: StatusActive}
	openCanonical := HistoryConversation{ID: "canonical", Status: StatusActive, Canonical: true}
	archived := HistoryConversation{ID: open.ID, Status: StatusStopped}
	other := HistoryConversation{ID: "other", Status: StatusStopped}

	for _, test := range []struct {
		name string
		rows []HistoryConversation
		want string
	}{
		{"no conversation", nil, ""},
		{"active older release record", []HistoryConversation{canonical, open}, open.ID},
		{"same active record in a different order", []HistoryConversation{open, canonical}, open.ID},
		{"two open records, one of the launch", []HistoryConversation{open, openCanonical}, openCanonical.ID},
		{"two open records without a binding", []HistoryConversation{open, otherOpen}, ""},
		{"closed older release record", []HistoryConversation{archived, canonical}, canonical.ID},
		{"sole older release record", []HistoryConversation{archived}, archived.ID},
		{"multiple closed records without a binding", []HistoryConversation{archived, other}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var current string
			if index := CurrentConversation(test.rows); index >= 0 {
				current = test.rows[index].ID
			}
			if current != test.want {
				t.Fatalf("current = %q, want %q", current, test.want)
			}
		})
	}
}
