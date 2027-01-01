package workspace

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// A change marked while the owner's first load runs may be newer than what
// the load has read. The activity tick keeps its mark until the subscription
// is there, and the browser gets the change without another signal.
func TestAMarkDuringTheFirstLoadReachesTheSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &changingConversationSource{ended: t.Context().Done(), values: map[string]SessionConversation{"chat": {Mode: "solo", Unread: 1}},
			Source: &inventorySource{source: &memorySource{sessions: []session.Record{{ID: "chat", LaunchMode: session.LaunchHeadless, Status: session.StateReady}}}}}
		cfg := DefaultConfig()
		cfg.RefreshEvery, cfg.HeartbeatEvery, cfg.ActivityEvery = time.Hour, time.Hour, 200*time.Millisecond
		cfg.CoalesceEvery = 50 * time.Millisecond
		manager, err := NewManager(t.Context(), source, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		gate := source.hold()
		subscribed := make(chan *Subscription, 1)
		go func() {
			stream, err := manager.Subscribe(t.Context(), "owner")
			if err != nil {
				t.Error(err)
			}
			subscribed <- stream
		}()
		<-gate.started // the load has read one unread message
		source.pass()
		source.set("chat", SessionConversation{Mode: "solo", Unread: 2})
		manager.InvalidateConversationActivity("owner", "chat")
		time.Sleep(500 * time.Millisecond) // two activity ticks take the mark
		close(gate.release)
		stream := <-subscribed
		if stream == nil {
			return
		}
		defer stream.Close()
		first := nextMessage(t, stream)
		for first.Kind != "session" {
			first = nextMessage(t, stream)
		}
		if got := first.Data.(map[string]any)["unread"]; got != float64(1) {
			t.Fatalf("the first list has %v unread, want the 1 its load read", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		manager.mu.Lock()
		unread := manager.owners["owner"].snapshot.Sessions[0].Unread
		manager.mu.Unlock()
		if unread != 2 {
			t.Fatalf("the list has %d unread after the mark, want 2", unread)
		}
		if got := nextSessionUpsert(t, stream).Data.(map[string]any)["unread"]; got != float64(2) {
			t.Fatalf("the update has %v unread, want 2", got)
		}
	})
}

// A first load that fails leaves nothing to read again: the next
// subscription loads everything.
func TestAMarkOfAFailedFirstLoadIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		source.change(func(src *standSource) { src.sessionErr = errors.New("inventory unavailable") })
		s := newStand(t, source)
		s.hold("sessions")
		failed := make(chan error, 1)
		go func() {
			_, err := s.manager.Subscribe(t.Context(), "owner")
			failed <- err
		}()
		synctest.Wait()
		s.manager.InvalidateConversationActivity("owner", "headless")
		time.Sleep(s.manager.cfg.ActivityEvery + time.Second)
		s.release("sessions")
		if err := <-failed; err == nil {
			t.Fatal("subscribed without an inventory")
		}
		s.manager.mu.Lock()
		defer s.manager.mu.Unlock()
		if owner := s.manager.owners["owner"]; owner != nil && len(owner.summaryChanges) != 0 {
			t.Fatalf("marks left without a subscription: %v", owner.summaryChanges)
		}
	})
}

// The list is open and a load brings a new sandbox. A change of it marked
// meanwhile is kept, though the list does not know the sandbox yet.
func TestAMarkOfASandboxThatALoadBringsIsKept(t *testing.T) {
	headless := func(id string) session.Record {
		return session.Record{ID: id, LaunchMode: session.LaunchHeadless, Status: session.StateReady}
	}
	manager, source, conversations, stream := subscribeSidebar(t, []session.Record{headless("known")}, map[string]SessionConversation{
		"known": {Mode: "solo"}, "new": {Mode: "solo", Unread: 1}})
	source.mu.Lock()
	source.sessions = []session.Record{headless("known"), headless("new")}
	source.mu.Unlock()
	gate := conversations.hold()
	manager.Invalidate("owner")
	gate.waitStarted(t, "the load's read")
	conversations.pass()
	conversations.set("new", SessionConversation{Mode: "solo", Unread: 2})
	manager.InvalidateConversationActivity("owner", "new")
	tickActivity(manager)
	close(gate.release)
	for _, want := range []float64{1, 2} {
		message := nextSessionUpsert(t, stream)
		if got := message.Data.(map[string]any)["unread"]; message.ID != "new" || got != want {
			t.Fatalf("%s has %v unread, want new with %v", message.ID, got, want)
		}
	}
}
