package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func recapSettingRevision(revision int64) any {
	if revision == 0 {
		return bson.M{"$in": bson.A{int64(0), nil}}
	}
	return revision
}

func (s *Store) UpdateSessionRecapSetting(ctx context.Context, current session.Record, enabled bool) (session.Record, error) {
	unlock := s.lockRecap(current.ID)
	defer unlock()
	if err := s.checkMutation(); err != nil {
		return session.Record{}, err
	}
	filter := bson.M{"_id": current.ID, "owner_id": current.OwnerID, "launch_mode": session.LaunchHeadless,
		"status": bson.M{"$ne": session.StateDeleted}, "recap_setting_revision": recapSettingRevision(current.RecapSettingRevision)}
	var saved session.Record
	err := updateRecapSetting(ctx, s.lifecycleCollection(), filter, enabled, "view_revision", &saved)
	if err == nil {
		s.cancelRecapTarget(current.ID, "")
		s.cancelRecapHeaders(current.ID)
		return saved, nil
	}
	readback, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	saved, readErr := s.SessionByID(readback, current.ID)
	if readErr != nil || saved.OwnerID != current.OwnerID {
		return session.Record{}, err
	}
	if confirmedRecapSetting(err, saved.RecapEnabled, saved.RecapSettingRevision, current.RecapSettingRevision, enabled) {
		s.cancelRecapTarget(current.ID, "")
		s.cancelRecapHeaders(current.ID)
		return saved, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) && saved.RecapSettingRevision == current.RecapSettingRevision {
		return saved, err
	}
	return saved, recap.ErrRevisionConflict
}

func (s *Store) UpdateTerminalRecapSetting(ctx context.Context, current terminal.Record, enabled bool) (terminal.Record, error) {
	unlock := s.lockRecap(current.SessionID)
	defer unlock()
	if err := s.checkMutation(); err != nil {
		return terminal.Record{}, err
	}
	filter := bson.M{"_id": current.ID, "owner_id": current.OwnerID, "state": current.State,
		"generation": current.Generation, "runtime_incarnation": current.RuntimeIncarnation,
		"recap_setting_revision": recapSettingRevision(current.RecapSettingRevision)}
	var saved terminal.Record
	err := updateRecapSetting(ctx, s.database.Collection(TerminalsCollection), filter, enabled, "recap_revision", &saved)
	if err == nil {
		s.cancelRecapTarget(current.SessionID, current.ID)
		return saved, nil
	}
	readback, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	saved, readErr := s.TerminalByID(readback, current.ID)
	if readErr != nil || saved.OwnerID != current.OwnerID {
		return terminal.Record{}, err
	}
	if confirmedRecapSetting(err, saved.RecapEnabled, saved.RecapSettingRevision, current.RecapSettingRevision, enabled) {
		s.cancelRecapTarget(current.SessionID, current.ID)
		return saved, nil
	}
	if !errors.Is(err, mongo.ErrNoDocuments) && saved.RecapSettingRevision == current.RecapSettingRevision {
		return saved, err
	}
	return saved, recap.ErrRevisionConflict
}

func updateRecapSetting(ctx context.Context, collection *mongo.Collection, match bson.M, enabled bool, viewRevision string, result any) error {
	update := bson.M{
		"$set": bson.M{"recap_enabled": enabled},
		"$inc": bson.M{"recap_setting_revision": 1, viewRevision: 1},
	}
	return collection.FindOneAndUpdate(ctx, match, update, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(result)
}

func confirmedRecapSetting(err error, flag *bool, actual, expected int64, desired bool) bool {
	return !errors.Is(err, mongo.ErrNoDocuments) && actual == expected+1 && flag != nil && *flag == desired
}
