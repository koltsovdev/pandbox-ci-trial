//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/koltsovdev/pandbox/internal/chatintegrations/delivery"
	"github.com/koltsovdev/pandbox/internal/chatintegrations/telegram"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestTelegramLinkCheckpointAndRollback(t *testing.T) {
	t.Run("group migration", testTelegramGroupMigration)
	t.Run("installation presentation rollback", testChatPresentationRollback)
	ctx := t.Context()
	store, uri := providerMongoStore(t)
	link := telegram.Link{OwnerID: "owner", BotID: 1 << 40, ChatID: -(1 << 40) - 1, ConversationID: "room"}
	if _, err := store.InsertTelegramConnectedLink(ctx, link, 17); err != nil {
		t.Fatal(err)
	}
	duplicate := link
	duplicate.ConversationID = "other-room"
	if _, err := store.InsertTelegramConnectedLink(ctx, duplicate, 33); !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("second room accepted: %v", err)
	}
	other := link
	other.BotID++
	if _, err := store.InsertTelegramConnectedLink(ctx, other, 58); err != nil {
		t.Fatal(err)
	}
	before, err := store.TelegramCheckpoint(ctx, link)
	if err != nil || before.Seq != 17 || !before.Seeded || before.LinkedAt.IsZero() {
		t.Fatalf("seed: %+v, %v", before, err)
	}
	if ok, err := store.AdvanceTelegramCheckpoint(ctx, link, before, 18); err != nil || !ok {
		t.Fatalf("advance: %t, %v", ok, err)
	}
	if ok, err := store.AdvanceTelegramCheckpoint(ctx, link, before, 19); err != nil || ok {
		t.Fatalf("stale compare: %t, %v", ok, err)
	}
	if id, err := store.TelegramStatusMessage(ctx, link, before.Generation); err != nil || id != 0 {
		t.Fatalf("legacy link status ID = %d, %v", id, err)
	}
	const statusID = int64(123)
	if err := store.SaveTelegramStatusMessage(ctx, link, before.Generation, statusID); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTelegramStatusMessage(ctx, link, before.Generation, statusID+1); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("existing status ID was replaced: %v", err)
	}

	reopened, err := Connect(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	checkpoint, err := reopened.TelegramCheckpoint(ctx, link)
	if err != nil || checkpoint.Seq != 18 || checkpoint.Generation != before.Generation ||
		!checkpoint.LinkedAt.Equal(before.LinkedAt) {
		t.Fatalf("restart: %+v, %v", checkpoint, err)
	}
	if id, err := reopened.TelegramStatusMessage(ctx, link, before.Generation); err != nil || id != statusID {
		t.Fatalf("reopened status ID = %d, %v", id, err)
	}
	if err := reopened.ClearTelegramStatusMessage(ctx, link, before.Generation, statusID+1); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("wrong status ID could be cleared: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := reopened.ClearTelegramStatusMessage(ctx, link, before.Generation, statusID); err != nil {
			t.Fatalf("clearing the stored ID must be retryable: %v", err)
		}
	}
	if err := reopened.SaveTelegramStatusMessage(ctx, link, before.Generation, statusID+1); err != nil {
		t.Fatal(err)
	}
	if err := reopened.ClearTelegramStatusMessage(ctx, link, before.Generation, statusID); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("retiring the original ID cleared its replacement: %v", err)
	}
	rows, err := reopened.TelegramLinks(ctx, link.OwnerID, other.BotID)
	if err != nil || len(rows) != 1 || rows[0] != other {
		t.Fatalf("bot scoping: %+v, %v", rows, err)
	}
	if err := reopened.DeleteTelegramLink(ctx, link, before.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.InsertTelegramConnectedLink(ctx, link, 18); err != nil {
		t.Fatal(err)
	}
	if err := reopened.SaveTelegramStatusMessage(ctx, link, before.Generation, statusID); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("retired generation stored status ID: %v", err)
	}
	if err := reopened.ClearTelegramStatusMessage(ctx, link, before.Generation, statusID+1); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("retired generation cleared a status ID: %v", err)
	}
	if ok, err := reopened.AdvanceTelegramCheckpoint(ctx, link, checkpoint, 20); err != nil || ok {
		t.Fatalf("retired generation advanced: %t, %v", ok, err)
	}
	if err := reopened.DeleteTelegramLink(ctx, link, before.Generation); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatal(err)
	}

	// The previous release's credentials validator and Record projection
	// accept the new encrypted kind. Writes to known kinds remain usable.
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(reopened, cipher)
	if err != nil {
		t.Fatal(err)
	}
	config := credentials.TelegramConfig{BotID: link.BotID, Username: "test_bot", BotToken: "1099511627776:test_secret_canary"}
	encoded, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Put(ctx, link.OwnerID, credentials.TelegramKind, credentials.TelegramName, encoded); err != nil {
		t.Fatal(err)
	}
	validator := collectionValidators()[CredentialsCollection]
	if count, err := reopened.database.Collection(CredentialsCollection).CountDocuments(ctx, bson.M{"$nor": bson.A{validator}}); err != nil || count != 0 {
		t.Fatalf("previous validator refused credential: %d, %v", count, err)
	}
	if _, err := vault.Put(ctx, link.OwnerID, "gitlab", "default", []byte("fixture-token")); err != nil {
		t.Fatal(err)
	}
	if value, err := vault.Get(ctx, link.OwnerID, "gitlab", "default"); err != nil || string(value) != "fixture-token" {
		t.Fatal("old credential path failed")
	}
	if value, err := vault.Get(ctx, link.OwnerID, credentials.TelegramKind, credentials.TelegramName); err != nil || !bytes.Equal(value, encoded) {
		t.Fatal("new record was not preserved")
	}

	_, unbound, err := vault.GetRecord(ctx, link.OwnerID, credentials.TelegramKind, credentials.TelegramName)
	if err != nil {
		t.Fatal(err)
	}
	config.BoundUserID, config.BoundAt = config.BotID+1, 1795450000
	bound, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := vault.ReplaceIfCurrent(ctx, link.OwnerID, unbound, bound); err != nil || outcome != credentials.WriteApplied {
		t.Fatalf("binding CAS: %v, %v", outcome, err)
	}
	if _, outcome, err := vault.ReplaceIfCurrent(ctx, link.OwnerID, unbound, encoded); err != nil || outcome != credentials.WriteConflict {
		t.Fatalf("stale binding CAS: %v, %v", outcome, err)
	}
	value, record, err := vault.GetRecord(ctx, link.OwnerID, credentials.TelegramKind, credentials.TelegramName)
	if err != nil || !bytes.Equal(value, bound) || !record.CreatedAt.Equal(unbound.CreatedAt) {
		t.Fatalf("binding did not preserve the credential creation date: %v", err)
	}
}

func testTelegramGroupMigration(t *testing.T) {
	ctx := t.Context()
	store, _ := providerMongoStore(t)
	from := telegram.Link{OwnerID: "owner", BotID: 1 << 40, ChatID: -(1 << 40) - 1, ConversationID: "room"}
	to := from
	to.ChatID -= 100
	if _, err := store.InsertTelegramConnectedLink(ctx, from, 18); err != nil {
		t.Fatal(err)
	}
	cp, err := store.TelegramCheckpoint(ctx, from)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTelegramStatusMessage(ctx, from, cp.Generation, 23); err != nil {
		t.Fatal(err)
	}
	occupant := to
	occupant.ConversationID = "other-room"
	if _, err := store.InsertTelegramConnectedLink(ctx, occupant, 33); err != nil {
		t.Fatal(err)
	}
	other, err := store.TelegramCheckpoint(ctx, occupant)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MoveTelegramLink(ctx, from, other.Generation, to.ChatID); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("wrong generation can move the link: %v", err)
	}
	if err := store.MoveTelegramLink(ctx, from, cp.Generation, to.ChatID); !mongo.IsDuplicateKeyError(err) {
		t.Fatalf("occupied destination was replaced: %v", err)
	}
	if id, err := store.TelegramStatusMessage(ctx, from, cp.Generation); err != nil || id != 23 {
		t.Fatalf("collision changed the original link status message: %d, %v", id, err)
	}
	if err := store.DeleteTelegramLink(ctx, occupant, other.Generation); err != nil {
		t.Fatal(err)
	}
	if err := store.MoveTelegramLink(ctx, from, cp.Generation, to.ChatID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.TelegramLink(ctx, from.OwnerID, from.BotID, from.ChatID); !errors.Is(err, telegram.ErrNoLink) {
		t.Fatalf("old chat retained a link: %v", err)
	}
	if newCP, err := store.TelegramCheckpoint(ctx, to); err != nil || newCP != cp {
		t.Fatalf("new chat must read the same checkpoint: %+v, %v", newCP, err)
	}
	if id, err := store.TelegramStatusMessage(ctx, to, cp.Generation); err != nil || id != 0 {
		t.Fatalf("new chat inherited the old status message ID: %d, %v", id, err)
	}
	if source, err := store.TelegramMigrationSource(ctx, to, cp.Generation); err != nil || source != from.ChatID {
		t.Fatalf("old destination for pending exports is missing: %d, %v", source, err)
	}
	if err := store.DeleteTelegramLink(ctx, from, cp.Generation); !errors.Is(err, delivery.ErrLinkChanged) {
		t.Fatalf("old chat could close the moved link: %v", err)
	}
	if err := store.DeleteTelegramLink(ctx, to, cp.Generation); err != nil {
		t.Fatalf("new chat could not close the moved link: %v", err)
	}
}
