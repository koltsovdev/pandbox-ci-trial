//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/workspace"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// unreadStand is a store that counts unread messages from a date.
type unreadStand struct {
	t     *testing.T
	store *Store
	from  time.Time
}

func newUnreadStand(t *testing.T) *unreadStand {
	t.Helper()
	u := &unreadStand{t: t, store: pairMongoStore(t), from: time.Now().UTC().Truncate(time.Millisecond)}
	if err := u.store.StartUnreadCounting(t.Context(), u.from); err != nil {
		t.Fatal(err)
	}
	if err := u.store.BuildUnreadIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	return u
}

// chat stores a conversation of a sandbox; change completes it.
func (u *unreadStand) chat(id, sandbox string, change func(*conversation.Conversation)) {
	u.t.Helper()
	value := conversation.Conversation{ID: id, SessionID: sandbox, OwnerID: "owner", IdempotencyKey: id, Fingerprint: strings.Repeat("f", 64),
		Status: conversation.StatusStopped, Participants: []conversation.Participant{{Role: conversation.Primary}}, Revision: 1, EventSeq: 1,
		CreatedAt: u.from, UpdatedAt: u.from, ActivityAt: u.from}
	if change != nil {
		change(&value)
	}
	if ok, err := u.store.InsertConversation(u.t.Context(), value); err != nil || !ok {
		u.t.Fatalf("insert %s: %v %v", id, ok, err)
	}
}

// journal stores events of a conversation from the counting date on.
func (u *unreadStand) journal(id string, events ...conversation.Event) {
	u.t.Helper()
	j := &feedJournal{t: u.t, store: u.store, id: id, at: u.from}
	for _, event := range events {
		j.add(event)
	}
	j.flush()
}

func (u *unreadStand) list(ids ...string) map[string]workspace.SessionConversation {
	u.t.Helper()
	got, err := u.store.SessionConversations(u.t.Context(), "owner", ids, chatintegrations.ConversationLinks{})
	if err != nil {
		u.t.Fatal(err)
	}
	return got
}

// want checks how many messages are unread and the sequence of the first.
func (u *unreadStand) want(what, sandbox string, unread int, first uint64) {
	u.t.Helper()
	if got := u.list(sandbox)[sandbox]; got.Unread != unread || got.FirstUnreadSeq != first || got.UnreadUnknown {
		u.t.Fatalf("%s: %d unread from %d (unknown %t), want %d from %d", what, got.Unread, got.FirstUnreadSeq, got.UnreadUnknown, unread, first)
	}
}

func said(text string) conversation.Event {
	return conversation.Event{Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": text}}
}

func repeated(count int, event conversation.Event) []conversation.Event {
	return slices.Repeat([]conversation.Event{event}, count)
}

// The query counts exactly the events conversation.Event.CountsAsUnread does.
func TestUnreadCountFollowsTheRuleOnMongo(t *testing.T) {
	u := newUnreadStand(t)
	file := conversation.Event{Type: conversation.EventAgentFileExport, Role: conversation.Primary}
	tool := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Data: map[string]any{"text": "ls"}}
	fromPeer := said("from the peer")
	fromPeer.Role = conversation.Peer
	blanks := " \t\n\v\f\r\u0085\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000"
	events := []conversation.Event{said("text"), file, file, tool, fromPeer, {Type: conversation.EventAgentFileExport, Role: conversation.Peer},
		said(""), said(blanks), said(blanks + "."), said("\u200b"), {Type: conversation.EventAgentText, Role: conversation.Primary},
		{Type: conversation.EventUserInput, Role: conversation.Primary, Data: map[string]any{"text": "go on"}}}
	for _, blank := range blanks {
		events = append(events, said(string(blank)))
	}
	ids := make([]string, len(events))
	for i, event := range events {
		ids[i] = fmt.Sprintf("rule-%d", i)
		u.chat(ids[i], ids[i], nil)
		u.journal(ids[i], event)
	}
	u.chat("all", "all", nil)
	u.journal("all", events...)
	counts, err := u.store.unreadOf(t.Context(), append(ids, "all"), u.from)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for i, event := range events {
		var want unreadMessages
		if event.CountsAsUnread() {
			want = unreadMessages{Count: 1, First: 1}
		}
		total += want.Count
		if counts[ids[i]] != want {
			t.Errorf("%s of %s %q: counted %+v, want %+v", event.Type, event.Role, event.Data["text"], counts[ids[i]], want)
		}
	}
	if total != 5 || counts["all"] != (unreadMessages{Count: total, First: 1}) {
		t.Fatalf("a text, two files and two more texts: counted %+v, the rule %d, want 5 from 1", counts["all"], total)
	}
}

func TestUnreadCountHasItsLimitAfterTheFilter(t *testing.T) {
	u := newUnreadStand(t)
	tool := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary}
	for _, id := range []string{"tools", "many", "mixed", "old", "removed"} {
		seedProviderSandbox(t, u.store, id, u.from)
		u.chat(id, id, nil)
	}
	u.journal("tools", append(repeated(150, tool), said("the answer"))...)
	u.want("an answer behind 150 tools", "tools", 1, 151)

	u.journal("many", repeated(130, said("text"))...)
	u.want("130 messages", "many", conversation.UnreadLimit, 1)
	mark := func(id string, through uint64) {
		t.Helper()
		if _, err := u.store.AdvanceRead(t.Context(), "owner", id, through); err != nil {
			t.Fatal(err)
		}
	}
	mark("many", 10)
	u.want("still more than 99", "many", conversation.UnreadLimit, 11)
	mark("many", 31)
	u.want("99 after the read place", "many", 99, 32)
	mark("many", 130)
	u.want("read to the end", "many", 0, 0)

	u.journal("mixed", tool, said("text"), tool, tool, said(""), said("text"), tool, said("text"))
	u.want("messages between tools", "mixed", 3, 2)
	mark("mixed", 3)
	u.want("read through a tool after the first", "mixed", 2, 6)
	mark("mixed", 6)
	u.want("read through the second", "mixed", 1, 8)

	// A message before the first start with counts is read; one of that very
	// moment is not.
	j := &feedJournal{t: t, store: u.store, id: "old", at: u.from.Add(-3 * time.Millisecond)}
	for range 4 {
		j.add(said("text")) // the last two at the boundary and after it
	}
	j.flush()
	u.want("messages around the boundary", "old", 2, 3)

	// The history limit removes messages below its floor, also ones that
	// are not deleted yet, whichever is higher: the floor or the read place.
	u.journal("removed", repeated(10, said("text"))...)
	mark("removed", 2)
	if err := u.store.raiseEventFloor(t.Context(), "removed", 6); err != nil {
		t.Fatal(err)
	}
	u.want("above the floor", "removed", 4, 7)
	if err := u.store.removeEventPrefix(t.Context(), "removed", 6); err != nil {
		t.Fatal(err)
	}
	u.want("after the removal", "removed", 4, 7)
	mark("removed", 9)
	u.want("above the read place", "removed", 1, 10)
}

// The list counts the conversation the chat opens.
func TestUnreadCountsTheConversationTheChatOpens(t *testing.T) {
	u := newUnreadStand(t)
	open := func(c *conversation.Conversation) { c.Status = conversation.StatusActive }
	launch := func(c *conversation.Conversation) { c.LaunchSession = c.SessionID }
	receipt := func(c *conversation.Conversation) { c.Status, c.EventSeq = conversation.StatusFailed, 0 }
	foreign := func(c *conversation.Conversation) { c.OwnerID = "other" }
	type saved struct {
		unread int
		change func(*conversation.Conversation)
	}
	cases := map[string]struct {
		saved []saved
		want  int
	}{
		"one open":                     {[]saved{{1, launch}, {2, open}, {4, nil}}, 2},
		"two open and the launch":      {[]saved{{1, open}, {2, open}, {4, launch}}, 4},
		"two open without a launch":    {[]saved{{1, open}, {2, open}}, 0},
		"closed with a launch":         {[]saved{{1, launch}, {2, nil}}, 1},
		"two closed without a launch":  {[]saved{{1, nil}, {2, nil}}, 0},
		"the only one, closed":         {[]saved{{3, nil}}, 3},
		"a hidden receipt beside it":   {[]saved{{3, nil}, {5, receipt}}, 3},
		"only a hidden receipt":        {[]saved{{5, receipt}}, 0},
		"another owner's beside it":    {[]saved{{3, nil}, {5, foreign}}, 3},
		"no conversation in a sandbox": {nil, 0},
	}
	var ids []string
	for name, tc := range cases {
		seedProviderSandbox(t, u.store, name, u.from)
		ids = append(ids, name)
		for i, item := range tc.saved {
			id := fmt.Sprintf("%s-%d", name, i)
			u.chat(id, name, func(c *conversation.Conversation) {
				c.CreatedAt = u.from.Add(time.Duration(i) * time.Second)
				if item.change != nil {
					item.change(c)
				}
			})
			u.journal(id, repeated(item.unread, said("text"))...)
		}
	}
	got := u.list(ids...)
	for name, tc := range cases {
		if got[name].Unread != tc.want || got[name].FirstUnreadSeq != uint64(min(tc.want, 1)) || got[name].UnreadUnknown {
			t.Errorf("%s: %d unread from %d, want %d from the first", name, got[name].Unread, got[name].FirstUnreadSeq, tc.want)
		}
		// The rest of the list follows the latest visible conversation as before.
		items, err := u.store.ConversationsOn(t.Context(), "owner", name)
		if err != nil {
			t.Fatal(err)
		}
		if i := conversation.CurrentConversation(items); i >= 0 && got[name].UnreadConversationID != items[i].ID {
			t.Errorf("%s: counted conversation %q, want %q", name, got[name].UnreadConversationID, items[i].ID)
		}
		if _, listed := got[name]; listed != (len(items) > 0) {
			t.Errorf("%s: metadata %t with %d visible conversations", name, listed, len(items))
		}
	}
}

// replaceReads puts a view in place of the read places, whose every read
// evaluates broken; restore brings an empty collection back.
func (u *unreadStand) replaceReads(broken bson.M) (restore func()) {
	u.t.Helper()
	database, ctx := u.store.database, context.WithoutCancel(u.t.Context())
	if err := database.Collection(ConversationReadsCollection).Drop(ctx); err != nil {
		u.t.Fatal(err)
	}
	if err := database.CreateView(ctx, ConversationReadsCollection, ConversationsCollection, bson.A{bson.M{"$project": bson.M{"through": broken}}}); err != nil {
		u.t.Fatal(err)
	}
	return func() {
		u.t.Helper()
		if err := database.Collection(ConversationReadsCollection).Drop(ctx); err != nil {
			u.t.Fatal(err)
		}
	}
}

// A failed count costs the list nothing but the count, and one log line
// until a count works again.
func TestAFailedUnreadCountLeavesTheList(t *testing.T) {
	u := newUnreadStand(t)
	seedProviderSandbox(t, u.store, "chat", u.from)
	u.chat("original", "chat", nil)
	u.journal("original", said("text"))
	seedProviderSandbox(t, u.store, "closed", u.from)
	u.chat("first", "closed", nil)
	u.chat("second", "closed", nil)
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, lines := range []int{1, 2} {
		restore := u.replaceReads(bson.M{"$divide": bson.A{1, bson.M{"$size": bson.A{bson.A{}}}}})
		for range 3 {
			list := u.list("chat", "closed")
			if value := list["chat"]; value.Mode != workspace.SessionModeSolo || !value.UnreadUnknown || value.UnreadConversationID != "original" {
				t.Fatalf("a failed count = %+v", value)
			}
			if value := list["closed"]; value.UnreadUnknown || value.UnreadConversationID != "" {
				t.Fatalf("no current conversation = %+v", value)
			}
		}
		if got := strings.Count(logged.String(), "unread_count_failed"); got != lines {
			t.Fatalf("%d log lines, want %d:\n%s", got, lines, logged.String())
		}
		restore()
		u.want("after the failure", "chat", 1, 1)
	}
}

// One batch reads the unread messages of its conversations and nothing else
// of their journals, through the index of the count. A sort in memory would
// read all 300 messages of the long one before it took the first 100.
func TestUnreadCountIsBoundedByItsIndex(t *testing.T) {
	u := newUnreadStand(t)
	tool := conversation.Event{Type: conversation.EventAgentTool, Role: conversation.Primary, Data: map[string]any{"output": "ok"}}
	var many []conversation.Event
	for range 300 {
		many = append(append(many, repeated(10, tool)...), said("text"))
	}
	u.chat("many", "many", nil)
	u.journal("many", many...)
	u.chat("few", "few", nil)
	u.journal("few", append(repeated(3000, tool), repeated(5, said("text"))...)...)
	u.chat("read", "read", nil)
	u.journal("read", repeated(500, said("text"))...)
	if _, err := u.store.AdvanceRead(t.Context(), "owner", "read", 500); err != nil {
		t.Fatal(err)
	}
	// A long conversation from before the counts, never opened since: no read
	// place, and nothing of it in the index.
	u.chat("old", "old", nil)
	old := &feedJournal{t: t, store: u.store, id: "old", at: u.from.Add(-time.Hour)}
	for range 2000 {
		old.add(said("text"))
	}
	old.flush()
	for ids, bound := range map[string]int64{"old": 0, "read": 0, "few": 5, "many": conversation.UnreadLimit, "many few read old": conversation.UnreadLimit + 5} {
		if docs := u.unreadDocuments(strings.Fields(ids)); docs > bound {
			t.Errorf("%s: the count examined %d events, want at most %d", ids, docs, bound)
		}
	}
}

// unreadDocuments explains the count of conversations and returns how many
// events it read. Those it read must come from the count's index; an empty
// range costs the same in any.
func (u *unreadStand) unreadDocuments(ids []string) (examined int64) {
	t := u.t
	t.Helper()
	var plan bson.M
	if err := u.store.database.RunCommand(t.Context(), bson.D{{Key: "explain", Value: bson.D{{Key: "aggregate", Value: ConversationsCollection},
		{Key: "pipeline", Value: unreadPipeline(ids, u.from)}, {Key: "cursor", Value: bson.M{}}}},
		{Key: "verbosity", Value: "executionStats"}}).Decode(&plan); err != nil {
		t.Fatal(err)
	}
	lookups := 0
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case bson.M:
			if lookup, ok := value["$lookup"].(bson.D); ok && slices.ContainsFunc(lookup, func(e bson.E) bool { return e.Key == "from" && e.Value == ConversationEventsCollection }) {
				docs, executed := value["totalDocsExamined"].(int64)
				if !executed {
					break // the same stage among the planner's own
				}
				lookups++
				examined += docs
				if used := fmt.Sprint(value["indexesUsed"]); docs > 0 && !strings.Contains(used, unreadIndexName) || fmt.Sprint(value["collectionScans"]) != "0" {
					t.Errorf("the events lookup examined %d documents with %s", docs, used)
				}
			}
			for _, item := range value {
				visit(item)
			}
		case bson.D:
			visit(asMap(value))
		case bson.A:
			for _, item := range value {
				visit(item)
			}
		}
	}
	visit(plan)
	if lookups != 1 {
		t.Fatalf("%d event lookups in the plan: %v", lookups, plan)
	}
	return examined
}

func asMap(document bson.D) bson.M {
	fields := make(bson.M, len(document))
	for _, field := range document {
		fields[field.Key] = field.Value
	}
	return fields
}

// A count that does not finish in the time of the list's read costs the list
// nothing else: it answers when that time ends, not with an error.
func TestASlowUnreadCountLeavesTheListInTime(t *testing.T) {
	u := newUnreadStand(t)
	seedProviderSandbox(t, u.store, "chat", u.from)
	u.chat("chat", "chat", nil)
	u.journal("chat", said("text"))
	restore := u.replaceReads(bson.M{"$function": bson.M{"body": "function() { sleep(3000); return 0 }", "args": bson.A{}, "lang": "js"}})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	started := time.Now()
	got, err := u.store.SessionConversations(ctx, "owner", []string{"chat"}, chatintegrations.ConversationLinks{})
	took := time.Since(started)
	if err != nil || got["chat"].Mode != workspace.SessionModeSolo || !got["chat"].UnreadUnknown || took < 900*time.Millisecond || took > 2*time.Second {
		t.Fatalf("list = %+v, %v after %s", got, err, took)
	}
	restore()
	u.want("the next read", "chat", 1, 1)
}
