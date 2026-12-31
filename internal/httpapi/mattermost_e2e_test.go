//go:build e2e

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
	"github.com/koltsovdev/pandbox/internal/terminal"
)

func runMattermostSandboxE2E(t *testing.T, parent context.Context, cfg HandlerConfig, deps mattermost.Dependencies,
	store *mongodb.Store, sessions *session.Service, runtime appRuntime.SandboxRuntime, profile environment.Profile) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 75*time.Second)
	defer cancel()
	conversations, ok := deps.Conversations.(*conversation.Service)
	if !ok {
		t.Fatal("Mattermost sandbox fixture needs the production conversation service")
	}
	defer conversations.SetChatFileExports(nil, nil)
	closer, ok := deps.Closer.(*terminal.Service)
	if !ok {
		t.Fatal("Mattermost sandbox fixture needs the production close service")
	}
	published := make(chan stockCommandPost, 32)
	var controlPost atomic.Pointer[stockCommandPost]
	incoming := make(chan map[string]any, 1)
	refused := make(chan string, 1)
	threadRefused := make(chan struct{}, 1)
	statusPosts := make(chan map[string]any, 2)
	replayPosts := make(chan string, 8)
	allowOutageACK := make(chan struct{})
	var headerWrites atomic.Int64
	const channelID = "mattermost-channel"
	const postID = "control-post"
	const mmOwner = "mattermost-owner"
	const botID = "mattermost-bot"
	const fileID = "mattermost-fixture-file"
	const ownerPostID = "mattermost-owner-file-post"
	const exportFileID = "mattermost-exported-file"
	const exportPostID = "mattermost-export-post"
	var exportedPost, questionPost atomic.Bool
	const fileContents = "Mattermost attachment round trip\n"
	name := fmt.Sprintf("%x-notes.txt", sha256.Sum256([]byte(fileID)))
	attachmentPath := session.AttachmentPath(name)
	var sourcePosts sync.Map
	ownerPost := map[string]any{"id": ownerPostID, "channel_id": channelID, "user_id": mmOwner, "file_ids": []string{fileID}}
	stockFixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v4/websocket":
			socket, err := websocket.Accept(w, r, nil)
			if err == nil {
				defer socket.CloseNow()
				// The adapter authenticates in the WebSocket upgrade, so it
				// has no application frame to send before reading events.
				socketCtx := socket.CloseRead(ctx)
				for {
					select {
					case <-socketCtx.Done():
						return
					case event := <-incoming:
						if wsjson.Write(socketCtx, socket, event) != nil {
							return
						}
					}
				}
			}
		case "/api/v4/users/" + botID + "/channels":
			writeJSON(w, 200, []map[string]string{{"id": channelID, "type": "P"}})
		case "/api/v4/channels/" + channelID + "/posts":
			anchorTime := func(key string, fallback int64) int64 {
				if p, ok := sourcePosts.Load(r.URL.Query().Get(key)); ok {
					if created, ok := p.(map[string]any)["create_at"].(int64); ok {
						return created
					}
				}
				return fallback
			}
			after, before := anchorTime("after", 0), anchorTime("before", math.MaxInt64)
			posts := make(map[string]map[string]any)
			order := []string{}
			sourcePosts.Range(func(key, value any) bool {
				p := value.(map[string]any)
				if created, _ := p["create_at"].(int64); created > after && created < before {
					id := key.(string)
					posts[id], order = p, append(order, id)
				}
				return true
			})
			sort.Slice(order, func(i, j int) bool {
				return posts[order[i]]["create_at"].(int64) > posts[order[j]]["create_at"].(int64)
			})
			if limit, _ := strconv.Atoi(r.URL.Query().Get("per_page")); limit > 0 && len(order) > limit {
				order = order[:limit]
			}
			writeJSON(w, 200, map[string]any{"posts": posts, "order": order})
		case "/api/v4/channels/" + channelID:
			writeJSON(w, 200, map[string]string{"id": channelID, "type": "P"})
		case "/api/v4/channels/" + channelID + "/patch":
			var patch map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				t.Errorf("decode channel patch: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, header := patch["header"]; header {
				headerWrites.Add(1)
			}
			writeJSON(w, 200, map[string]string{"id": channelID, "type": "P"})
		case "/api/v4/users/" + botID + "/typing":
			var request map[string]string
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || r.Method != http.MethodPost ||
				len(request) != 1 || request["channel_id"] != channelID {
				t.Errorf("invalid channel typing request: %s %+v (%v)", r.Method, request, err)
			}
			w.WriteHeader(http.StatusOK)
		case "/api/v4/channels/" + channelID + "/members/" + botID, "/api/v4/channels/" + channelID + "/members/" + mmOwner:
			writeJSON(w, 200, map[string]string{})
		case "/api/v4/config/client":
			writeJSON(w, 200, map[string]string{"MaxPostSize": "262144"})
		case "/api/v4/posts":
			var sent struct {
				Message   string         `json:"message"`
				ChannelID string         `json:"channel_id"`
				FileIDs   []string       `json:"file_ids"`
				Props     map[string]any `json:"props"`
			}
			if json.NewDecoder(r.Body).Decode(&sent) == nil {
				switch {
				case len(sent.FileIDs) > 0:
					if sent.ChannelID != channelID || !slices.Equal(sent.FileIDs, []string{exportFileID}) {
						t.Errorf("outbound attachment post = %+v", sent)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					exportedPost.Store(true)
					writeJSON(w, 201, map[string]any{"id": exportPostID, "channel_id": channelID, "file_ids": sent.FileIDs, "props": sent.Props})
					return
				case strings.Contains(sent.Message, mattermostReplayPrefix):
					losesACK := strings.HasSuffix(sent.Message, mattermostReplayPrefix+"during outage")
					if losesACK {
						sourcePosts.Store("outage-post", map[string]any{"id": "outage-post", "channel_id": channelID,
							"user_id": botID, "message": sent.Message, "props": sent.Props, "create_at": time.Now().UnixMilli()})
					}
					select {
					case replayPosts <- sent.Message:
					case <-ctx.Done():
					}
					if losesACK {
						select {
						case <-allowOutageACK:
							w.WriteHeader(http.StatusCreated)
							// Mattermost committed the post, but the client cannot decode its acknowledgment.
							_, _ = io.WriteString(w, "{")
						case <-r.Context().Done():
						}
						return
					}
				case sent.Message == "" && sent.Props["attachments"] != nil:
					cards, _ := sent.Props["attachments"].([]any)
					if len(cards) == 1 {
						if card, ok := cards[0].(map[string]any); ok && card["title"] == "Codex Session Info" {
							select {
							case statusPosts <- card:
							case <-ctx.Done():
							}
						}
					}
				case strings.Contains(sent.Message, "**Question #") && strings.Contains(sent.Message, e2eQuestion):
					questionPost.Store(true)
				case strings.HasPrefix(sent.Message, "Only top-level messages reach the agent"):
					select {
					case threadRefused <- struct{}{}:
					case <-ctx.Done():
					}
				case strings.HasPrefix(sent.Message, "Pandbox could not"), strings.Contains(sent.Message, "Your post was not sent to the agent."):
					select {
					case refused <- sent.Message:
					default:
					}
				}
			}
			// This fixture accepts author overrides and returns the saved props.
			writeJSON(w, 201, map[string]any{"id": postID, "props": sent.Props})
		case "/api/v4/files":
			input, header, err := r.FormFile("files")
			if err != nil {
				t.Errorf("read outbound multipart attachment: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer input.Close()
			bytes, err := io.ReadAll(io.LimitReader(input, int64(len(fileContents)+1)))
			if err != nil || string(bytes) != fileContents || header.Filename != name || r.FormValue("channel_id") != channelID {
				t.Errorf("outbound attachment = %q %q, %v", header.Filename, bytes, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeJSON(w, 201, map[string]any{"file_infos": []map[string]string{{"id": exportFileID, "channel_id": channelID}}})
		case "/api/v4/files/" + exportFileID + "/info":
			if !exportedPost.Load() {
				t.Error("read-back occurred before the attachment post")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeJSON(w, 200, map[string]string{"id": exportFileID, "channel_id": channelID, "post_id": exportPostID})
		case "/api/v4/files/" + fileID + "/info":
			writeJSON(w, 200, map[string]any{"id": fileID, "post_id": ownerPostID, "channel_id": channelID,
				"name": "notes.txt", "size": len(fileContents)})
		case "/api/v4/files/" + fileID:
			_, _ = io.WriteString(w, fileContents)
		case "/api/v4/posts/" + postID:
			if post := controlPost.Load(); post != nil {
				writeJSON(w, 200, post)
				return
			}
			http.NotFound(w, r)
		case "/api/v4/posts/" + postID + "/patch":
			var post stockCommandPost
			if err := json.NewDecoder(r.Body).Decode(&post); err != nil {
				t.Errorf("invalid post patch: %v", err)
				w.WriteHeader(400)
				return
			}
			controlPost.Store(&post)
			writeJSON(w, 200, post)
			select {
			case published <- post:
			case <-ctx.Done():
			}
		default:
			if id, ok := strings.CutPrefix(r.URL.Path, "/api/v4/posts/"); ok && r.Method == http.MethodGet {
				if source, ok := sourcePosts.Load(id); ok {
					writeJSON(w, 200, source)
					return
				}
			}
			http.NotFound(w, r)
		}
	}))
	defer stockFixture.Close()
	config := credentials.MattermostConfig{ServerURL: stockFixture.URL, PublicURL: "http://v1.example",
		BotID: botID, BotUsername: "pandbox", BoundUserID: mmOwner, BotToken: "fixture-token"}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Credentials.Put(ctx, auth.OwnerID, credentials.MattermostKind, credentials.MattermostName, encoded); err != nil {
		t.Fatal(err)
	}
	deps.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	deps.Attachments = sessions
	deps.Sandboxes = sessions
	liveState, ok := deps.Conversations.(delivery.LiveStateSource)
	if !ok {
		t.Fatal("Mattermost sandbox fixture needs a live conversation source")
	}
	deps.Exports = conversations
	startIntegration := func() (http.Handler, func()) {
		adapter := deps
		adapter.Conversations = mattermostReplayEvents{Conversations: deps.Conversations, liveState: liveState, attachmentPath: attachmentPath}
		s := mattermost.New(adapter)
		conversations.SetChatFileExports(sessions, s.ResolveChatFileTarget)
		cfg.Mattermost = s
		handler, err := NewHandler(cfg)
		if err != nil {
			t.Fatal(err)
		}
		workerCtx, stop := context.WithCancel(ctx)
		finished := make(chan struct{})
		go func() { defer close(finished); s.Run(workerCtx, auth.OwnerID) }()
		return handler, func() { stop(); <-finished }
	}
	handler, stopIntegration := startIntegration()
	defer func() { stopIntegration() }()
	for _, filename := range []string{"claude.png", "codex.png"} {
		request := httptest.NewRequest(http.MethodGet, "/agent-icons/"+filename, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("anonymous agent icon %s returned %d (%s)", filename, response.Code, response.Header().Get("Content-Type"))
		}
	}
	// A close can stay stopping while the agent's execution shuts down.
	// Run the same recovery as production so it reaches the confirmation.
	recoveryFinished := make(chan struct{})
	go func() { defer close(recoveryFinished); closer.RunCloseRecovery(ctx) }()
	defer func() {
		cancel()
		<-recoveryFinished
	}()

	var lastPostAt int64
	sendPost := func(post map[string]any) {
		t.Helper()
		post = maps.Clone(post)
		lastPostAt = max(time.Now().UnixMilli(), lastPostAt+1)
		post["create_at"] = lastPostAt
		sourcePosts.Store(post["id"], post)
		postJSON, err := json.Marshal(post)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case incoming <- map[string]any{"event": "posted", "data": map[string]string{"post": string(postJSON)}, "broadcast": map[string]string{"channel_id": channelID}}:
		case <-ctx.Done():
			t.Fatal("Mattermost did not receive the fixture post")
		}
	}

	next := func(label, textPrefix string) json.RawMessage {
		t.Helper()
		for {
			select {
			case post := <-published:
				for _, attachment := range post.Props.Attachments {
					for _, action := range attachment.Actions {
						if action.Name == label {
							if !strings.HasPrefix(post.Message, textPrefix) {
								t.Fatalf("Mattermost %q post = %q, want prefix %q", label, post.Message, textPrefix)
							}
							return action.Integration.Context
						}
					}
				}
			case <-ctx.Done():
				t.Fatalf("Mattermost did not offer %q", label)
			}
		}
	}
	press := func(user, post string, proof json.RawMessage) *httptest.ResponseRecorder {
		t.Helper()
		return chatRequest(t, handler, "POST", mattermostRoute+"/action", "", "", "", map[string]any{
			"channel_id": channelID, "user_id": user, "post_id": post, "context": proof,
		})
	}
	sendPost(map[string]any{"id": "owner-new", "channel_id": channelID, "user_id": mmOwner, "message": "new"})
	proof := next("Next", "")
	if response := press("wrong-user", postID, proof); response.Code != 403 {
		t.Fatal("wrong Mattermost identity can operate V1")
	}
	response := press(mmOwner, "wrong-post", proof)
	if response.Code != 200 || !strings.Contains(response.Body.String(), "expired") {
		t.Fatal("signed context was accepted on a different post")
	}
	click := func(proof json.RawMessage, pendingLabel string) {
		t.Helper()
		// A fixture can observe a REST patch before the worker sees its
		// acknowledgement. Allow that in-flight render to complete.
		for {
			response := press(mmOwner, postID, proof)
			var action struct {
				EphemeralText string            `json:"ephemeral_text"`
				Update        *stockCommandPost `json:"update"`
			}
			if response.Code != http.StatusOK || json.NewDecoder(response.Body).Decode(&action) != nil {
				t.Fatalf("invalid Mattermost callback response (status %d)", response.Code)
			}
			if !strings.Contains(action.EphemeralText, "processing") {
				if action.EphemeralText != "" || (action.Update != nil) != (pendingLabel != "") {
					t.Fatalf("unexpected Mattermost callback for %q: notice %q, update %t", pendingLabel, action.EphemeralText, action.Update != nil)
				}
				if update := action.Update; update != nil {
					var signed struct{ Action string }
					if json.Unmarshal(proof, &signed) != nil || signed.Action == "" || update.Props.Pending != signed.Action || update.Message != "Pandbox" {
						t.Fatal("Mattermost callback returned the wrong pending version")
					}
					selected := 0
					for _, attachment := range update.Props.Attachments {
						for _, button := range attachment.Actions {
							if !button.Disabled {
								t.Fatalf("pending Mattermost button %q remained enabled", button.Name)
							}
							if button.ID == signed.Action && button.Name == pendingLabel && button.Style == "primary" && strings.Contains(attachment.Text, "Loading…") {
								selected++
							}
						}
					}
					if selected != 1 {
						t.Fatalf("pending card selected %d instances of %q", selected, pendingLabel)
					}
					// Mattermost applies the update after reading the callback.
					controlPost.Store(update)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("Mattermost control was busy")
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	click(proof, "Next")
	for _, label := range []string{profile.Name, "No repository", "Codex · GPT-6.1 Sol", "Low"} {
		click(next(label, ""), label)
	}
	scope := fmt.Sprintf("%x", sha256.Sum256([]byte(stockFixture.URL)))
	var links []mattermost.Link
	for {
		links, err = store.MattermostLinks(ctx, scope)
		if err == nil && len(links) == 1 && links[0].ChannelID == channelID {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("expected one active channel link: %+v %v", links, err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	roomID := links[0].ConversationID
	if checkpoint, err := store.MattermostCheckpoint(ctx, links[0]); err != nil || !checkpoint.Seeded {
		t.Fatalf("new link has no initial checkpoint: %+v, %v", checkpoint, err)
	}
	snapshot, err := deps.Conversations.Get(ctx, auth.OwnerID, roomID)
	if err != nil || snapshot.ID != roomID || snapshot.Paired() {
		t.Fatalf("Mattermost room not created: %+v %v", snapshot, err)
	}
	for {
		record, err := sessions.Get(ctx, auth.OwnerID, snapshot.SessionID)
		if err == nil && record.Status == session.StateReady && record.ContainerID != "" {
			current, err := deps.Conversations.Get(ctx, auth.OwnerID, roomID)
			if err == nil && current.PublicStatus() == string(conversation.StatusActive) {
				if sandbox, err := runtime.Inspect(ctx, record.ContainerID); err != nil || !sandbox.Running {
					t.Fatalf("linked room did not create a Docker sandbox: %+v %v", sandbox, err)
				}
				snapshot = current
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("linked sandbox did not become ready: %+v %v", record, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	sendPost(map[string]any{"id": "owner-status", "channel_id": channelID, "user_id": mmOwner, "message": " /sTaTuS "})
	select {
	case status := <-statusPosts:
		fields := make(map[string]any)
		if entries, ok := status["fields"].([]any); ok {
			for _, raw := range entries {
				if entry, ok := raw.(map[string]any); ok {
					if title, ok := entry["title"].(string); ok {
						fields[title] = entry["value"]
					}
				}
			}
		}
		if fields["Connection to Pandbox"] != "connected" || fields["Project"] != "`/workspace/repo`" || fields["Model"] == nil {
			t.Fatalf("unexpected session status: %+v", status)
		}
	case rejection := <-refused:
		t.Fatalf("Mattermost status was refused: %s", rejection)
	case <-ctx.Done():
		t.Fatal("Mattermost did not publish a status")
	}

	sendPost(map[string]any{"id": "thread-status", "channel_id": channelID, "user_id": mmOwner, "root_id": "thread-root", "message": "status"})
	select {
	case <-threadRefused:
	case <-ctx.Done():
		t.Fatal("Mattermost did not refuse a thread reply in Solo")
	}
	sendPost(map[string]any{"id": "first-input", "channel_id": channelID, "user_id": mmOwner, "message": mattermostReplayOnlineInput})
	first := awaitMattermostInput(t, ctx, deps.Conversations, roomID, snapshot.EventSeq, refused)
	if first.Data["text"] != mattermostReplayOnlineInput || first.Data["attachments"] != nil {
		t.Fatalf("expected only the top-level post as agent input: %+v", first)
	}
	expectReplayPost := func(phase string) {
		t.Helper()
		select {
		case message := <-replayPosts:
			if !strings.HasSuffix(message, mattermostReplayPrefix+phase) {
				t.Fatalf("Mattermost output = %q, want phase %q", message, phase)
			}
		case message := <-refused:
			t.Fatalf("Mattermost replay was refused: %s", message)
		case <-ctx.Done():
			t.Fatalf("Mattermost did not publish phase %q", phase)
		}
	}
	awaitCheckpoint := func(seq uint64) {
		t.Helper()
		timer := time.NewTicker(20 * time.Millisecond)
		defer timer.Stop()
		for {
			cursor, err := store.MattermostCheckpoint(ctx, links[0])
			if err == nil && cursor.Seeded && cursor.Seq >= seq {
				return
			}
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatalf("Mattermost checkpoint = %+v, %v, want at least %d", cursor, err, seq)
			}
		}
	}
	expectReplayPost("before restart")
	awaitCheckpoint(first.Seq)
	sendPost(map[string]any{"id": "owner-model", "channel_id": channelID, "user_id": mmOwner, "message": "model"})
	oldModel := next("Confirm", "")
	stopIntegration()
	if _, err := deps.Conversations.SendMessage(ctx, conversation.SendRequest{OwnerID: auth.OwnerID,
		ConversationID: roomID, To: conversation.Primary, Text: mattermostReplayOutageInput, IdempotencyKey: "mattermost-e2e-outage"}); err != nil {
		t.Fatalf("publish an event while Mattermost is stopped: %v", err)
	}
	outage := awaitMattermostInput(t, ctx, deps.Conversations, roomID, first.Seq, refused)
	if outage.Data["text"] != mattermostReplayOutageInput {
		t.Fatalf("expected an event during the outage, got %+v", outage)
	}
	handler, stopIntegration = startIntegration()
	// The replay post proves the new worker is active. Before that point a
	// callback can be refused for having no worker, regardless of its signature.
	expectReplayPost("during outage")
	if response := press(mmOwner, postID, oldModel); response.Code != 200 || !strings.Contains(response.Body.String(), "expired") {
		t.Fatalf("old button survived the restart: %d %s", response.Code, response.Body)
	}
	sendPost(ownerPost)
	file := awaitMattermostInput(t, ctx, deps.Conversations, roomID, outage.Seq, refused)
	if text, _ := file.Data["text"].(string); !strings.Contains(text, attachmentPath) || file.Data["attachments"] == nil {
		t.Fatalf("file-only post was not admitted with an attachment: %+v", file)
	}
	if checkpoint, err := store.MattermostCheckpoint(ctx, links[0]); err != nil || checkpoint.Seq >= outage.Seq {
		t.Fatalf("checkpoint advanced before Mattermost acknowledged the replay post: %+v, %v", checkpoint, err)
	}
	close(allowOutageACK)
	expectReplayPost("after restart")
	awaitCheckpoint(file.Seq)
	t.Log("PANDBOX_MATTERMOST_REPLAY_PASS saved_checkpoint=true outage_before_live=true")
	if content, err := sessions.ReadFile(ctx, auth.OwnerID, snapshot.SessionID, name); err != nil || string(content) != fileContents {
		t.Fatalf("sandbox attachment = %q, %v", content, err)
	}
	export := requestMattermostFileExport(t, ctx, deps.Conversations, sessions, runtime, roomID, file.Seq, strings.TrimPrefix(attachmentPath, "/workspace/"))
	awaitCheckpoint(export.Seq)
	if !exportedPost.Load() {
		t.Fatal("file export checkpoint advanced without an attachment post")
	}
	t.Log("PANDBOX_MATTERMOST_FILE_EXPORT_PASS sandbox_mcp=true stock_rest_fixture=true")
	question := requestUserQuestion(t, ctx, deps.Conversations, sessions, runtime, roomID, export.Seq)
	awaitCheckpoint(question.Seq)
	if !questionPost.Load() {
		t.Fatal("question checkpoint advanced without a post")
	}
	checkLongQuestionAnswer(t, ctx, conversations, roomID, question)
	t.Log("PANDBOX_USER_QUESTION_PASS sandbox_mcp=true stock_rest_fixture=true")
	// The full lifecycle fixture still needs its capacity for subsequent
	// cases. The typed close command opens the sandbox's real close question.
	sendPost(map[string]any{"id": "owner-close", "channel_id": channelID, "user_id": mmOwner, "message": " /ClOsE "})
	click(next("Delete Sandbox", storedMattermostCloseQuestion), "")
	for {
		link, err := store.MattermostLink(ctx, scope, channelID)
		if errors.Is(err, mattermost.ErrNoLink) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("closed sandbox did not release the link: %+v %v", link, err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if writes := headerWrites.Load(); writes != 0 {
		t.Fatalf("default Off mode sent %d channel header writes", writes)
	}
}

func requestMattermostFileExport(t *testing.T, ctx context.Context, conversations mattermost.Conversations, sessions *session.Service,
	runtime appRuntime.SandboxRuntime, roomID string, after uint64, relative string) conversation.Event {
	t.Helper()
	primary, answer := callPrimaryTool(t, ctx, conversations, sessions, runtime, roomID, "send_file_to_chat", map[string]any{"path": relative}, "PANDBOX_PEER_TOOLS=chat_files")
	if primary.StartTools == nil || !primary.StartTools.ChatFiles || !strings.Contains(answer, "Accepted by V1 for delivery as export ") {
		t.Fatalf("file MCP call answered %q", answer)
	}
	export := awaitPrimaryEvent(t, ctx, conversations, roomID, after, conversation.EventAgentFileExport)
	if export.ExecutionID != primary.ExecutionID || export.FileExport == nil || export.FileExport.RelativePath != relative {
		t.Fatal("export was not recorded from the authenticated current Primary")
	}
	return export
}

const e2eQuestion = "What should clients see when they hit the limit?"

func requestUserQuestion(t *testing.T, ctx context.Context, conversations mattermost.Conversations, sessions *session.Service,
	runtime appRuntime.SandboxRuntime, roomID string, after uint64) conversation.Event {
	t.Helper()
	option := func(label string) map[string]any {
		return map[string]any{"label": label, "pros": "Clear", "cons": "Work", "effort_hours": 6}
	}
	// The MCP server shows the definitions it gets and passes the arguments
	// on; V1 checks them.
	const definitions = `PANDBOX_QUESTION_TOOLS=[{"name":"ask_user","description":"Ask the user.","inputSchema":{"type":"object"}}]`
	primary, answer := callPrimaryTool(t, ctx, conversations, sessions, runtime, roomID, "ask_user", map[string]any{
		"question": e2eQuestion, "context": "Others load our list.", "problem": "They get an empty page.",
		"options": []any{option("An error"), option("A slower answer"), option("No change")}, "recommended": 1, "reason": "It is clear.", "blocks_task": true,
	}, "PANDBOX_PEER_TOOLS=", definitions)
	if primary.StartTools == nil || !primary.StartTools.Questions || !strings.HasPrefix(answer, "Question #") {
		t.Fatalf("question MCP call answered %q", answer)
	}
	event := awaitPrimaryEvent(t, ctx, conversations, roomID, after, conversation.EventUserQuestion)
	if event.Data["phase"] != "asked" || event.Data["question"] != e2eQuestion {
		t.Fatalf("question event = %+v", event.Data)
	}
	return event
}

// callPrimaryTool stands in for the native CLI's MCP exchange: the
// production MCP server uses the socket of the actual Primary, and
// runtime-agent writes its journal. It returns that Primary and the text
// of the accepted call.
func callPrimaryTool(t *testing.T, ctx context.Context, conversations mattermost.Conversations, sessions *session.Service,
	runtime appRuntime.SandboxRuntime, roomID, tool string, arguments map[string]any, environment ...string) (conversation.Participant, string) {
	t.Helper()
	var room conversation.Conversation
	var primary conversation.Participant
	for {
		current, err := conversations.Get(ctx, auth.OwnerID, roomID)
		if err != nil {
			t.Fatal(err)
		}
		room, primary = current, current.View(conversation.Primary)
		if primary.ExecutionID != "" && (primary.State == conversation.AgentReady || primary.State == conversation.AgentWorking) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("primary never became ready for %s: %s", tool, primary.State)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if primary.ProcessKey == "" {
		t.Fatalf("%s requires the authenticated MCP channel", tool)
	}
	sandbox, err := sessions.Get(ctx, auth.OwnerID, room.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(map[string]any{"name": tool, "arguments": arguments})
	if err != nil {
		t.Fatal(err)
	}
	const call = `const {spawnSync} = require('node:child_process');
const request = {jsonrpc: '2.0', id: 1, method: 'tools/call', params: JSON.parse(process.argv[1])};
const tool = spawnSync('/usr/local/bin/node', ['/opt/pandbox/runtime/pandbox-peer.mjs'], {input: JSON.stringify(request)+'\n', encoding: 'utf8', timeout: 25000});
if (tool.status !== 0 || !tool.stdout) process.exit(1);
const answer = JSON.parse(tool.stdout);
if (!answer.result || answer.result.isError) { console.error(tool.stdout); process.exit(2); }
console.log(answer.result.content[0].text);`
	result, err := runtime.Run(ctx, appRuntime.RunRequest{ContainerID: sandbox.ContainerID, WorkingDir: "/workspace",
		Argv: []string{"/usr/local/bin/node", "-e", call, string(encoded)}, Timeout: 30 * time.Second,
		Environment: append([]string{"PANDBOX_PEER_KEY=" + primary.ProcessKey}, environment...)})
	if err != nil || result.ExitCode != 0 {
		t.Fatalf("%s MCP call failed: exit=%d response=%q stderr=%q err=%v", tool, result.ExitCode, result.Stdout, result.Stderr, err)
	}
	return primary, string(result.Stdout)
}

func awaitPrimaryEvent(t *testing.T, ctx context.Context, conversations mattermost.Conversations, roomID string, after uint64, kind string) conversation.Event {
	t.Helper()
	for ctx.Err() == nil {
		events, wake, _, err := conversations.Events(ctx, auth.OwnerID, roomID, after, 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Type == kind {
				return event
			}
			after = event.Seq
		}
		if len(events) == 0 {
			select {
			case <-wake:
			case <-ctx.Done():
			}
			conversations.ReleaseWaiter(roomID, wake)
		}
	}
	t.Fatalf("the MCP call did not publish %s", kind)
	return conversation.Event{}
}

const mattermostReplayPrefix = "Mattermost fixture output "
const mattermostReplayOnlineInput = "Mattermost fixture input before restart"
const mattermostReplayOutageInput = "Mattermost fixture input while the adapter is stopped"

// Use deterministic answer text at already published conversation sequences.
// The sandbox, message admission, Mongo event stream and worker restart are
// real. The delivery test does not require an external model response.
type mattermostReplayEvents struct {
	mattermost.Conversations
	liveState      delivery.LiveStateSource
	attachmentPath string
}

// Create gives the room questions, which the Mattermost wizard does not offer.
func (s mattermostReplayEvents) Create(ctx context.Context, request conversation.CreateRequest) (conversation.Conversation, error) {
	request.AskQuestions = true
	return s.Conversations.Create(ctx, request)
}

func (s mattermostReplayEvents) WatchEvents(ctx context.Context, owner, id string) (<-chan struct{}, error) {
	return s.liveState.WatchEvents(ctx, owner, id)
}

func (s mattermostReplayEvents) Events(ctx context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	events, wake, snapshot, err := s.Conversations.Events(ctx, owner, id, after, limit)
	for i, event := range events {
		if event.Type != conversation.EventUserInput {
			continue
		}
		text, _ := event.Data["text"].(string)
		var phase string
		switch {
		case text == mattermostReplayOnlineInput:
			phase = "before restart"
		case text == mattermostReplayOutageInput:
			phase = "during outage"
		case event.Data["attachments"] != nil && strings.Contains(text, s.attachmentPath):
			phase = "after restart"
		default:
			continue
		}
		events[i].Type = conversation.EventAgentText
		events[i].Role = conversation.Primary
		events[i].Data = map[string]any{"text": mattermostReplayPrefix + phase}
	}
	return events, wake, snapshot, err
}

func awaitMattermostInput(t *testing.T, ctx context.Context, service mattermost.Conversations, roomID string, after uint64, refused <-chan string) conversation.Event {
	t.Helper()
	for ctx.Err() == nil {
		events, wake, _, err := service.Events(ctx, auth.OwnerID, roomID, after, 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Type == conversation.EventUserInput {
				return event
			}
			after = event.Seq
		}
		if len(events) == 0 {
			var rejection string
			select {
			case <-ctx.Done():
			case <-wake:
			case rejection = <-refused:
			}
			service.ReleaseWaiter(roomID, wake)
			if rejection != "" {
				t.Fatalf("Mattermost post was refused: %s", rejection)
			}
		}
	}
	t.Fatal("Mattermost post did not reach conversation admission")
	return conversation.Event{}
}

// Exercise the HTTP answer on the question the sandbox's Primary just opened.
func checkLongQuestionAnswer(t *testing.T, ctx context.Context, service *conversation.Service, room string, question conversation.Event) {
	t.Helper()
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Conversations = service })
	path := fmt.Sprintf("/v1/conversations/%s/questions/%v/answer", room, question.Data["question_id"])
	post := func(text string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"text":" `+text+` "}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "long-answer")
		return f.serve(withBrowser(req, f.browser, true))
	}
	text := strings.Repeat("🌍", 20_000)
	wantError(t, post(text+"🌍"), http.StatusRequestEntityTooLarge, "answer_too_long")
	var id string
	for range 2 {
		response := post(text)
		var result struct{ Message conversation.Message }
		if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
			result.Message.ID == "" || id != "" && result.Message.ID != id || !strings.HasSuffix(result.Message.Text, text) {
			t.Fatalf("long answer or replay failed, status %d", response.Code)
		}
		id = result.Message.ID
	}
	input := awaitPrimaryEvent(t, ctx, service, room, question.Seq, conversation.EventUserInput)
	if input.Data["message_id"] != id || !strings.HasSuffix(input.WebInputText(), text) {
		t.Fatal("the primary's message did not contain the full answer")
	}
}
