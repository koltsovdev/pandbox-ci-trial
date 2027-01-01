package mattermost

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

type pickerStore struct {
	listErr error
	mattermostConnections
	sandboxes                      []session.Record
	rooms                          []conversation.Conversation
	lists, batches, names, singles int
}

func (s *pickerStore) List(context.Context, string) ([]session.Record, error) {
	s.lists++
	return slices.Clone(s.sandboxes), s.listErr
}

func (s *pickerStore) OpenChatConversations(_ context.Context, _ string, ids []string) ([]conversation.Conversation, error) {
	s.batches++
	if len(ids) != len(s.sandboxes) {
		return nil, fmt.Errorf("got %d sessions", len(ids))
	}
	return s.rooms, nil
}

func (s *pickerStore) ChatProfileNames(context.Context, string, []string) (map[string]string, error) {
	s.names++
	return map[string]string{"profile": "Shared"}, nil
}

func (s *pickerStore) OpenConversationIDOn(ctx context.Context, owner, id string) (string, error) {
	s.singles++
	return s.mattermostConnections.OpenConversationIDOn(ctx, owner, id)
}

func (s *pickerStore) ConversationByID(ctx context.Context, id string) (conversation.Conversation, error) {
	s.singles++
	return s.mattermostConnections.ConversationByID(ctx, id)
}

func pickerFixture(t *testing.T, n int) (*roomSettingsFixture, *worker, *room, *pickerStore) {
	t.Helper()
	f, w, r := newRoomSettingsFixture(t, false)
	store := &pickerStore{mattermostConnections: mattermostConnections{createdRoomLinks: &createdRoomLinks{}}}
	now := time.Now()
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("room-%02d", i)
		sandbox := session.Record{ID: "sandbox-" + name, OwnerID: w.owner, Title: "Title " + name, RepositoryPath: "team/project", ProfileID: "profile",
			DisplayIdentity: &session.DisplayIdentity{Name: name}, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true,
			CreatedAt: now.Add(-time.Duration((i-1)/2) * time.Hour)}
		room := conversation.Conversation{ID: name, OwnerID: w.owner, SessionID: sandbox.ID, Status: conversation.StatusActive,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}}}}
		store.sandboxes = append(store.sandboxes, sandbox)
		store.rooms = append(store.rooms, room)
		if i == 10 {
			store.sandbox, store.accepted = sandbox, room
			store.remote = chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "other", ConversationID: name, Generation: "existing"}
		}
	}
	slices.Reverse(store.sandboxes)
	w.service.deps.Links = store
	w.service.deps.Connections = &chatintegrations.RoomConnections{Store: store, Sandboxes: store, Fence: store}
	postRoomCommand(w, r, "open-picker", "", "connect")
	return f, w, r, store
}

func checkPickerPage(t *testing.T, f *roomSettingsFixture, first, count int, nav ...string) {
	t.Helper()
	groups := f.currentGroups()
	if len(groups) != 1 || groups[0].Title != "Running sandboxes" {
		t.Fatalf("expected one list for %d rooms, got %+v", count, groups)
	}
	lines := strings.Split(groups[0].Text, "\n")
	actions := groups[0].Actions
	if len(lines) != count || len(actions) != count+len(nav) || len(actions) > 12 {
		t.Fatalf("got %d lines and %d actions for %d rooms", len(lines), len(actions), count)
	}
	for i, line := range lines {
		n := first + i
		name := fmt.Sprintf("room-%02d", n)
		if !strings.HasPrefix(line, fmt.Sprintf("%d. %s · Title %s", n, name, name)) ||
			!strings.Contains(line, " · Shared · GPT-6.1 Sol · ") || actions[i].Name != name {
			t.Fatalf("room %d: %q, %q", n, line, actions[i].Name)
		}
		if strings.HasSuffix(line, " · in Telegram") != (n == 10) {
			t.Fatalf("wrong connection status: %q", line)
		}
	}
	for i, label := range nav {
		if actions[count+i].Name != label {
			t.Fatalf("missing %s", label)
		}
	}
}

func TestMattermostConnectPickerPages(t *testing.T) {
	for _, n := range []int{0, 1, 10, 11, 21} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f, w, r, store := pickerFixture(t, n)
			if n == 0 {
				if r.interaction != nil || !strings.Contains(strings.Join(f.messages(), " "), "No running sandboxes") || store.batches != 0 {
					t.Fatal("incorrect empty state")
				}
				return
			}
			if n <= 10 {
				checkPickerPage(t, f, 1, n)
			} else {
				checkPickerPage(t, f, 1, 10, "Next")
			}
			if store.batches != 1 || store.names != 1 || store.lists != 1 || store.singles != 0 {
				t.Fatal("picker did not batch its reads")
			}
			if n <= 10 {
				return
			}
			firstPost := r.postID
			old := roomButton(t, w, r, "room-10")
			reads := f.accessReads.Load()
			pressRoomButton(t, w, r, "Next")
			if n == 11 {
				checkPickerPage(t, f, 11, 1, "Previous")
			} else {
				checkPickerPage(t, f, 11, 10, "Previous", "Next")
			}
			if got := f.accessReads.Load() - reads; got != 6 || store.batches != 2 || store.names != 2 || store.lists != 2 || store.singles != 0 {
				t.Fatalf("Next: membership=%d, sessions=%d, rooms=%d, profiles=%d, individual=%d", got, store.lists, store.batches, store.names, store.singles)
			}
			if response, err := w.service.Action(old); err != nil || !strings.Contains(response.EphemeralText, "expired") {
				t.Fatalf("old callback=%+v, %v", response, err)
			}
			if n == 21 {
				pressRoomButton(t, w, r, "Next")
				checkPickerPage(t, f, 21, 1, "Previous")
				pressRoomButton(t, w, r, "Previous")
				checkPickerPage(t, f, 11, 10, "Previous", "Next")
			}
			store.rooms[0].Participants[0].Spec.Effort = "low"
			pressRoomButton(t, w, r, "Previous")
			checkPickerPage(t, f, 1, 10, "Next")
			if !strings.Contains(f.groups[0].Text, "Low") || r.postID != firstPost || len(f.messages()) != 1 {
				t.Fatal("the post did not refresh in place")
			}
			pressRoomButton(t, w, r, "room-10")
			if !strings.Contains(f.card.Text, "Connect to room-10?") || !strings.Contains(f.card.Text, "another chat") {
				t.Fatalf("wrong tenth choice: %s", f.card.Text)
			}
			pressRoomButton(t, w, r, "Cancel")
			checkPickerPage(t, f, 1, 10, "Next")
			if n == 21 {
				pressRoomButton(t, w, r, "Next")
				checkPickerPage(t, f, 11, 10, "Previous", "Next")
				pressRoomButton(t, w, r, "Previous")
				checkPickerPage(t, f, 1, 10, "Next")
			}
		})
	}
}

func TestMattermostConnectPickerConnectedHere(t *testing.T) {
	f, w, r, store := pickerFixture(t, 1)
	store.sandbox, store.accepted = store.sandboxes[0], store.rooms[0]
	link := Link{Instance: w.server, ChannelID: r.id, ConversationID: store.accepted.ID}
	if err := store.InsertMattermostLinkAt(t.Context(), link, 0); err != nil {
		t.Fatal(err)
	}
	postRoomCommand(w, r, "again", "", "connect")
	if len(f.groups) != 1 || !strings.HasSuffix(f.groups[0].Text, " · connected here") || strings.Contains(f.groups[0].Text, "in Mattermost") || len(f.groups[0].Actions) != 0 || store.link != link {
		t.Fatal("the current room should have a label and no button")
	}
}

func TestMattermostConnectDescriptionUsesCurrentWindow(t *testing.T) {
	now := time.Unix(1234567, 0)
	sandbox := session.Record{DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}, Title: "Check\n@channel [title](https://example.org) www.example.org", TaskDescription: "hidden-task", RepositoryPath: "team/" + strings.Repeat("ø", 120) + "/project", CreatedAt: now.Add(-5 * time.Hour)}
	model, effort := "gpt-6.1-sol", "high"
	window, pct := int64(200), int64(75)
	room := conversation.Conversation{Participants: []conversation.Participant{
		{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "previous", Effort: "low"}, Generation: 2, ExecutionID: "current", State: conversation.AgentWorking,
			Confirmed: conversation.Confirmation{Model: &model, Effort: &effort}, Context: &execution.ClaudeContext{Used: 50, Window: &window, Model: model}},
		{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"},
			Context: &execution.ClaudeContext{Used: 60, Window: &window, PercentageBase: "threshold", Percentage: &pct}},
	}}
	text := connectDescription(sandbox, room, "@here **dev**", now)
	for _, want := range []string{"himalia", "Check @\u200bchannel", "5 hours ago", "team/", "…", "/project", "@\u200bhere", "GPT-6.1 Sol High ctx 25% + Opus 5.5 Max ctx 30%"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %q", want, text)
		}
	}
	for _, bad := range []string{"hidden-task", "previous", "@channel", "@here", "[title](", "https://", "www.", "example.org", "**dev**", "75%", "�"} {
		if strings.Contains(text, bad) {
			t.Errorf("unsafe or stale %q in %q", bad, text)
		}
	}
	if strings.Contains(text, "\n") {
		t.Fatalf("embedded line break in %q", text)
	}
	sandbox.Title, sandbox.RepositoryPath, sandbox.CreatedAt = "", "", now.Add(-48*time.Hour)
	for _, stale := range []string{"", "previous"} {
		room.Participants[0].Context.Model = stale
		room.Participants[1].Context.Window = nil
		text = connectDescription(sandbox, room, "", now)
		if !strings.HasSuffix(text, "GPT-6.1 Sol High ctx — + Opus 5.5 Max ctx —") || !strings.Contains(text, "2 days ago") || !strings.Contains(text, "no repository · —") || strings.Contains(text, "hidden-task") {
			t.Fatalf("wrong fallback: %q", text)
		}
	}
	room.Participants[1].Context.PercentageBase = "window"
	if !strings.Contains(connectDescription(sandbox, room, "", now), "Max ctx 75%") {
		t.Fatal("lost a known window percentage")
	}
}

func TestMattermostConnectPickerLongNames(t *testing.T) {
	f, w, r, store := pickerFixture(t, 21)
	for i := range store.sandboxes {
		sandbox := &store.sandboxes[i]
		sandbox.Title = "Title " + sandbox.DisplayIdentity.Name + " " + strings.Repeat("界", 180)
		sandbox.RepositoryPath = "team/" + strings.Repeat("ø", 300) + "/project"
	}
	pressRoomButton(t, w, r, "Next")
	checkPickerPage(t, f, 11, 10, "Previous", "Next")
	for _, line := range strings.Split(f.groups[0].Text, "\n") {
		if !strings.Contains(line, "界…") || !strings.Contains(line, "team/") || !strings.Contains(line, "/project") || strings.Contains(line, "�") {
			t.Fatalf("long list entry: %q", line)
		}
	}
	// Check the actual action label as well as its numbered entry.
	store.sandboxes[0].DisplayIdentity.Name = "A\n@here [link](https://example.org) " + strings.Repeat("界", 120)
	pressRoomButton(t, w, r, "Next")
	group := f.currentGroups()[0]
	label := group.Actions[0].Name
	for _, text := range []string{label, group.Text} {
		if strings.ContainsAny(text, "\r\n") || strings.Contains(text, "@here") || strings.Contains(text, "[link](") || strings.Contains(text, "https://") || strings.Contains(text, "example.org") {
			t.Fatalf("unexpected formatting in %q", text)
		}
	}
	if len([]rune(label)) != 80 || !strings.HasSuffix(label, "…") || !strings.HasPrefix(group.Text, "21. A @\u200bhere") {
		t.Fatalf("unbounded name %q or wrong row %q", label, group.Text)
	}
}

func TestMattermostConnectPickerBudgets(t *testing.T) {
	f, w, r, _ := pickerFixture(t, 1)
	r.mu.Lock()
	defer r.mu.Unlock()
	screen := chatintegrations.ConnectScreen{Text: "Confirm this switch", Actions: []chatintegrations.ConnectAction{{Label: "Continue"}}}
	r.clearControls()
	w.renderConnect(t.Context(), r, screen, 8)
	if r.interaction != nil || len([]rune(f.messages()[1])) > 8 {
		t.Fatal("truncated confirmation still offered a switch")
	}
	screen.Rows = []chatintegrations.ConnectRow{{Text: strings.Repeat("<", postPropsMaxUserRunes/6+1)}}
	w.renderConnect(t.Context(), r, screen, 16383)
	if r.interaction != nil || !strings.Contains(f.currentCard().Text, "size limit") {
		t.Fatal("oversized encoded props were published")
	}
}

func TestMattermostConnectPickerList(t *testing.T) {
	f, w, r, store := pickerFixture(t, 3)
	slices.Reverse(store.sandboxes)
	now := time.Now()
	window := int64(100)
	ages := []time.Duration{5 * time.Hour, 8 * time.Hour, 48 * time.Hour}
	for i, name := range []string{"pasiphae", "ganymede", "himalia"} {
		sandbox := &store.sandboxes[i]
		sandbox.DisplayIdentity.Name = name
		sandbox.Title = ""
		sandbox.CreatedAt = now.Add(-ages[i])
	}
	store.sandboxes[0].Title = "Search filters"
	store.sandboxes[0].RepositoryPath = "team/web"
	store.rooms[0].Participants[0].Context = &execution.ClaudeContext{Model: "gpt-6.1-sol", Used: 23, Window: &window}
	store.sandboxes[1].RepositoryPath = "team/api"
	primary := store.rooms[1].Participants[0]
	primary.Context = &execution.ClaudeContext{Model: "gpt-6.1-sol", Used: 41, Window: &window}
	peer := conversation.Participant{Role: conversation.Peer, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "max"}, Context: &execution.ClaudeContext{Used: 17, Window: &window}}
	store.rooms[1].Participants = []conversation.Participant{peer, primary}
	store.remote = chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "other", ConversationID: store.rooms[1].ID, Generation: "existing"}
	store.sandboxes[2].RepositoryPath = ""
	store.sandbox, store.accepted = store.sandboxes[2], store.rooms[2]
	link := Link{Instance: w.server, ChannelID: r.id, ConversationID: store.accepted.ID}
	if err := store.InsertMattermostLinkAt(t.Context(), link, 0); err != nil {
		t.Fatal(err)
	}
	postRoomCommand(w, r, "refresh-list", "", "connect")
	groups := f.currentGroups()
	const want = `1. pasiphae · Search filters · 5 hours ago · team/web · Shared · GPT-6.1 Sol · High · ctx 23%
2. ganymede · 8 hours ago · team/api · Shared · GPT-6.1 Sol High ctx 41% + Opus 5.5 Max ctx 17% · in Telegram
3. himalia · 2 days ago · no repository · Shared · GPT-6.1 Sol · High · ctx — · connected here`
	if len(groups) != 1 || groups[0].Title != "Running sandboxes" || groups[0].Text != want || len(groups[0].Actions) != 2 ||
		groups[0].Actions[0].Name != "pasiphae" || groups[0].Actions[1].Name != "ganymede" {
		t.Fatalf("unexpected picker list: %+v", groups)
	}
	t.Logf("%s\n%s\n[%s] [%s]", groups[0].Title, groups[0].Text, groups[0].Actions[0].Name, groups[0].Actions[1].Name)
}

func TestMattermostConnectByName(t *testing.T) {
	const missing = "No sandbox with that name is available to connect."
	for _, tc := range []struct {
		name, text string
		linked     bool
		want       string
	}{
		{"unlinked", " Connect ROOM-02 ", false, "Connected to room-02."},
		{"switch", "connect room-02", true, "This chat will disconnect from room-01."},
		{"here", "/connect room-01", true, "This chat is already connected to room-01."},
		{"takeover", "connect room-02", false, "connected to another chat in Telegram"},
		{"unlinked missing", "connect redis", false, missing},
		{"unlinked slash", "/connect redis", false, missing},
		{"linked slash", "/connect redis", true, missing},
		{"ordinary input", "connect redis", true, ""},
		{"partial name", "connect room-0", true, ""},
		{"two words", "connect room-02 please", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, r, store := pickerFixture(t, 2)
			// The fixture lists sandboxes in reverse order.
			store.sandbox, store.accepted = store.sandboxes[0], store.rooms[1]
			store.previousSandbox, store.previous = store.sandboxes[1], store.rooms[0]
			if tc.name == "takeover" {
				store.remote = chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "bot", ChatID: "other", ConversationID: store.accepted.ID, Generation: "remote"}
			}
			w.service.deps.Conversations = mattermostSwitchSource{Conversations: f, rooms: store.mattermostConnections, wake: make(chan struct{})}
			p := post{ID: "named", ChannelID: r.id, UserID: w.boundUser(), Message: tc.text, CreateAt: 11}
			if tc.linked {
				if err := store.InsertMattermostLinkAt(t.Context(), Link{w.server, r.id, store.previous.ID}, 0); err != nil {
					t.Fatal(err)
				}
				store.input = &InputPosition{CreateAt: 10, PostID: "creation-boundary"}
				f.channelInput = p
				postRoomCommand(w, r, "menu", "", "connect")
			}
			before, menu := store.link, r.interaction
			w.readChannelInput(r, p, store)
			if tc.want == "" {
				if len(f.sent) != 1 || f.sent[0].Text != tc.text || menu == nil || menu != r.interaction || store.link != before {
					t.Fatalf("ordinary input changed controls or was not delivered: %+v", f.sent)
				}
				return
			}
			messages := f.messages()
			last := messages[len(messages)-1]
			if len(f.sent) != 0 || !slices.ContainsFunc(messages, func(text string) bool { return strings.Contains(text, tc.want) }) {
				t.Fatalf("sent=%+v posts=%q", f.sent, messages)
			}
			if tc.name == "unlinked" {
				if link, err := w.link(t.Context(), r); err != nil || link.ConversationID != store.accepted.ID {
					t.Fatalf("link=%+v err=%v", link, err)
				}
				return
			}
			if store.link != before {
				t.Fatal("changed link without confirmation")
			}
			switch tc.name {
			case "switch", "takeover":
				roomButton(t, w, r, "Continue")
				roomButton(t, w, r, "Cancel")
			case "unlinked missing", "unlinked slash", "linked slash":
				if !strings.HasPrefix(last, missing+"\n\nChoose a running sandbox") || strings.Contains(last, "redis") {
					t.Fatal(last)
				}
				roomButton(t, w, r, "room-02")
			}
		})
	}
}

func TestMattermostNamedConnectRetryKeepsPositionAndMenu(t *testing.T) {
	f, w, r, store := pickerFixture(t, 2)
	store.sandbox, store.accepted = store.sandboxes[0], store.rooms[1]
	link := Link{w.server, r.id, store.accepted.ID}
	if err := store.InsertMattermostLinkAt(t.Context(), link, 0); err != nil {
		t.Fatal(err)
	}
	store.input = &InputPosition{CreateAt: 10, PostID: "creation-boundary"}
	postRoomCommand(w, r, "menu", "", "connect")
	menu := r.interaction
	f.channelInput = post{ID: "retry", CreateAt: 11, ChannelID: r.id, UserID: w.boundUser(), Message: "connect redis"}
	target := commandTarget{f.channelInput, link, store.cursor.Generation}
	store.listErr = fmt.Errorf("picker unavailable")
	if err := w.catchUpChannelInput(t.Context(), r, store, target); err != store.listErr || store.input.PostID != "creation-boundary" || len(f.sent) != 0 || menu == nil || r.interaction != menu {
		t.Fatalf("failed read consumed input or controls: %v", err)
	}
	postRoomCommand(w, r, "explicit", "", "/connect redis")
	if !slices.Contains(f.messages(), chatintegrations.ConnectFailure(store.listErr)) {
		t.Fatal(f.messages())
	}
	store.listErr = nil
	if err := w.catchUpChannelInput(t.Context(), r, store, target); err != nil || len(f.sent) != 1 || f.sent[0].Text != "connect redis" || store.input.PostID != "retry" {
		t.Fatalf("retry: %v, sent=%+v", err, f.sent)
	}
}

func TestMattermostNamedConnectTopLevelOnly(t *testing.T) {
	for _, p := range []post{{Message: "connect london", RootID: "thread"}, {Message: "/connect london", RootID: "thread"}, {Message: "connect london", FileIDs: []string{"file"}}} {
		if commandWord(p) == "connect" {
			t.Fatalf("unexpected command: %+v", p)
		}
	}
}
