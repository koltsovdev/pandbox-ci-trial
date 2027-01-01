//go:build integration

package mongodb

import (
	"slices"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/conversation"
)

// The history limit removes unread messages of an idle conversation. The
// session list is told, and its count is of the messages that are left.
func TestRemovedUnreadHistoryIsToldToTheList(t *testing.T) {
	u := newUnreadStand(t)
	for _, id := range []string{"chat", "quiet"} {
		seedProviderSandbox(t, u.store, id, u.from)
	}
	u.chat("chat-conversation", "chat", nil)
	u.chat("quiet-conversation", "quiet", nil)
	u.journal("chat-conversation", repeated(8, said("text"))...)
	late := &feedJournal{t: t, store: u.store, id: "quiet-conversation", at: u.from.Add(20 * time.Minute)}
	late.add(said("newer than all of them"))
	late.flush()
	u.want("before the removal", "chat", 8, 1)

	keeper := quietKeeper(u.store)
	keeper.hysteresisMin, keeper.roundMin = 0, 1
	var told []string
	keeper.OnEventsRemoved(func(owner, sandbox string) {
		told = append(told, owner+"/"+sandbox)
		if left := u.list("chat")["chat"]; left.Unread >= 8 || left.Unread == 0 || left.FirstUnreadSeq != uint64(9-left.Unread) {
			t.Errorf("%d unread from %d when the list is told", left.Unread, left.FirstUnreadSeq)
		}
	})
	estimate, err := keeper.estimateUse(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	size := estimate.UsedBytes / 40
	if removed, err := keeper.round(t.Context(), estimate.UsedBytes, estimate.UsedBytes-size); err != nil || removed != 1 {
		t.Fatalf("removed %d units, %v", removed, err)
	}
	if !slices.Equal(told, []string{"owner/chat"}) {
		t.Fatalf("told of %v, want the one sandbox that lost messages", told)
	}
	u.want("the other sandbox", "quiet", 1, 1)
	left, err := u.store.ConversationEventsAfter(t.Context(), "chat-conversation", 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	u.want("the messages left", "chat", len(left), left[0].Seq)

	// An event of a conversation that is not there costs the removal nothing.
	u.journal("lost-conversation", conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary})
	keeper.tellRemoved(t.Context(), "lost-conversation")
	if len(told) != 1 {
		t.Fatalf("told of %v", told)
	}
}
