package workspace

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/mobileview"
	"github.com/koltsovdev/pandbox/internal/session"
)

func unreadOf(t *testing.T, snapshot Snapshot, id string) int {
	t.Helper()
	for _, value := range snapshot.Sessions {
		if value.ID == id {
			return value.Unread
		}
	}
	t.Fatalf("no session %q", id)
	return 0
}

// The browser and the device get the count in the snapshot and one update
// for each change of it. Zero is an absent field, and the activity time,
// which orders the list, stays.
func TestUnreadReachesBrowserAndDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		set := func(unread int, first uint64) {
			source.change(func(src *standSource) {
				value := src.conversations["headless"]
				value.UnreadConversationID = "private-chat-id"
				value.Unread, value.FirstUnreadSeq = unread, first
				src.conversations["headless"] = value
			})
		}
		set(3, 40)
		s := newStand(t, source)
		device := s.mustSubscribe("device")
		card := func(frames []Frame) (found []mobileview.SessionCard) {
			t.Helper()
			for _, payload := range payloads(frames) {
				if strings.Contains(payload, "private-chat-id") {
					t.Fatalf("conversation ID in mobile frame: %s", payload)
				}
				var message struct {
					Kind string                 `json:"kind"`
					Data mobileview.SessionCard `json:"data"`
				}
				if err := json.Unmarshal([]byte(payload), &message); err != nil {
					continue // another kind of data
				}
				if message.Kind == "session" && message.Data.ID == "headless" {
					found = append(found, message.Data)
				}
			}
			return found
		}
		first := card(available(t, device))
		if len(first) != 1 || first[0].Unread != 3 || first[0].FirstUnreadSeq != 40 {
			t.Fatalf("snapshot cards = %+v", first)
		}
		// The read place may move among more than 99 messages: the count stays
		// and the first message alone makes the update.
		for _, step := range []struct {
			unread int
			first  uint64
		}{{100, 41}, {100, 57}, {0, 0}} {
			unread := step.unread
			set(unread, step.first)
			s.manager.InvalidateConversationActivity("owner", "headless")
			// The next activity tick reads it, in half-second steps: a read
			// has one second.
			for waited := time.Duration(0); waited <= s.manager.cfg.ActivityEvery; waited += 500 * time.Millisecond {
				s.advance(500 * time.Millisecond)
			}
			cards := card(available(t, device))
			if len(cards) != 1 || cards[0].Unread != unread || cards[0].FirstUnreadSeq != step.first || !cards[0].LastActivityAt.Equal(*first[0].LastActivityAt) {
				t.Fatalf("%+v: cards = %+v", step, cards)
			}
			s.manager.mu.Lock()
			value := s.manager.owners["owner"].snapshot.Sessions
			s.manager.mu.Unlock()
			for _, item := range value {
				encoded, _ := json.Marshal(item)
				if strings.Contains(string(encoded), "private-chat-id") {
					t.Fatalf("conversation ID in session: %s", encoded)
				}
				var fields map[string]any
				_ = json.Unmarshal(encoded, &fields)
				for _, field := range []string{"unread", "first_unread_seq"} {
					if _, present := fields[field]; present != (item.ID == "headless" && unread > 0) {
						t.Fatalf("%s of %s with %d unread: %s", field, item.ID, unread, encoded)
					}
				}
			}
		}
	})
}

// A count that was not read keeps the previous one and its first message, in a
// full load and in a scoped read, while the rest of the metadata is new.
func TestAnUnreadCountNotReadKeepsThePreviousOne(t *testing.T) {
	isSevenFrom40 := func(value Session) bool {
		return value.Unread == 7 && value.FirstUnreadSeq == 40 && value.unreadConversationID == "reopened"
	}
	records := []session.Record{{ID: "chat", LaunchMode: session.LaunchHeadless, Status: session.StateReady}}
	answer, readErr := map[string]SessionConversation{"chat": {Mode: "solo", UnreadConversationID: "reopened", Unread: 7, FirstUnreadSeq: 40}}, error(nil)
	manager := &Manager{source: sidebarInventorySource{Source: &inventorySource{source: &memorySource{sessions: records}},
		read: func(string, []string) (map[string]SessionConversation, error) { return answer, readErr }}}
	previous, err := manager.load(t.Context(), "owner", Snapshot{})
	if err != nil || !isSevenFrom40(previous.Sessions[0]) {
		t.Fatalf("first load: %+v, %v", previous.Sessions[0], err)
	}
	answer = map[string]SessionConversation{"chat": {Mode: "pair", UnreadConversationID: "reopened", FirstUnreadSeq: 90, UnreadUnknown: true}}
	next, err := manager.load(t.Context(), "owner", previous)
	if err != nil || !isSevenFrom40(next.Sessions[0]) || next.Sessions[0].SessionMode != "pair" {
		t.Fatalf("unknown count: %+v, %v", next.Sessions[0], err)
	}
	value := next.Sessions[0]
	applySessionConversation(&value, sessionConversationRead{values: map[string]SessionConversation{"chat": {Mode: "solo", Unread: 9, UnreadUnknown: true}}})
	if !isSevenFrom40(value) || value.SessionMode != "solo" {
		t.Fatalf("scoped read of an unknown count: %+v", value)
	}
	readErr = errors.New("read failed")
	failed, err := manager.load(t.Context(), "owner", next)
	if err != nil || !isSevenFrom40(failed.Sessions[0]) {
		t.Fatalf("failed read: %+v, %v", failed.Sessions[0], err)
	}
	// When a reopened conversation ends, the chat can return to the
	// original launch. Its count is still pending.
	answer, readErr = map[string]SessionConversation{"chat": {Mode: "solo", UnreadConversationID: "original", UnreadUnknown: true}}, nil
	switched, err := manager.load(t.Context(), "owner", failed)
	if err != nil {
		t.Fatal(err)
	}
	applySessionConversation(&value, sessionConversationRead{values: answer})
	for path, got := range map[string]Session{"full": switched.Sessions[0], "scoped": value} {
		if got.Unread != 0 || got.FirstUnreadSeq != 0 || !got.unreadUnknown {
			t.Errorf("%s: previous conversation's count survived: %d from %d, pending %t", path, got.Unread, got.FirstUnreadSeq, got.unreadUnknown)
		}
	}
	answer = map[string]SessionConversation{"chat": {Mode: "solo"}}
	read, err := manager.load(t.Context(), "owner", failed)
	if err != nil || unreadOf(t, read, "chat") != 0 || read.Sessions[0].FirstUnreadSeq != 0 {
		t.Fatalf("read to the end: %+v, %v", read.Sessions[0], err)
	}
}

// On a cold database the count does not finish within the list's read. The
// list comes at once with the previous count, and the count follows without
// any new event; once it is read, nothing is read again.
func TestAnUnreadCountNotReadIsReadLater(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		set := func(unread int, unknown bool) {
			source.change(func(src *standSource) {
				value := src.conversations["headless"]
				value.Unread, value.UnreadUnknown = unread, unknown
				src.conversations["headless"] = value
			})
		}
		set(0, true)
		s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		browser := s.mustSubscribe("")
		counts := func() (found []any) {
			t.Helper()
			for _, payload := range payloads(available(t, browser)) {
				var message struct {
					Kind string         `json:"kind"`
					ID   string         `json:"id"`
					Data map[string]any `json:"data"`
				}
				if json.Unmarshal([]byte(payload), &message) == nil && message.Kind == "session" && message.ID == "headless" {
					found = append(found, message.Data["unread"])
				}
			}
			return found
		}
		wait := func(d time.Duration) {
			for waited := time.Duration(0); waited < d; waited += 500 * time.Millisecond {
				s.advance(500 * time.Millisecond)
			}
		}
		if got := counts(); len(got) != 1 || got[0] != nil {
			t.Fatalf("a list whose count was not read = %v", got)
		}
		reads := source.readCount("conversations")
		wait(30 * time.Second) // at 5, 10 and 20 seconds
		if got := source.readCount("conversations") - reads; got != 3 {
			t.Fatalf("%d reads of an unknown count in 30 seconds, want 3", got)
		}
		if got := counts(); len(got) != 0 {
			t.Fatalf("updates of an unknown count = %v", got)
		}
		set(4, false)
		wait(20 * time.Second)
		if got := counts(); len(got) != 1 || got[0] != float64(4) {
			t.Fatalf("updates with the count = %v, want one with 4", got)
		}
		reads = source.readCount("conversations")
		wait(time.Minute)
		if got := source.readCount("conversations") - reads; got != 0 {
			t.Fatalf("%d reads of a known count", got)
		}

		// A later failure keeps 4 and starts again with the next tick.
		set(9, true)
		s.manager.InvalidateConversationActivity("owner", "headless")
		wait(6 * time.Second)
		if got := counts(); len(got) != 0 {
			t.Fatalf("updates of a failed count = %v", got)
		}
		set(5, false)
		wait(6 * time.Second)
		if got := counts(); len(got) != 1 || got[0] != float64(5) {
			t.Fatalf("updates after the failure = %v, want one with 5", got)
		}
	})
}

// How far the owner has read is shown with the next flush, not with the
// activity tick, and costs one read of that sandbox alone.
func TestAReadPlaceIsShownAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		set := func(unread int) {
			source.change(func(src *standSource) {
				value := src.conversations["headless"]
				value.Unread = unread
				src.conversations["headless"] = value
			})
		}
		set(3)
		s := newStand(t, source)
		browser, device := s.mustSubscribe(""), s.mustSubscribe("device")
		available(t, browser)
		available(t, device)
		s.advance(s.manager.cfg.ActivityEvery + 100*time.Millisecond) // just after a tick
		available(t, browser)
		available(t, device)
		lists, inventories := source.readCount("conversations"), source.readCount("sessions")
		set(0)
		s.manager.RefreshSession("owner", "headless")
		s.flush()
		for name, stream := range map[string]*Subscription{"browser": browser, "device": device} {
			frames := payloads(available(t, stream))
			if len(frames) != 1 || !strings.Contains(frames[0], `"kind":"session"`) || strings.Contains(frames[0], `"unread"`) {
				t.Errorf("%s got %v, want one session without unread", name, frames)
			}
		}
		if lists, inventories := source.readCount("conversations")-lists, source.readCount("sessions")-inventories; lists != 1 || inventories != 0 {
			t.Errorf("%d metadata reads and %d inventory reads, want 1 and 0", lists, inventories)
		}
		s.manager.RefreshSession("another-owner", "headless")
		s.manager.RefreshSession("owner", "")
	})
}

// A sandbox that changes on every tick takes the owner's one read each time.
// A count that was not read goes with it instead of waiting for a free tick.
func TestABusySandboxDoesNotHoldBackAnotherCount(t *testing.T) {
	values := map[string]SessionConversation{"late": {Mode: "solo", UnreadUnknown: true}, "busy": {Mode: "solo", Unread: 1}}
	manager, _, conversations, stream := subscribeSidebar(t, []session.Record{
		{ID: "late", LaunchMode: session.LaunchHeadless, Status: session.StateReady},
		{ID: "busy", LaunchMode: session.LaunchHeadless, Status: session.StateReady},
	}, values)
	conversations.set("late", SessionConversation{Mode: "solo", Unread: 6})
	got := map[string]any{}
	for tick := 2; tick <= 4; tick++ {
		conversations.set("busy", SessionConversation{Mode: "solo", Unread: tick})
		manager.InvalidateConversationActivity("owner", "busy")
		manager.refreshActivity()
		for got["busy"] != float64(tick) {
			message := nextSessionUpsert(t, stream)
			got[message.ID] = message.Data.(map[string]any)["unread"]
		}
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if late := unreadOf(t, manager.owners["owner"].snapshot, "late"); late != 6 {
		t.Fatalf("the late count is %d after three busy ticks, want 6", late)
	}
	conversations.mu.Lock()
	defer conversations.mu.Unlock()
	if batches := conversations.batches[1:]; len(batches) != 3 || !slices.Equal(batches[0], []string{"busy", "late"}) || !slices.Equal(batches[1], []string{"busy"}) {
		t.Fatalf("batches = %v, want the late one in the first alone", batches)
	}
}
