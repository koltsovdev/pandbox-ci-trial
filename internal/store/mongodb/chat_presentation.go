package mongodb

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const chatPresentationField = "chat_presentation"

type chatPresentationDocument map[installation.ChatProvider]installation.ChatPresentationPatch

func (s *Store) LoadChatPresentation(ctx context.Context, owner string, provider installation.ChatProvider) (installation.ChatPresentation, error) {
	if owner == "" || !validChatProvider(provider) {
		return installation.ChatPresentation{}, installation.ErrInvalidChatPresentation
	}
	prefs, _, err := loadOwnerInstallationSetting[chatPresentationDocument](ctx, s, chatPresentationField, owner)
	return prefs[provider].Effective(provider), err
}

func (s *Store) SaveChatPresentation(ctx context.Context, owner string, provider installation.ChatProvider, patch installation.ChatPresentationPatch) (installation.ChatPresentation, error) {
	if err := s.checkMutation(); err != nil {
		return installation.ChatPresentation{}, err
	}
	if owner == "" || !patch.ValidFor(provider) {
		return installation.ChatPresentation{}, installation.ErrInvalidChatPresentation
	}
	key := pairSettingsKey(owner)
	path := chatPresentationField + "." + key + "." + string(provider)
	values := bson.M{}
	if patch.ThinkingDetails != nil {
		values[path+".thinking_details"] = *patch.ThinkingDetails
	}
	if patch.AuthorDisplay != "" {
		values[path+".author_display"] = patch.AuthorDisplay
	}
	if patch.DisabledMessageSources != nil {
		values[path+".disabled_message_sources"] = *patch.DisabledMessageSources
	}
	projection := options.FindOneAndUpdate().SetProjection(bson.M{path: 1, "_id": 0}).SetReturnDocument(options.After)
	var document map[string]map[string]chatPresentationDocument
	err := s.database.Collection(InstallationsCollection).FindOneAndUpdate(ctx,
		bson.M{"_id": "installation"}, bson.M{"$set": values}, projection).Decode(&document)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		err = &writeoutcome.UnconfirmedError{Err: err}
	}
	return document[chatPresentationField][key][provider].Effective(provider), err
}

func validChatProvider(provider installation.ChatProvider) bool {
	return provider == installation.ChatTelegram || provider == installation.ChatMattermost
}
