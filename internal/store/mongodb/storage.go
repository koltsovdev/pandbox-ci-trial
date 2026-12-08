package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/storage"
	"github.com/koltsovdev/pandbox/internal/tools"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

var _ tools.StorageRepository = (*Store)(nil)
var _ storage.InventoryAPI = (*Store)(nil)
var _ storage.DatabaseAPI = (*Store)(nil)

// The storage document is the only one in its collection. It holds the
// request counters, the last successful snapshot and the last failure.
const storageDocumentID = "installation"

// RequestStorageMeasurement asks for one measurement. Requests made while a
// measurement runs stay pending for the next.
func (s *Store) RequestStorageMeasurement(ctx context.Context) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(StorageCollection).UpdateOne(ctx, bson.M{"_id": storageDocumentID}, bson.M{
		"$inc":         bson.M{"requested": int64(1)},
		"$setOnInsert": bson.M{"completed": int64(0)},
		"$currentDate": bson.M{"requested_at": true},
	}, options.UpdateOne().SetUpsert(true))
	return err
}

// StorageRequests returns the counters without the snapshot.
func (s *Store) StorageRequests(ctx context.Context) (storage.State, error) {
	var doc storage.State
	err := s.database.Collection(StorageCollection).FindOne(ctx, bson.M{"_id": storageDocumentID}, options.FindOne().SetProjection(bson.M{"requested": 1, "completed": 1})).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return storage.State{}, nil
	}
	return doc, err
}

// RecordStorageSnapshot stores a successful measurement that answers every
// request up to its revision. An older snapshot never replaces a newer one.
func (s *Store) RecordStorageSnapshot(ctx context.Context, snapshot storage.Snapshot) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	for {
		state, found, err := s.StatisticsStorageState(ctx)
		if err != nil || !found {
			return err
		}
		filter := bson.M{"_id": storageDocumentID, "snapshot": bson.M{"$exists": false}}
		if previous := state.Snapshot; previous != nil {
			if previous.Revision > snapshot.Revision || previous.Revision == snapshot.Revision && previous.ObservedAt.After(snapshot.ObservedAt) {
				return nil
			}
			delete(filter, "snapshot")
			filter["snapshot.revision"] = previous.Revision
			filter["snapshot.observed_at"] = previous.ObservedAt
		}
		set := bson.M{"snapshot": snapshot}
		incoming := snapshot.Accounting()
		previous := state.Snapshot.Accounting()
		if best := storage.LatestAccounting(snapshot.Engine.ID, incoming, previous, state.DiskAccounting); best != nil {
			set["disk_accounting"] = best
		} else if state.DiskAccounting == nil && previous != nil {
			// Preserve a usable pre-upgrade snapshot even if this attempt
			// was captured on another Engine. The reader matches Engine IDs.
			set["disk_accounting"] = previous
		}
		result, err := s.database.Collection(StorageCollection).UpdateOne(ctx, filter, bson.M{
			"$set":   set,
			"$max":   bson.M{"completed": snapshot.Revision},
			"$unset": bson.M{"failure": ""},
		})
		if err != nil || result.MatchedCount > 0 {
			return err
		}
	}
}

func (s *Store) SetStorageSchedule(ctx context.Context, schedule storage.MeasurementSchedule) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(StorageCollection).UpdateOne(ctx, bson.M{"_id": storageDocumentID}, bson.M{"$set": bson.M{"measurement_schedule": schedule}})
	return err
}

// RecordStorageFailure answers the requests up to revision without a
// snapshot. The previous snapshot stays and reads as stale.
func (s *Store) RecordStorageFailure(ctx context.Context, revision int64, reason string) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	_, err := s.database.Collection(StorageCollection).UpdateOne(ctx, bson.M{"_id": storageDocumentID}, bson.M{
		"$set": bson.M{"failure": storage.Failure{Revision: revision, Reason: reason, At: time.Now().UTC()}},
		"$max": bson.M{"completed": revision},
	})
	return err
}

// StorageState returns the stored measurement state; found is false before
// the first request.
func (s *Store) StorageState(ctx context.Context) (storage.State, bool, error) {
	return s.readStorageState(ctx, nil)
}

func (s *Store) StatisticsStorageState(ctx context.Context) (storage.State, bool, error) {
	return s.readStorageState(ctx, bson.M{
		"requested": 1, "completed": 1, "failure": 1, "disk_accounting": 1, "requested_at": 1, "measurement_schedule": 1,
		"snapshot.revision": 1, "snapshot.observed_at": 1, "snapshot.engine": 1,
		"snapshot.categories": 1, "snapshot.sources": 1, "snapshot.images": 1, "snapshot.disk_usage": 1,
	})
}

func (s *Store) StatisticsStorageVersion(ctx context.Context) (storage.StatisticsVersion, error) {
	doc, _, err := s.readStorageState(ctx, bson.M{
		"requested": 1, "completed": 1, "requested_at": 1, "measurement_schedule": 1,
		"snapshot.observed_at": 1, "disk_accounting.observed_at": 1, "failure.at": 1,
	})
	version := storage.StatisticsVersion{Requested: doc.Requested, Completed: doc.Completed, RequestedAt: doc.RequestedAt}
	if doc.Snapshot != nil {
		version.SnapshotAt = doc.Snapshot.ObservedAt
	}
	if doc.DiskAccounting != nil {
		version.AccountingAt = doc.DiskAccounting.ObservedAt
	}
	if doc.Failure != nil {
		version.FailureAt = doc.Failure.At
	}
	if doc.Schedule != nil {
		version.Schedule = *doc.Schedule
	}
	return version, err
}

func (s *Store) readStorageState(ctx context.Context, projection bson.M) (storage.State, bool, error) {
	var doc storage.State
	options := options.FindOne()
	if projection != nil {
		options.SetProjection(projection)
	}
	err := s.database.Collection(StorageCollection).FindOne(ctx, bson.M{"_id": storageDocumentID}, options).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return storage.State{}, false, nil
	}
	return doc, err == nil, err
}

// LiveSessionIDs lists the sandboxes that are not deleted.
func (s *Store) LiveSessionIDs(ctx context.Context) (map[string]bool, error) {
	ids, err := s.database.Collection(SessionsCollection).Distinct(ctx, "_id", bson.M{"status": bson.M{"$ne": string(session.StateDeleted)}}).Raw()
	if err != nil {
		return nil, err
	}
	values, err := ids.Values()
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(values))
	for _, v := range values {
		if id, ok := v.StringValueOK(); ok {
			live[id] = true
		}
	}
	return live, nil
}

// PreparedImageIDs lists the images of V1's artifacts that are ready or
// whose removal is not confirmed yet.
func (s *Store) PreparedImageIDs(ctx context.Context) (map[string]bool, error) {
	cursor, err := s.database.Collection(ToolArtifactsCollection).Find(ctx, bson.M{"$or": bson.A{
		bson.M{"local_image.image_id": bson.M{"$exists": true}},
		bson.M{"eviction.phase": tools.EvictionRemoving},
	}}, options.Find().SetProjection(bson.M{"local_image.image_id": 1, "eviction.local_image.image_id": 1, "eviction.phase": 1}))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Local *struct {
			ImageID string `bson:"image_id"`
		} `bson:"local_image"`
		Eviction *struct {
			Phase string `bson:"phase"`
			Local struct {
				ImageID string `bson:"image_id"`
			} `bson:"local_image"`
		} `bson:"eviction"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	prepared := map[string]bool{}
	for _, row := range rows {
		if row.Local != nil && row.Local.ImageID != "" {
			prepared[row.Local.ImageID] = true
		}
		if row.Eviction != nil && row.Eviction.Phase == tools.EvictionRemoving && row.Eviction.Local.ImageID != "" {
			prepared[row.Eviction.Local.ImageID] = true
		}
	}
	return prepared, nil
}

// DatabaseStatistics reads the database's own statistics. The command reads
// metadata; it does not scan documents.
func (s *Store) DatabaseStatistics(ctx context.Context) (storage.DatabaseStats, error) {
	var stats struct {
		DataSize    float64 `bson:"dataSize"`
		StorageSize float64 `bson:"storageSize"`
		IndexSize   float64 `bson:"indexSize"`
		FSUsedSize  float64 `bson:"fsUsedSize"`
		FSTotalSize float64 `bson:"fsTotalSize"`
	}
	if err := s.database.RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}, {Key: "scale", Value: 1}}).Decode(&stats); err != nil {
		return storage.DatabaseStats{}, err
	}
	return storage.DatabaseStats{DataBytes: int64(stats.DataSize), StorageBytes: int64(stats.StorageSize), IndexBytes: int64(stats.IndexSize), FSUsedBytes: int64(stats.FSUsedSize), FSTotalBytes: int64(stats.FSTotalSize)}, nil
}

// CompanionProjects returns the compose projects the owner declared.
func (s *Store) CompanionProjects(ctx context.Context) ([]string, error) {
	doc, _, err := s.StorageState(ctx)
	return doc.Settings.CompanionProjects, err
}

// UpdateStorageSettings replaces the settings when the stored revision is
// the expected one. The last snapshot was attributed under the old settings,
// so it reads as stale, and a measurement under the new ones is requested.
func (s *Store) UpdateStorageSettings(ctx context.Context, expected int64, settings storage.Settings) (storage.Settings, error) {
	if err := s.checkMutation(); err != nil {
		return storage.Settings{}, err
	}
	settings.Revision = expected + 1
	filter := bson.M{"_id": storageDocumentID, "$or": bson.A{bson.M{"settings.revision": expected}}}
	if expected == 0 {
		filter["$or"] = bson.A{bson.M{"settings.revision": expected}, bson.M{"settings": bson.M{"$exists": false}}}
	}
	result, err := s.database.Collection(StorageCollection).UpdateOne(ctx, filter, bson.M{
		"$set":         bson.M{"settings": settings},
		"$inc":         bson.M{"requested": int64(1)},
		"$setOnInsert": bson.M{"completed": int64(0)},
	}, options.UpdateOne().SetUpsert(expected == 0))
	if mongo.IsDuplicateKeyError(err) || err == nil && result.MatchedCount == 0 && result.UpsertedCount == 0 {
		return storage.Settings{}, storage.ErrSettingsConflict
	}
	return settings, err
}

// manualRemovalVisible keeps a finished manual removal on the page for a
// while after it was recorded.
const manualRemovalVisible = 7 * 24 * time.Hour

// StorageImages lists V1's ready images and its recent manual removals in
// build key order, after the cursor.
func (s *Store) StorageImages(ctx context.Context, after string, limit int) ([]storage.ImageRecord, error) {
	filter := bson.M{"$or": bson.A{
		bson.M{"status": tools.ArtifactReady, "local_image.image_id": bson.M{"$exists": true}},
		bson.M{"eviction.reason": "manual", "eviction.started_at": bson.M{"$gte": time.Now().Add(-manualRemovalVisible)}},
	}}
	if after != "" {
		filter["_id"] = bson.M{"$gt": after}
	}
	cursor, err := s.retentionCollection(ToolArtifactsCollection).Find(ctx, filter, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit)).SetProjection(retentionProjection))
	if err != nil {
		return nil, err
	}
	var artifacts []tools.Artifact
	if err := cursor.All(ctx, &artifacts); err != nil {
		return nil, err
	}
	profiles, err := s.profileNamesByBuildKey(ctx)
	if err != nil {
		return nil, err
	}
	records := make([]storage.ImageRecord, 0, len(artifacts))
	for _, a := range artifacts {
		records = append(records, imageRecord(a, profiles[a.BuildKey]))
	}
	return records, nil
}

func imageRecord(a tools.Artifact, profiles []string) storage.ImageRecord {
	kind := a.Kind
	if kind == "" {
		kind = "tool"
	}
	r := storage.ImageRecord{BuildKey: a.BuildKey, Kind: kind, Tool: a.Tool, Version: a.Version, Profiles: profiles, Generation: a.Generation, ImageID: a.LocalImage.ImageID}
	if a.Status == tools.ArtifactReady {
		r.State = storage.ImageReady
		if h := a.RetentionHold; h != nil && h.Generation == a.Generation {
			r.Hold = &storage.Hold{Reason: h.Reason, ObservedAt: h.ObservedAt}
		}
		if m := a.ManualEviction; m != nil && m.Generation == a.Generation {
			r.Request = &storage.RemovalRequest{State: m.State, Reason: m.Reason, RequestedAt: m.RequestedAt, DecidedAt: m.DecidedAt}
		}
		return r
	}
	e := a.Eviction
	if e == nil {
		r.State = storage.ImageRemoving
		return r
	}
	r.ImageID = e.LocalImage.ImageID
	r.Removal = &storage.Removal{Reason: e.Reason, StartedAt: e.StartedAt, RemovedAt: e.EvictedAt, Failure: a.CleanupFailure}
	switch {
	case e.Phase == tools.EvictionEvicted && e.Generation == a.Generation:
		r.State = storage.ImageRemoved
	case a.CleanupBlocked:
		r.State = storage.ImageRemovalBlocked
	default:
		r.State = storage.ImageRemoving
	}
	return r
}

// profileNamesByBuildKey names the active profiles whose desired or ready
// workspace image is each build key.
func (s *Store) profileNamesByBuildKey(ctx context.Context) (map[string][]string, error) {
	cursor, err := s.database.Collection(EnvironmentProfilesCollection).Find(ctx, bson.M{"status": bson.M{"$ne": "archived"}}, options.Find().SetProjection(bson.M{"name": 1, "desired.workspace_build_key": 1, "ready.workspace_build_key": 1}))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Name    string `bson:"name"`
		Desired *struct {
			Key string `bson:"workspace_build_key"`
		} `bson:"desired"`
		Ready *struct {
			Key string `bson:"workspace_build_key"`
		} `bson:"ready"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	names := map[string][]string{}
	for _, row := range rows {
		keys := map[string]bool{}
		if row.Desired != nil && row.Desired.Key != "" {
			keys[row.Desired.Key] = true
		}
		if row.Ready != nil && row.Ready.Key != "" {
			keys[row.Ready.Key] = true
		}
		for key := range keys {
			names[key] = append(names[key], row.Name)
		}
	}
	return names, nil
}

var _ storage.Repository = (*Store)(nil)
