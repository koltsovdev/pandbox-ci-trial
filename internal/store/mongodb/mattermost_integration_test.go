//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/chatintegrations"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/mattermost"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestMattermostLinkUniquenessAndRollback(t *testing.T) {
	store := pairMongoStore(t)
	ctx := t.Context()
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	const owner = "owner"
	config := credentials.MattermostConfig{ServerURL: "https://chat.example", PublicURL: "https://v1.example",
		BotID: "bot", BotUsername: "pandbox", BoundUserID: "chat-owner", BotToken: "bot-token-canary"}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	record, err := vault.Put(ctx, owner, credentials.MattermostKind, credentials.MattermostName, raw)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(record.Ciphertext, []byte(config.BotToken)) {
		t.Fatal("bot token was not sealed")
	}
	if _, err := vault.Put(ctx, owner, credentials.MattermostKind, credentials.MattermostName, append(raw[:len(raw)-1], []byte(`,"cursor":17}`)...)); !errors.Is(err, credentials.ErrInvalidInput) {
		t.Fatalf("credential accepted an unlisted field: %v", err)
	}
	link := mattermost.Link{Instance: "server", ChannelID: "channel", ConversationID: "room"}
	if err := store.InsertMattermostLink(ctx, link); err != nil {
		t.Fatal(err)
	}
	second := link
	second.ConversationID = "other-room"
	if err := store.InsertMattermostLink(ctx, second); !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("second link to the channel was accepted: %v", err)
	}
	generation, err := store.MattermostLinkGeneration(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteMattermostLink(ctx, second, generation); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("stale unlink = %v", err)
	}
	if got, err := store.MattermostLink(ctx, link.Instance, link.ChannelID); err != nil || got != link {
		t.Fatalf("wrong room after stale unlink: %+v, %v", got, err)
	}

	// The credentials schema, decoder and reads of the preceding release
	// are unchanged. They inventory the new record and still read and
	// update known credentials while ignoring the additional collection.
	oldValidator := collectionValidators()[CredentialsCollection]
	if count, err := store.database.Collection(CredentialsCollection).CountDocuments(ctx, bson.M{"$nor": bson.A{oldValidator}}); err != nil || count != 0 {
		t.Fatalf("previous credentials validator rejects the data: %d, %v", count, err)
	}
	for _, value := range []string{"original-gitlab-token", "rotated-gitlab-token"} {
		if _, err := vault.Put(ctx, owner, "gitlab", "default", []byte(value)); err != nil {
			t.Fatal(err)
		}
		if read, err := vault.Get(ctx, owner, "gitlab", "default"); err != nil || string(read) != value {
			t.Fatal("unrelated credential stopped working")
		}
	}
	if rows, err := vault.List(ctx, owner); err != nil || len(rows) != 2 {
		t.Fatalf("credential inventory = %d, %v", len(rows), err)
	}
	if links, err := store.MattermostLinks(ctx, link.Instance); err != nil || len(links) != 1 || links[0] != link {
		t.Fatalf("link after credential operations = %v, %v", links, err)
	}
	integration := mattermost.New(mattermost.Dependencies{Credentials: vault, Links: store})
	if err := integration.Disconnect(ctx, owner); err != nil {
		t.Fatal(err)
	}
	// The previous release uses the same vault and optional credential
	// read: absence leaves the integration unconfigured and other data usable.
	if _, err := vault.Get(ctx, owner, credentials.MattermostKind, credentials.MattermostName); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("old credential read after Disconnect = %v", err)
	}
	if token, err := vault.Get(ctx, owner, "gitlab", "default"); err != nil || string(token) != "rotated-gitlab-token" {
		t.Fatal("Disconnect changed an unrelated credential")
	}
	if got, err := store.MattermostLink(ctx, link.Instance, link.ChannelID); err != nil || got != link {
		t.Fatalf("Disconnect changed the existing channel link: %+v, %v", got, err)
	}
	t.Run("file export candidates", func(t *testing.T) { checkMattermostExportCandidates(t, store) })
	t.Run("checkpoint", func(t *testing.T) { checkMattermostCheckpoint(t, store, link) })
	t.Run("accepted room and input position", func(t *testing.T) { checkMattermostCreatedRoom(t, store) })
	t.Run("reserved export reference", func(t *testing.T) { checkFileExportOutbox(t, store) })
	t.Run("connect generations", func(t *testing.T) { checkChatConnectionGenerations(t, store) })
	t.Run("cold recovery from existing checkpoint", testMattermostColdRecovery)
}

type persistedMattermostFeed struct {
	mattermost.Conversations
	store *Store
}

func (s persistedMattermostFeed) Get(ctx context.Context, owner, id string) (conversation.Conversation, error) {
	current, err := s.store.ConversationByID(ctx, id)
	if err == nil && current.OwnerID != owner {
		return conversation.Conversation{}, conversation.ErrNotFound
	}
	return current, err
}

func (s persistedMattermostFeed) Events(ctx context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	current, err := s.Get(ctx, owner, id)
	if err != nil {
		return nil, nil, current, err
	}
	events, err := s.store.ConversationEventsAfter(ctx, id, after, limit)
	return events, nil, current, err
}

func testMattermostColdRecovery(t *testing.T) {
	const headSeq uint64 = 46592
	const owner = "owner"
	var reads atomic.Int32
	type postedMessage struct {
		ChannelID     string          `json:"channel_id"`
		Message       string          `json:"message"`
		PendingPostID string          `json:"pending_post_id"`
		Props         json.RawMessage `json:"props"`
	}
	posts := make(chan postedMessage, 4)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		reply := json.NewEncoder(out).Encode
		switch req.URL.Path {
		case "/api/v4/channels/channel":
			_ = reply(map[string]string{"id": "channel", "type": "P"})
		case "/api/v4/channels/channel/members/bot", "/api/v4/channels/channel/members/chat-owner":
			out.WriteHeader(http.StatusOK)
		case "/api/v4/config/client":
			_ = reply(map[string]string{"MaxPostSize": "16383"})
		case "/api/v4/websocket":
			out.WriteHeader(http.StatusServiceUnavailable)
		case "/api/v4/channels/channel/posts":
			if req.URL.Query().Get("after") != "" {
				_ = reply(map[string]any{"order": []string{}, "posts": map[string]any{}})
			} else {
				reads.Add(1)
				out.WriteHeader(http.StatusRequestTimeout)
			}
		case "/api/v4/posts":
			var p postedMessage
			if err := json.NewDecoder(req.Body).Decode(&p); err != nil {
				t.Errorf("decode simulated post: %v", err)
				out.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case posts <- p:
			default:
				t.Error("unexpected repeated posts")
			}
			_ = reply(map[string]any{"id": p.PendingPostID, "channel_id": p.ChannelID, "user_id": "bot", "props": p.Props})
		default:
			t.Errorf("unexpected provider request %s", req.URL.Path)
			http.NotFound(out, req)
		}
	}))
	defer server.Close()
	store, uri := providerMongoStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	room := conversation.Conversation{ID: "retained-room", OwnerID: owner, IdempotencyKey: "old-key",
		Fingerprint: strings.Repeat("f", 64), SessionID: "sandbox", Status: conversation.StatusStopped,
		EventSeq: headSeq + 1, Revision: 1, ActivityAt: now, UpdatedAt: now, CreatedAt: now,
		Participants: []conversation.Participant{{Role: conversation.Primary, State: conversation.AgentIdle,
			Spec: conversation.AgentSpec{Kind: "claude", Model: "opus", Effort: "high"}}}}
	if inserted, err := store.InsertConversation(ctx, room); err != nil || !inserted {
		t.Fatalf("seed conversation: inserted=%t err=%v", inserted, err)
	}
	for i, text := range []string{"original unconfirmed head", "later output"} {
		event := conversation.Event{ConversationID: room.ID, Seq: headSeq + uint64(i), At: now, Type: conversation.EventAgentText,
			Role: conversation.Primary, Data: map[string]any{"text": text}}
		if err := store.InsertConversationEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	link := mattermost.Link{Instance: fmt.Sprintf("%x", sha256.Sum256([]byte(server.URL))), ChannelID: "channel", ConversationID: room.ID}
	input := mattermost.InputPosition{CreateAt: now.UnixMilli(), PostID: "last-input", After: "last-input"}
	generation, err := store.InsertMattermostConnectedLink(ctx, link, headSeq-1, input)
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	config := credentials.MattermostConfig{ServerURL: server.URL, PublicURL: "https://v1.example",
		BotID: "bot", BotUsername: "pandbox", BoundUserID: "chat-owner", BotToken: "fixture-token"}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Put(ctx, owner, credentials.MattermostKind, credentials.MattermostName, raw); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close(context.Background())
	readVault, err := credentials.NewService(reopened, cipher)
	if err != nil {
		t.Fatal(err)
	}
	integration := mattermost.New(mattermost.Dependencies{Credentials: readVault, Links: reopened, Conversations: persistedMattermostFeed{store: reopened}})
	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); integration.Run(workerCtx, owner) }()
	defer func() { stopWorker(); <-done }()
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		checkpoint, err := reopened.MattermostCheckpoint(deadline, link)
		if err != nil {
			t.Fatalf("reopened checkpoint: %v", err)
		}
		if checkpoint.Generation != generation {
			t.Fatalf("recovery changed the link generation: %+v", checkpoint)
		}
		if checkpoint.Seq == headSeq+1 {
			break
		}
		select {
		case <-deadline.Done():
			t.Fatalf("reader did not advance beyond %+v", checkpoint)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// The cold refusal probe makes two attempts. The post's own
	// readback must also fail before it is sent with the mark.
	if len(posts) != 2 || reads.Load() != 3 {
		t.Fatalf("recovery read history %d times and dispatched %d posts", reads.Load(), len(posts))
	}
	first, second := <-posts, <-posts
	label := []byte(`"title":"Possible duplicate"`)
	if first.Message != "original unconfirmed head" || !bytes.Contains(first.Props, label) ||
		second.Message != "later output" || bytes.Contains(second.Props, label) {
		t.Fatalf("incorrect output after cold recovery: %+v then %+v", first, second)
	}
}

func checkChatConnectionGenerations(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	const room = "running-conversation"
	mm := mattermost.Link{Instance: "server", ChannelID: "destination", ConversationID: room}
	input := mattermost.InputPosition{CreateAt: 10, PostID: "recent-post", After: "recent-post"}
	mmGen, err := store.InsertMattermostConnectedLink(ctx, mm, 11, input)
	if err != nil || mmGen == "" {
		t.Fatalf("insert Mattermost generation = %q, %v", mmGen, err)
	}
	if got, err := store.MattermostCheckpoint(ctx, mm); err != nil || got.Generation != mmGen || !got.Seeded || got.Seq != 11 {
		t.Fatalf("output seed = %+v, %v", got, err)
	}
	if got, err := store.MattermostInputPosition(ctx, mm, mmGen); err != nil || got == nil || *got != input {
		t.Fatalf("input seed = %+v, %v", got, err)
	}
	check := func(want chatintegrations.ChatLink) {
		t.Helper()
		got, err := store.ChatLinksForConversations(ctx, []string{room, "no-connect-generation"})
		if err != nil || !slices.Equal(got, []chatintegrations.ChatLink{want}) {
			t.Fatalf("stored link projection = %+v, %v, want %+v", got, err, want)
		}
	}
	check(chatintegrations.ChatLink{Provider: chatintegrations.IntegrationMattermost, Instance: mm.Instance, ChatID: mm.ChannelID, ConversationID: room, Generation: mmGen})
	if err := store.DeleteMattermostLink(ctx, mm, mmGen); err != nil {
		t.Fatal(err)
	}
	tg := telegram.Link{OwnerID: "owner", BotID: 123, ChatID: -222, ConversationID: room}
	tgGen, err := store.InsertTelegramConnectedLink(ctx, tg, 14)
	if err != nil || tgGen == "" || tgGen == mmGen {
		t.Fatalf("insert Telegram generation = %q, %v", tgGen, err)
	}
	if got, err := store.TelegramCheckpoint(ctx, tg); err != nil || got.Generation != tgGen || !got.Seeded || got.Seq != 14 || got.LinkedAt.IsZero() {
		t.Fatalf("Telegram seed = %+v, %v", got, err)
	}
	check(chatintegrations.ChatLink{Provider: chatintegrations.IntegrationTelegram, Instance: "123", ChatID: "-222", ConversationID: room, Generation: tgGen})
}

func checkMattermostCreatedRoom(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	binding := conversation.MattermostBinding{Instance: "accepted-instance", BindingID: "server-and-bot", UserID: "chat-owner"}
	initial := mattermost.InputPosition{CreateAt: 15, PostID: "20", After: "10"}
	p := conversation.Conversation{ID: "accepted-room", OwnerID: "owner", IdempotencyKey: "create-key", Fingerprint: strings.Repeat("c", 64),
		SessionID: "sandbox", Status: conversation.StatusActive, Revision: 1, EventSeq: 11, CreatedAt: now, UpdatedAt: now, ActivityAt: now,
		Participants: []conversation.Participant{{Role: conversation.Primary}},
		MattermostOrigin: &conversation.MattermostOrigin{MattermostBinding: binding, ChannelID: "accepted-channel",
			DeliveredSeq: 2, ReadPosition: conversation.MattermostInputPosition(initial)}}
	if inserted, err := store.InsertConversation(ctx, p); err != nil || !inserted {
		t.Fatalf("insert accepted room: %t, %v", inserted, err)
	}
	p.Revision++
	p.EventSeq++
	if replaced, err := store.ReplaceConversation(ctx, p); err != nil || !replaced {
		t.Fatalf("update accepted room: %t, %v", replaced, err)
	}
	if accepted, err := store.ConversationByIdempotencyKey(ctx, p.OwnerID, p.IdempotencyKey); err != nil ||
		!reflect.DeepEqual(p.MattermostOrigin, accepted.MattermostOrigin) || accepted.EventSeq != 12 {
		t.Fatalf("accepted origin = %+v, sequence = %d, %v", accepted.MattermostOrigin, accepted.EventSeq, err)
	}
	link := mattermost.Link{Instance: binding.Instance, ChannelID: p.MattermostOrigin.ChannelID, ConversationID: p.ID}
	list := func(owner string, match conversation.MattermostBinding, channel string, expected ...mattermost.Link) {
		t.Helper()
		rows, err := store.MattermostCreatedRooms(ctx, owner, match, channel)
		if err != nil || !slices.Equal(rows, expected) {
			t.Fatalf("find recoverable room: %+v, %v; expected %+v", rows, err, expected)
		}
	}
	list(p.OwnerID, binding, "", link)
	list(p.OwnerID, binding, link.ChannelID, link)
	list("another-owner", binding, "")
	list(p.OwnerID, binding, "another-channel")
	wrongBinding := binding
	wrongBinding.BindingID = "different-bot"
	list(p.OwnerID, wrongBinding, "")
	if err := store.InsertMattermostCreatedLink(ctx, link, p.MattermostOrigin.DeliveredSeq, initial); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertMattermostCreatedLink(ctx, link, 22, initial); !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("link insert did not protect the existing channel: %v", err)
	}
	checkpoint, err := store.MattermostCheckpoint(ctx, link)
	if err != nil || !checkpoint.Seeded || checkpoint.Seq != 2 || checkpoint.Generation == "" {
		t.Fatalf("original delivery position = %+v, %v", checkpoint, err)
	}
	generation := checkpoint.Generation
	if saved, err := store.MattermostInputPosition(ctx, link, generation); err != nil || saved == nil || *saved != initial {
		t.Fatalf("original input position = %+v, %v", saved, err)
	}
	next := mattermost.InputPosition{CreateAt: 15, PostID: "21", After: "10"}
	if advanced, err := store.AdvanceMattermostInputPosition(ctx, link, bson.NewObjectID().Hex(), &initial, next); err != nil || advanced {
		t.Fatalf("stale generation advanced the input position = %t, %v", advanced, err)
	}
	if advanced, err := store.AdvanceMattermostInputPosition(ctx, link, generation, &initial, next); err != nil || !advanced {
		t.Fatalf("extend a timestamp tie = %t, %v", advanced, err)
	}
	if advanced, err := store.AdvanceMattermostInputPosition(ctx, link, generation, &initial, next); err != nil || advanced {
		t.Fatalf("stale cursor moved the input position = %t, %v", advanced, err)
	}
	p.Revision++
	p.StopStatus = conversation.StatusStopped
	if replaced, err := store.ReplaceConversation(ctx, p); err != nil || !replaced {
		t.Fatalf("stop intent = %t, %v", replaced, err)
	}
	list(p.OwnerID, binding, "")
}

func checkMattermostExportCandidates(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	const instance, room = "export-server", "export-room"
	insert := func(link mattermost.Link) {
		t.Helper()
		if err := store.InsertMattermostLink(ctx, link); err != nil {
			t.Fatal(err)
		}
	}
	find := func(want int) []mattermost.Link {
		t.Helper()
		links, err := store.MattermostConversationLinks(ctx, instance, room)
		if err != nil || len(links) != want {
			t.Fatalf("candidates = %v, %v; want %d", links, err, want)
		}
		for _, link := range links {
			if link.Instance != instance || link.ConversationID != room {
				t.Fatalf("lookup escaped its scope: %+v", link)
			}
		}
		return links
	}
	insert(mattermost.Link{Instance: instance, ChannelID: "other-room-channel", ConversationID: "other-room"})
	insert(mattermost.Link{Instance: "other-server", ChannelID: "other-server-channel", ConversationID: room})
	find(0)
	primary := mattermost.Link{Instance: instance, ChannelID: "primary-channel", ConversationID: room}
	insert(primary)
	if links := find(1); links[0] != primary {
		t.Fatalf("unique candidate = %+v", links[0])
	}
	insert(mattermost.Link{Instance: instance, ChannelID: "second-channel", ConversationID: room})
	insert(mattermost.Link{Instance: instance, ChannelID: "third-channel", ConversationID: room})
	find(2)
}

func checkMattermostCheckpoint(t *testing.T, store *Store, link mattermost.Link) {
	t.Helper()
	ctx := t.Context()
	checkpoint, err := store.MattermostCheckpoint(ctx, link)
	if err != nil || checkpoint.Seeded || checkpoint.Generation == "" {
		t.Fatalf("legacy checkpoint = %+v, %v", checkpoint, err)
	}
	advance := func(previous mattermost.OutputCheckpoint, next uint64, want bool) {
		t.Helper()
		if written, err := store.AdvanceMattermostCheckpoint(ctx, link, previous.Checkpoint, next, nil); err != nil || written != want {
			t.Fatalf("checkpoint %+v to %d = %t, %v, want %t", previous, next, written, err, want)
		}
	}
	advance(checkpoint, 0, true)
	advance(checkpoint, 3, false)
	zero, err := store.MattermostCheckpoint(ctx, link)
	if err != nil || !zero.Seeded || zero.Seq != 0 || zero.Generation != checkpoint.Generation {
		t.Fatalf("initialized zero = %+v, %v", zero, err)
	}
	advance(zero, 4, true)
	advance(zero, 7, false)
	saved, err := store.MattermostCheckpoint(ctx, link)
	if err != nil || saved.Seq != 4 || !saved.Seeded {
		t.Fatalf("saved checkpoint = %+v, %v", saved, err)
	}
	advance(saved, 3, false)
	saved = raceMattermostCheckpoint(t, store, link, saved)

	// Before checkpoint support the same row has three string link fields.
	// The previous validator and projection must still admit and read it.
	oldValidator := jsonSchema([]string{"instance", "channel_id", "conversation_id"}, bson.M{
		"instance":        bson.M{"bsonType": "string", "minLength": 1},
		"channel_id":      bson.M{"bsonType": "string", "minLength": 1},
		"conversation_id": bson.M{"bsonType": "string", "minLength": 1},
	})
	collection := store.database.Collection(MattermostLinksCollection)
	if found, err := collection.CountDocuments(ctx, bson.M{"$nor": bson.A{oldValidator}}); err != nil || found != 0 {
		t.Fatalf("previous link validator rejects checkpoint: %d, %v", found, err)
	}
	if got, err := store.MattermostLink(ctx, link.Instance, link.ChannelID); err != nil || got != link {
		t.Fatalf("old link projection with checkpoint = %+v, %v", got, err)
	}

	if err := store.DeleteMattermostLink(ctx, link, saved.Generation); err != nil {
		t.Fatal(err)
	}
	advance(saved, 11, false)
	// The replacement deliberately has the same seq as the deleted row. A
	// CAS that compares only the link fields and seq could still hit it.
	if err := store.InsertMattermostLinkAt(ctx, link, saved.Seq); err != nil {
		t.Fatal(err)
	}
	advance(saved, 13, false)
	if err := store.DeleteMattermostLink(ctx, link, saved.Generation); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("stale generation unlinked a replacement: %v", err)
	}
	replaced, err := store.MattermostCheckpoint(ctx, link)
	if err != nil || replaced.Generation == saved.Generation || replaced.Seq != saved.Seq || !replaced.Seeded {
		t.Fatalf("replacement checkpoint = %+v, %v", replaced, err)
	}
}

func raceMattermostCheckpoint(t *testing.T, store *Store, link mattermost.Link, current mattermost.OutputCheckpoint) mattermost.OutputCheckpoint {
	t.Helper()
	writers := make(chan bool, 2)
	for _, seq := range []uint64{5, 8} {
		go func() {
			advanced, err := store.AdvanceMattermostCheckpoint(t.Context(), link, current.Checkpoint, seq, nil)
			if err != nil {
				t.Errorf("advance to %d: %v", seq, err)
			}
			writers <- advanced
		}()
	}
	first, second := <-writers, <-writers
	checkpoint, err := store.MattermostCheckpoint(t.Context(), link)
	if first == second || err != nil || (checkpoint.Seq != 5 && checkpoint.Seq != 8) {
		t.Fatalf("competing compare-and-advances = %t, %t, checkpoint=%+v, %v", first, second, checkpoint, err)
	}
	return checkpoint
}

func checkFileExportOutbox(t *testing.T, store *Store) {
	t.Helper()
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Millisecond)
	ref := conversation.FileExportRef{Provider: "mattermost", Instance: "server", ChannelID: "channel",
		LinkGeneration: "link", SessionID: "sandbox", RuntimeIncarnation: "runtime", RelativePath: "private-report", SHA256: strings.Repeat("f", 64)}
	event := conversation.Event{ConversationID: "export-room", Seq: 1, Type: conversation.EventAgentFileExport,
		Role: conversation.Primary, At: at, FileExport: &ref, Data: map[string]any{"filename": "report"}}
	record := conversation.Conversation{ID: event.ConversationID, OwnerID: "owner", IdempotencyKey: "export-key",
		Fingerprint: strings.Repeat("b", 64), SessionID: "sandbox", Status: conversation.StatusStopped,
		Revision: 1, EventSeq: 1, EventsOrder: "state_first", Outbox: []conversation.Event{event},
		CreatedAt: at, UpdatedAt: at, ActivityAt: at, Participants: []conversation.Participant{{
			Role: conversation.Primary, Spec: conversation.AgentSpec{Kind: "claude"}, State: conversation.AgentReady,
		}}}
	if inserted, err := store.InsertConversation(ctx, record); err != nil || !inserted {
		t.Fatalf("insert conversation = %t, %v", inserted, err)
	}
	loaded, err := store.ConversationByID(ctx, record.ID)
	if err != nil || len(loaded.Outbox) != 1 {
		t.Fatalf("load outbox: length=%d, err=%v", len(loaded.Outbox), err)
	}
	loaded.Revision++
	if replaced, err := store.ReplaceConversation(ctx, loaded); err != nil || !replaced {
		t.Fatalf("replace conversation = %t, %v", replaced, err)
	}
	loaded, err = store.ConversationByID(ctx, record.ID)
	if err != nil || len(loaded.Outbox) != 1 || loaded.Outbox[0].FileExport == nil || *loaded.Outbox[0].FileExport != ref {
		t.Fatalf("reference lost across ReplaceOne: %+v, %v", loaded.Outbox, err)
	}
	if err := store.InsertConversationEvent(ctx, loaded.Outbox[0]); err != nil {
		t.Fatal(err)
	}
	events, err := store.ConversationEventsAfter(ctx, record.ID, 0, 1)
	if err != nil || len(events) != 1 || events[0].FileExport == nil || *events[0].FileExport != ref {
		t.Fatalf("reference lost from published event: %+v, %v", events, err)
	}

	checkOpen := func(owner, id string, want bool) {
		t.Helper()
		if open, err := store.ChatFileDeliveryOpen(ctx, owner, id); err != nil || open != want {
			t.Fatalf("chat file room open = %t, %v, want %t", open, err, want)
		}
	}
	save := func() {
		t.Helper()
		loaded.Revision++
		if replaced, err := store.ReplaceConversation(ctx, loaded); err != nil || !replaced {
			t.Fatalf("replace room fence = %t, %v", replaced, err)
		}
	}
	checkOpen(loaded.OwnerID, loaded.ID, false)
	loaded.Status = conversation.StatusActive
	save()
	checkOpen(loaded.OwnerID, loaded.ID, true)
	checkOpen("other-owner", loaded.ID, false)
	checkOpen(loaded.OwnerID, "missing-room", false)
	loaded.StopStatus = conversation.StatusStopped
	save()
	checkOpen(loaded.OwnerID, loaded.ID, false)
}
