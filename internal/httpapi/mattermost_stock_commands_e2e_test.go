package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

const storedMattermostCloseQuestion = "Delete the sandbox together with the last tab?"

type stockRoomCommands struct {
	*mattermostStockRooms
	inputs           chan conversation.SendRequest
	cancels          chan conversation.OperationRequestInput
	selections       chan conversation.SelectionChangeRequest
	messenger        chan session.MessengerMode
	messengerRelease chan struct{}
}

func (f stockRoomCommands) SendMessage(_ context.Context, req conversation.SendRequest) (conversation.Message, error) {
	f.inputs <- req
	return conversation.Message{}, nil
}

func (f stockRoomCommands) RequestOperation(_ context.Context, req conversation.OperationRequestInput) (conversation.Operation, error) {
	f.cancels <- req
	return conversation.Operation{State: conversation.OperationCompleted}, nil
}

func (f stockRoomCommands) ChangeParticipantSelection(_ context.Context, req conversation.SelectionChangeRequest) (conversation.SelectionChangeResult, error) {
	f.selections <- req
	return conversation.SelectionChangeResult{Changed: true}, nil
}

func (f stockRoomCommands) ChangeMessenger(ctx context.Context, _, _ string, target, expected session.MessengerMode) (conversation.MessengerChangeResult, error) {
	f.messenger <- expected
	f.messenger <- target
	select {
	case <-f.messengerRelease:
		return conversation.MessengerChangeResult{Changed: true, Mode: target}, nil
	case <-ctx.Done():
		return conversation.MessengerChangeResult{}, ctx.Err()
	}
}

func (stockRoomCommands) RecentConfigurations(context.Context, string) ([]conversation.RecentConfiguration, error) {
	return nil, nil
}

type stockCommandSandboxes []session.Record

func (s stockCommandSandboxes) List(context.Context, string) ([]session.Record, error) {
	return s, nil
}

func seedStockPicker(t *testing.T, ctx context.Context, store *mongodb.Store) stockCommandSandboxes {
	t.Helper()
	var sandboxes stockCommandSandboxes
	now := time.Now()
	for i := 1; i <= 21; i++ {
		name := fmt.Sprintf("room-%02d", i)
		sandbox := session.Record{ID: "sandbox-" + name, OwnerID: auth.OwnerID, DisplayIdentity: &session.DisplayIdentity{Name: name},
			LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true,
			RepositoryPath: "team/project", ProfileID: environment.DefaultProfileID, CreatedAt: now}
		room := conversation.Conversation{ID: name, OwnerID: auth.OwnerID, SessionID: sandbox.ID,
			IdempotencyKey: name, Fingerprint: strings.Repeat("c", 64), Status: conversation.StatusActive, Revision: 1,
			CreatedAt: now, UpdatedAt: now, ActivityAt: now,
			Participants: []conversation.Participant{{Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}}}}
		if saved, err := store.InsertConversation(ctx, room); err != nil || !saved {
			t.Fatalf("seed %s: saved=%v err=%v", name, saved, err)
		}
		sandboxes = append(sandboxes, sandbox)
	}
	return sandboxes
}

func (s stockCommandSandboxes) Get(_ context.Context, owner, id string) (session.Record, error) {
	for _, sandbox := range s {
		if sandbox.ID == id && sandbox.OwnerID == owner {
			return sandbox, nil
		}
	}
	return session.Record{ID: id, OwnerID: owner, LaunchMode: session.LaunchHeadless, Status: session.StateReady, RuntimeReachable: true, RepositoryID: "123", Messenger: true, DisplayIdentity: &session.DisplayIdentity{Name: "himalia"}}, nil
}

type stockWizardProfiles struct {
	started chan struct{}
	release chan struct{}
}

func (f stockWizardProfiles) ListEnvironmentProfiles(ctx context.Context, _ string) ([]environment.Profile, error) {
	select {
	case f.started <- struct{}{}:
	default:
	}
	select {
	case <-f.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type stockCommandClose struct {
	operation terminal.CloseOperation
	answers   chan terminal.CloseAnswer
}

func (f stockCommandClose) PendingTabCloses(context.Context, terminal.CloseFilter) ([]terminal.CloseOperation, error) {
	return nil, nil
}

func (f stockCommandClose) LoadTabClose(context.Context, string) (terminal.CloseOperation, error) {
	return f.operation, nil
}

func (f stockCommandClose) CloseHeadlessAuthorized(ctx context.Context, owner, sandbox, key string, authorize func(context.Context) error) (terminal.CloseOperation, error) {
	if err := authorize(ctx); err != nil {
		return terminal.CloseOperation{}, err
	}
	return f.CloseHeadless(ctx, owner, sandbox, key)
}

func (f stockCommandClose) CloseHeadless(_ context.Context, owner, sandbox, key string) (terminal.CloseOperation, error) {
	if owner != f.operation.OwnerID || sandbox != f.operation.SessionID || key == "" {
		return terminal.CloseOperation{}, fmt.Errorf("unexpected close: owner=%q sandbox=%q key=%q", owner, sandbox, key)
	}
	return f.operation, nil
}

func (f stockCommandClose) AnswerClose(_ context.Context, owner, sandbox, operation, answer string) (terminal.CloseOperation, error) {
	if owner != f.operation.OwnerID || sandbox != f.operation.SessionID || operation != f.operation.ID {
		return terminal.CloseOperation{}, terminal.ErrConflict
	}
	f.answers <- terminal.CloseAnswer(answer)
	result := f.operation
	result.State = terminal.CloseDeleted
	return result, nil
}

type stockCommandPost struct {
	ID       string
	Message  string
	UserID   string `json:"user_id"`
	RootID   string `json:"root_id"`
	CreateAt int64  `json:"create_at"`
	Type     string
	Props    struct {
		Pending     string `json:"pandbox_pending_action"`
		Attachments []struct {
			Title   string
			Text    string
			Fields  []struct{ Title, Value string }
			Actions []stockCommandButton
		}
	}
}

type stockCommandButton struct {
	ID, Name, Style, Cookie string
	Disabled                bool
	Options                 []struct{ Text, Value string }
	Integration             struct{ Context json.RawMessage }
}

func (p stockCommandPost) button(name string) (stockCommandButton, bool) {
	for _, group := range p.Props.Attachments {
		for _, button := range group.Actions {
			if button.Name == name {
				return button, true
			}
		}
	}
	return stockCommandButton{}, false
}

// Stock Mattermost omits callback context from the owner's REST view. Capture
// the sent callback payload on its way to stock; verify visible buttons using
// stock's response, then invoke exactly the callback the adapter published.
type stockCommandCallbacks struct {
	mu               sync.Mutex
	posts            map[string]stockCommandPost
	ccSessionPatches atomic.Int32
}

func stockCallbackProxy(t *testing.T, address string) (*httptest.Server, *stockCommandCallbacks) {
	t.Helper()
	target, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	callbacks := &stockCommandCallbacks{posts: make(map[string]stockCommandPost)}
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		path, patch := strings.CutSuffix(req.URL.Path, "/patch")
		postID, postPatch := strings.CutPrefix(path, "/api/v4/posts/")
		channelPatch := strings.HasPrefix(path, "/api/v4/channels/")
		if req.Method == http.MethodPut && patch && (postPatch || channelPatch) {
			body, err := io.ReadAll(req.Body)
			req.Body.Close()
			if err != nil {
				http.Error(w, "invalid stock patch fixture", http.StatusBadRequest)
				return
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			if postPatch {
				var post stockCommandPost
				if json.Unmarshal(body, &post) != nil {
					http.Error(w, "invalid stock post fixture", http.StatusBadRequest)
					return
				}
				callbacks.mu.Lock()
				callbacks.posts[postID] = post
				callbacks.mu.Unlock()
			} else {
				var fields map[string]json.RawMessage
				if json.Unmarshal(body, &fields) != nil {
					http.Error(w, "invalid stock channel patch fixture", http.StatusBadRequest)
					return
				}
				if _, sent := fields["cc_session"]; sent {
					callbacks.ccSessionPatches.Add(1)
				}
			}
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(server.Close)
	return server, callbacks
}

func (c *stockCommandCallbacks) post(id string) stockCommandPost {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.posts[id]
}

func stockCommandRequest[T any](t *testing.T, ctx context.Context, requests <-chan T) T {
	t.Helper()
	select {
	case result := <-requests:
		return result
	case <-ctx.Done():
		t.Fatal("stock Mattermost command did not reach Pandbox")
		var zero T
		return zero
	}
}

// Owner commands enter the real Mattermost socket via stock REST posts. The
// backing conversation and close fixtures record the exact V1 mutation inputs.
func proveStockMattermostCommands(t *testing.T, stock stockMattermost, store *mongodb.Store, adapter *mattermost.Service,
	commands stockRoomCommands, closer stockCommandClose, owner, bot stockMattermostAccount, link mattermost.Link, unlinked string, callbacks *stockCommandCallbacks,
	profiles stockWizardProfiles) {
	t.Helper()
	stock.t = t
	send := func(channel, text, root string, account stockMattermostAccount, props map[string]any, fileIDs ...string) stockCommandPost {
		t.Helper()
		var sent stockCommandPost
		stock.request(http.MethodPost, "/posts", account.token, map[string]any{
			"channel_id": channel, "message": text, "root_id": root, "props": props, "file_ids": fileIDs,
		}, &sent, 201)
		return sent
	}
	posts := func(channel string) map[string]stockCommandPost {
		t.Helper()
		var response struct{ Posts map[string]stockCommandPost }
		stock.request(http.MethodGet, "/channels/"+channel+"/posts", owner.token, nil, &response, 200)
		return response.Posts
	}
	find := func(channel, prefix, buttonName string) stockCommandPost {
		t.Helper()
		for stock.ctx.Err() == nil {
			for _, item := range posts(channel) {
				if item.UserID != bot.id || !strings.HasPrefix(item.Message, prefix) {
					continue
				}
				if buttonName == "" {
					return item
				}
				for _, group := range item.Props.Attachments {
					for _, button := range group.Actions {
						if button.Name == buttonName && !button.Disabled {
							return item
						}
					}
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("stock channel missing %q with button %q", prefix, buttonName)
		return stockCommandPost{}
	}
	click := func(channel string, parent stockCommandPost, name string) {
		t.Helper()
		for _, group := range callbacks.post(parent.ID).Props.Attachments {
			for _, item := range group.Actions {
				if item.Name != name {
					continue
				}
				wire, err := json.Marshal(map[string]any{"user_id": owner.id, "channel_id": channel, "post_id": parent.ID, "context": item.Integration.Context})
				var req mattermost.ActionRequest
				if err != nil || json.Unmarshal(wire, &req) != nil || len(item.Integration.Context) == 0 {
					t.Fatal("could not decode the callback context from the stock post")
				}
				for stock.ctx.Err() == nil {
					got, err := adapter.Action(req)
					if err != nil || !strings.Contains(got.EphemeralText, "processing") {
						if err != nil || got.EphemeralText != "" {
							t.Fatalf("signed callback %q returned %+v, %v", name, got, err)
						}
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
		t.Fatalf("could not click stock button %q", name)
	}
	clickStock := func(parent stockCommandPost, button stockCommandButton, status int) {
		t.Helper()
		if button.ID == "" {
			t.Fatalf("stock did not expose an action ID for %q", button.Name)
		}
		stock.request(http.MethodPost, "/posts/"+parent.ID+"/actions/"+url.PathEscape(button.ID), owner.token,
			map[string]string{"cookie": button.Cookie}, nil, status)
	}
	buttonOn := func(parent stockCommandPost, name string) stockCommandButton {
		t.Helper()
		button, ok := parent.button(name)
		if !ok || button.Disabled || len(button.Options) != 1 || button.Options[0].Text != "ActionExecutingMessage" || button.Options[0].Value != "Loading…" {
			t.Fatalf("stock did not return the active button %q with its spinner: %+v", name, button)
		}
		return button
	}

	send(unlinked, "an ordinary post before #new", "", owner, nil)
	send(link.ChannelID, "status please", "", owner, nil)
	if req := stockCommandRequest(t, stock.ctx, commands.inputs); req.Text != "status please" || req.To != conversation.Primary || req.ConversationID != link.ConversationID {
		t.Fatalf("ordinary post = %+v", req)
	}
	fileID := stockCommandUpload(t, stock, owner, link.ChannelID)
	send(link.ChannelID, " /sTaTuS ", "", owner, nil, fileID)
	waitStockStatusAttachments(t, stock.ctx, bot.id, func() map[string]stockCommandPost { return posts(link.ChannelID) })
	send(link.ChannelID, " /FaSt ", "", owner, nil)
	find(link.ChannelID, "`fast` is not available", "")
	send(link.ChannelID, " /NeW ", "", owner, nil)
	find(link.ChannelID, "A pair is running", "")
	if recorded := posts(unlinked); len(recorded) == 0 {
		t.Fatal("ordinary post was not recorded by Mattermost")
	} else {
		for _, item := range recorded {
			if item.UserID == bot.id && item.Type == "" {
				t.Fatalf("unlinked room received an unsolicited post: %+v", item)
			}
		}
	}
	send(unlinked, "connect", "", owner, nil)
	const pickerTitle = "Choose a running sandbox"
	checkPicker := func(item stockCommandPost, start, buttons int) {
		t.Helper()
		groups := item.Props.Attachments
		if len(groups) != 1 || groups[0].Title != "Running sandboxes" {
			t.Fatalf("expected a single stock picker list, got %d attachments", len(groups))
		}
		lines, actions := strings.Split(groups[0].Text, "\n"), groups[0].Actions
		if len(lines) != 10 || len(actions) != buttons || len(actions) > 12 {
			t.Fatalf("stock picker has %d lines and %d actions", len(lines), len(actions))
		}
		for i, line := range lines {
			name := fmt.Sprintf("room-%02d", start+i)
			if !strings.HasPrefix(line, fmt.Sprintf("%d. %s · ", start+i, name)) || !strings.HasSuffix(line, " · ctx —") || actions[i].Name != name {
				t.Fatalf("unexpected stock picker entry for %s: %q, action %q", name, line, actions[i].Name)
			}
		}
	}
	first := find(unlinked, pickerTitle, "room-10")
	checkPicker(first, 1, 11)
	nextPage, _ := first.button("Next")
	clickStock(first, nextPage, http.StatusOK)
	middle := find(unlinked, pickerTitle, "room-20")
	checkPicker(middle, 11, 12)
	previous, ok := middle.button("Previous")
	if _, forward := middle.button("Next"); !ok || !forward || first.ID != middle.ID {
		t.Fatal("stock picker lost its navigation or changed posts")
	}
	clickStock(middle, previous, http.StatusOK)
	checkPicker(find(unlinked, pickerTitle, "room-10"), 1, 11)

	send(unlinked, " /NeW ", "", owner, nil)
	wizard := find(unlinked, "Pandbox", "Next")
	pair := buttonOn(wizard, "Pair")
	clickStock(wizard, pair, http.StatusOK)
	var next stockCommandButton
	for stock.ctx.Err() == nil {
		var after stockCommandPost
		stock.request(http.MethodGet, "/posts/"+wizard.ID, owner.token, nil, &after, http.StatusOK)
		if selected, ok := after.button("Pair"); ok && selected.Style == "primary" && !selected.Disabled && after.Props.Pending == "" && selected.ID != pair.ID {
			next = buttonOn(after, "Next")
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if next.ID == "" {
		t.Fatal("fast wizard result was not published after the inline update")
	}
	clickStock(wizard, pair, http.StatusNotFound)
	clickStock(wizard, next, http.StatusOK)
	stockCommandRequest(t, stock.ctx, profiles.started)
	var pending stockCommandPost
	stock.request(http.MethodGet, "/posts/"+wizard.ID, owner.token, nil, &pending, http.StatusOK)
	selected, ok := pending.button("Next")
	if !ok || !selected.Disabled || selected.Style != "primary" || pending.Props.Pending == "" {
		t.Fatalf("slow wizard step did not show the pending selection: %+v", pending)
	}
	loading := false
	for _, group := range pending.Props.Attachments {
		loading = loading || strings.Contains(group.Text, "Loading…")
		for _, button := range group.Actions {
			if !button.Disabled {
				t.Fatalf("button %q remained enabled during the slow wizard step", button.Name)
			}
		}
	}
	if !loading {
		t.Fatal("stock did not persist the Loading text")
	}
	clickStock(wizard, next, http.StatusOK)
	close(profiles.release)
	final := find(unlinked, "Pandbox", "Refresh")
	if final.ID != wizard.ID || final.Props.Pending != "" || len(profiles.started) != 0 {
		t.Fatalf("slow wizard did not settle once on the same post: %+v", final)
	}
	clickStock(wizard, next, http.StatusNotFound)
	t.Log("PANDBOX_MATTERMOST_WIZARD_STOCK_PASS fast=true slow=true duplicate=true stale=true")

	generation, err := store.MattermostLinkGeneration(stock.ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	root := send(link.ChannelID, "Peer thread", "", bot, map[string]any{
		"pandbox_thread_role": "peer", "pandbox_thread_generation": generation, "pandbox_thread_conversation": link.ConversationID,
	})
	source := send(link.ChannelID, " /CaNcEl ", root.ID, owner, nil)
	if req := stockCommandRequest(t, stock.ctx, commands.cancels); req.Kind != conversation.OperationCancel ||
		req.Role != conversation.Peer || req.ExpectedTurnID != "peer-turn" || !strings.HasSuffix(req.IdempotencyKey, ":cancel:"+source.ID) {
		t.Fatalf("cancel = %+v", req)
	}
	send(link.ChannelID, " /MoDeL ", root.ID, owner, nil)
	model := find(link.ChannelID, "Model for the peer · Codex · GPT-6.1 Sol · Low", "✓ Codex · GPT-6.1 Sol")
	find(link.ChannelID, "Model for the peer", "✓ Low")
	if model.RootID != root.ID {
		t.Fatalf("model form belongs to thread %q, want %q", model.RootID, root.ID)
	}
	click(link.ChannelID, model, "Confirm")
	if req := stockCommandRequest(t, stock.ctx, commands.selections); req.Role != conversation.Peer || req.Expected.Model != "gpt-6.1-sol" {
		t.Fatalf("model = %+v", req)
	}

	find(link.ChannelID, "Saved Codex · GPT-6.1 Sol · Low for the peer. It takes effect with the participant's next message.", "")
	send(link.ChannelID, " /MeSsEnGeR ", "", owner, nil)
	messenger := find(link.ChannelID, "Messenger is set", "Switch to this project")
	clickStock(messenger, buttonOn(messenger, "Switch to this project"), http.StatusOK)
	if expected, target := stockCommandRequest(t, stock.ctx, commands.messenger), stockCommandRequest(t, stock.ctx, commands.messenger); expected != session.MessengerAll || target != session.MessengerProject {
		t.Fatalf("messenger = %q → %q", expected, target)
	}
	var savingMessenger stockCommandPost
	stock.request(http.MethodGet, "/posts/"+messenger.ID, owner.token, nil, &savingMessenger, http.StatusOK)
	wantSaving := "Saving Messenger settings… If this message stays here, send `messenger` to check the current position."
	selectedMessenger, ok := savingMessenger.button("Switch to this project")
	if savingMessenger.Message != wantSaving || savingMessenger.Props.Pending == "" ||
		!ok || !selectedMessenger.Disabled || selectedMessenger.Style != "primary" {
		t.Fatalf("stock Messenger pending state = %+v", savingMessenger)
	}
	for _, group := range savingMessenger.Props.Attachments {
		if strings.Contains(group.Text, "Loading…") {
			t.Fatalf("stock Messenger included generic loading copy: %q", group.Text)
		}
	}
	close(commands.messengerRelease)
	savedMessenger := find(link.ChannelID, "Messenger is now set to **this project**.", "")
	if savedMessenger.ID != messenger.ID || savedMessenger.Props.Pending != "" {
		t.Fatalf("stock Messenger did not finish on the same post: %+v", savedMessenger)
	}
	send(link.ChannelID, " /ClOsE ", "", owner, nil)
	close := find(link.ChannelID, storedMattermostCloseQuestion, "Delete and remember")
	if !strings.Contains(close.Message, "Changed files: 1; local commits: 0; stashes: 0; active executions: 0.") {
		t.Fatalf("close inspection = %q", close.Message)
	}
	click(link.ChannelID, close, "Delete and remember")
	if answer := stockCommandRequest(t, stock.ctx, closer.answers); answer != terminal.AnswerDeleteAndRemember {
		t.Fatalf("close answer = %q", answer)
	}
	find(link.ChannelID, "Sandbox closed. The pair ended.", "")
	for _, item := range posts(link.ChannelID) {
		if item.UserID == bot.id && (item.Message == "Pandbox" || strings.Contains(item.Message, "Cancel requested")) {
			t.Fatalf("unexpected room control or cancel acknowledgement: %+v", item)
		}
	}
	if len(commands.inputs) != 0 {
		t.Fatalf("a text command went to the agent: %+v", <-commands.inputs)
	}
	t.Log("PANDBOX_MATTERMOST_COMMANDS_STOCK_PASS text_commands=7 peer_cancel=true no_room_controls=true ordinary_input=true attached_status=true separate_role_cards=true messenger_saving=true")
}

func waitStockStatusAttachments(t *testing.T, ctx context.Context, botID string, posts func() map[string]stockCommandPost) {
	t.Helper()
	for ctx.Err() == nil {
		for _, item := range posts() {
			cards := item.Props.Attachments
			if item.UserID != botID || len(cards) != 2 || cards[0].Title != "Primary · Claude" || cards[1].Title != "Peer · Codex" {
				continue
			}
			fields := map[string]string{}
			for _, field := range cards[0].Fields {
				fields[field.Title] = field.Value
			}
			if fields["Thread"] != "native-stock-thread-primary-full-id" || fields["Model"] != "Opus 5.5" ||
				fields["Connection to the agent"] != "no process" || fields["Connection to Pandbox"] != "connected" {
				t.Fatalf("stock status fields: %+v", fields)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("stock channel missing Status attachments")
}

func stockCommandUpload(t *testing.T, stock stockMattermost, owner stockMattermostAccount, channel string) string {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("channel_id", channel); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("files", "status.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, "Attachment accompanying a command"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(stock.ctx, http.MethodPost, stock.server+"/api/v4/files", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+owner.token)
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := stock.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result struct {
		FileInfos []struct{ ID string } `json:"file_infos"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); resp.StatusCode != http.StatusCreated || err != nil ||
		len(result.FileInfos) != 1 || result.FileInfos[0].ID == "" {
		t.Fatalf("stock file upload failed: HTTP %d (%v)", resp.StatusCode, err)
	}
	return result.FileInfos[0].ID
}

func seedStockCommandRoom(ctx context.Context, store *mongodb.Store, rooms *mattermostStockRooms, link mattermost.Link, boundary stockCommandPost) error {
	started := time.Now().Add(-time.Minute)
	rooms.rooms[link.ConversationID] = conversation.Conversation{
		ID: link.ConversationID, SessionID: "command-sandbox", OwnerID: auth.OwnerID, Status: conversation.StatusActive, CreatedAt: started,
		Participants: []conversation.Participant{
			{Role: conversation.Primary, ConversationID: "native-stock-thread-primary-full-id", ConversationStarted: true, Spec: conversation.AgentSpec{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}},
			{Role: conversation.Peer, TurnID: "peer-turn", TurnStartedAt: &started, State: conversation.AgentWorking,
				Spec: conversation.AgentSpec{Kind: "codex", Model: "gpt-6.1-sol", Effort: "low"}},
		},
	}
	room := rooms.rooms[link.ConversationID]
	room.IdempotencyKey, room.Fingerprint, room.Revision = room.ID, strings.Repeat("c", 64), 1
	room.ActivityAt, room.UpdatedAt = started, started
	if saved, err := store.InsertConversation(ctx, room); err != nil || !saved {
		return fmt.Errorf("seed command room: saved=%v err=%v", saved, err)
	}
	if err := store.InsertMattermostLinkAt(ctx, link, 0); err != nil {
		return err
	}
	generation, err := store.MattermostLinkGeneration(ctx, link)
	if err != nil {
		return err
	}
	if saved, err := store.AdvanceMattermostInputPosition(ctx, link, generation, nil, mattermost.InputPosition{
		CreateAt: boundary.CreateAt, PostID: boundary.ID, After: boundary.ID,
	}); err != nil || !saved {
		return fmt.Errorf("could not seed input position: saved=%v, error=%v", saved, err)
	}
	return nil
}
