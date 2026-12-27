//go:build integration

package mongodb

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/cryptoutil"
	"github.com/koltsovdev/pandbox/internal/installation"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func testChatPresentationRollback(t *testing.T) {
	ctx := t.Context()
	store, uri := providerMongoStore(t)
	id, err := store.InstallationID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const owner = "owner.with-$characters"
	cipher, err := cryptoutil.NewAEAD(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	vault, err := credentials.NewService(store, cipher)
	if err != nil {
		t.Fatal(err)
	}
	tg := credentials.TelegramConfig{BotID: 1099511627776, Username: "test_bot", BotToken: "1099511627776:test_secret_canary"}
	mm := credentials.MattermostConfig{BotID: "test-bot", BotToken: "fixture-token", ServerURL: "https://chat.example", PublicURL: "https://pandbox.example"}
	credentialsBefore := []struct {
		kind, name string
		config     any
	}{
		{credentials.TelegramKind, credentials.TelegramName, tg},
		{credentials.MattermostKind, credentials.MattermostName, mm},
	}
	for _, bot := range credentialsBefore {
		raw, err := json.Marshal(bot.config)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vault.Put(ctx, owner, bot.kind, bot.name, raw); err != nil {
			t.Fatal(err)
		}
	}

	const obsoleteField = "delivery_reactions"
	ownerPath := chatPresentationField + "." + pairSettingsKey(owner)
	installations := store.database.Collection(InstallationsCollection)
	if _, err := installations.UpdateOne(ctx, bson.M{"_id": "installation"}, bson.M{"$set": bson.M{
		ownerPath + ".telegram." + obsoleteField:   false,
		ownerPath + ".mattermost." + obsoleteField: true,
	}}); err != nil {
		t.Fatal(err)
	}
	telegramDefault := installation.ChatPresentation{ThinkingDetails: true, AuthorDisplay: installation.ChatAuthorLine}
	mattermostDefault := installation.ChatPresentation{ThinkingDetails: true, AuthorDisplay: installation.ChatAuthorAutomatic}
	for provider, want := range map[installation.ChatProvider]installation.ChatPresentation{
		installation.ChatTelegram: telegramDefault, installation.ChatMattermost: mattermostDefault,
	} {
		if got, err := store.LoadChatPresentation(ctx, owner, provider); err != nil || got != want {
			t.Fatalf("%s default: %+v, %v", provider, got, err)
		}
	}
	if _, err := store.SaveChatPresentation(ctx, owner, installation.ChatTelegram,
		installation.ChatPresentationPatch{AuthorDisplay: installation.ChatAuthorBot}); err != nil {
		t.Fatal(err)
	}
	noDetails := false
	tgSaved := installation.ChatPresentation{AuthorDisplay: installation.ChatAuthorBot}
	if got, err := store.SaveChatPresentation(ctx, owner, installation.ChatTelegram,
		installation.ChatPresentationPatch{ThinkingDetails: &noDetails}); err != nil || got != tgSaved {
		t.Fatalf("partial update lost the other preference: %+v, %v", got, err)
	}
	mmSaved := installation.ChatPresentation{ThinkingDetails: true, AuthorDisplay: installation.ChatAuthorLine}
	if got, err := store.SaveChatPresentation(ctx, owner, installation.ChatMattermost,
		installation.ChatPresentationPatch{AuthorDisplay: installation.ChatAuthorLine}); err != nil || got != mmSaved {
		t.Fatalf("Mattermost update: %+v, %v", got, err)
	}
	disabled := installation.ChatMessagePeer | installation.ChatMessageTools
	tgSaved.DisabledMessageSources = disabled
	if got, err := store.SaveChatPresentation(ctx, owner, installation.ChatTelegram,
		installation.ChatPresentationPatch{DisabledMessageSources: &disabled}); err != nil || got != tgSaved {
		t.Fatalf("filter update lost presentation: %+v, %v", got, err)
	}
	if got, err := store.LoadChatPresentation(ctx, owner, installation.ChatMattermost); err != nil || got != mmSaved {
		t.Fatalf("filter crossed provider scope: %+v, %v", got, err)
	}
	// The previous installation validator and owner setting writers use
	// this same schema and dotted updates. The previous credential decoder
	// sees exactly the old JSON and never reads the presentation document.
	validator := collectionValidators()[InstallationsCollection]
	if count, err := store.database.Collection(InstallationsCollection).CountDocuments(ctx, bson.M{"$nor": bson.A{validator}}); err != nil || count != 0 {
		t.Fatalf("previous installation validator: %d, %v", count, err)
	}
	reopened, err := Open(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close(context.Background()) })
	if got, err := reopened.InstallationID(ctx); err != nil || got != id {
		t.Fatalf("installation after rollback: %s, %v", got, err)
	}
	if _, err := reopened.SaveTheme(ctx, owner, 0, installation.LightTheme, ""); err != nil {
		t.Fatal(err)
	}
	document, err := reopened.database.Collection(InstallationsCollection).FindOne(ctx, bson.M{"_id": "installation"}).Raw()
	if err != nil {
		t.Fatal(err)
	}
	for provider, want := range map[string]bool{"telegram": false, "mattermost": true} {
		got, ok := document.Lookup(chatPresentationField, pairSettingsKey(owner), provider, obsoleteField).BooleanOK()
		if !ok || got != want {
			t.Fatalf("stored %s preference changed: value=%t, present=%t", provider, got, ok)
		}
	}
	oldVault, err := credentials.NewService(reopened, cipher)
	if err != nil {
		t.Fatal(err)
	}
	for _, bot := range credentialsBefore {
		want, _ := json.Marshal(bot.config)
		raw, err := oldVault.Get(ctx, owner, bot.kind, bot.name)
		if err != nil || !bytes.Equal(raw, want) {
			t.Fatalf("%s credential bytes changed: %v", bot.kind, err)
		}
	}
	raw, err := oldVault.Get(ctx, owner, credentials.TelegramKind, credentials.TelegramName)
	if compat, parseErr := credentials.ParseTelegramConfig(raw); err != nil || parseErr != nil || compat != tg {
		t.Fatalf("strict Telegram decoder failed: %v, %v", err, parseErr)
	}
	for provider, want := range map[installation.ChatProvider]installation.ChatPresentation{
		installation.ChatTelegram: tgSaved, installation.ChatMattermost: mmSaved,
	} {
		if got, err := reopened.LoadChatPresentation(ctx, owner, provider); err != nil || got != want {
			t.Fatalf("saved %s preference after old write: %+v, %v", provider, got, err)
		}
	}
	if got, err := reopened.LoadChatPresentation(ctx, "another-owner", installation.ChatTelegram); err != nil || got != telegramDefault {
		t.Fatalf("preference crossed owner scope: %+v, %v", got, err)
	}
	allVisible := installation.ChatMessageFilter(0)
	tgSaved.DisabledMessageSources = 0
	if got, err := reopened.SaveChatPresentation(ctx, owner, installation.ChatTelegram,
		installation.ChatPresentationPatch{DisabledMessageSources: &allVisible}); err != nil || got != tgSaved {
		t.Fatalf("re-enabling all messages did not restore defaults: %+v, %v", got, err)
	}
}
