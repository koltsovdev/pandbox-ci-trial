package mongodb

import (
	"context"
	"errors"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	CoarseResourceSamplesCollection = "resource_samples_coarse"
	StatisticsComputeCollection     = "statistics_compute_samples"
	StatisticsDiskCollection        = "statistics_disk_samples"
)

var _ resources.StatisticsRepository = (*Store)(nil)
var _ resources.DiskRepository = (*Store)(nil)

func (s *Store) InsertStatisticsDisk(ctx context.Context, observation resources.DiskObservation) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	document := struct {
		resources.DiskObservation `bson:",inline"`
		ExpiresAt                 time.Time `bson:"expires_at"`
	}{observation, observation.At.Add(resources.LongRetention)}
	_, err := s.database.Collection(StatisticsDiskCollection).InsertOne(ctx, document)
	return err
}

func (s *Store) StatisticsSandboxIDs(ctx context.Context, owner string) ([]string, error) {
	filter := bson.M{"owner_id": owner, "status": bson.M{"$nin": bson.A{session.StateDeleted, session.StateDeleting}}}
	var ids []string
	err := s.database.Collection(SessionsCollection).Distinct(ctx, "_id", filter).Decode(&ids)
	return ids, err
}

func (s *Store) LatestStatisticsDisk(ctx context.Context, stream resources.DiskStream, from, to time.Time) (resources.DiskObservation, time.Time, error) {
	collection := s.database.Collection(StatisticsDiskCollection)
	sort := bson.D{{Key: "captured_at", Value: -1}}
	var latest resources.DiskObservation
	err := collection.FindOne(ctx, bson.M{
		"stream": stream, "failed": false, "captured_at": capturedBetween(from, to),
	}, options.FindOne().SetSort(sort)).Decode(&latest)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		return latest, time.Time{}, err
	}
	var failure resources.DiskObservation
	err = collection.FindOne(ctx, bson.M{
		"stream": stream, "failed": true, "captured_at": capturedBetween(maxTime(from, latest.At), to),
	}, options.FindOne().SetSort(sort).SetProjection(bson.M{"captured_at": 1})).Decode(&failure)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = nil
	}
	return latest, failure.At, err
}

func (s *Store) StatisticsDiskVersion(ctx context.Context) ([2]time.Time, error) {
	var versions [2]time.Time
	collection := s.database.Collection(StatisticsDiskCollection)
	for i, stream := range [...]resources.DiskStream{resources.FilesystemStream, resources.SandboxDiskStream} {
		var latest resources.DiskObservation
		err := collection.FindOne(ctx, bson.M{"stream": stream}, options.FindOne().
			SetSort(bson.D{{Key: "captured_at", Value: -1}}).SetProjection(bson.M{"_id": 0, "captured_at": 1})).Decode(&latest)
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return versions, err
		}
		versions[i] = latest.At
	}
	return versions, nil
}

func (s *Store) StatisticsDisk(ctx context.Context, window resources.SeriesWindow, stream resources.DiskStream, sandbox string) ([]resources.DiskPoint, error) {
	projection := bson.M{"_id": 0, "captured_at": 1}
	if stream == resources.SandboxDiskStream {
		projection["sandbox"] = bson.M{"$first": sandboxOverlay("$sandboxes", "sandbox_id", sandbox)}
	} else {
		projection["filesystem"] = 1
	}
	query := statisticsSeriesQuery{
		collection: StatisticsDiskCollection,
		match:      bson.M{"stream": stream, "failed": false, "captured_at": capturedBetween(window.From, window.To)},
		projection: projection,
	}
	var points []resources.DiskPoint
	err := s.readStatisticsSeries(ctx, query, window, &points)
	return points, err
}

func capturedBetween(from, to time.Time) bson.M {
	return bson.M{"$gte": from, "$lte": to}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func sandboxOverlay(input, field, sandbox string) bson.M {
	return bson.M{"$filter": bson.M{
		"input": bson.M{"$ifNull": bson.A{input, bson.A{}}}, "as": "row",
		"cond": bson.M{"$eq": bson.A{"$$row." + field, bson.M{"$literal": sandbox}}},
	}}
}

func availableOverlay(rows, value bson.M) bson.M {
	return bson.M{"$let": bson.M{
		"vars": bson.M{"rows": rows},
		"in":   bson.M{"$cond": bson.A{bson.M{"$gt": bson.A{bson.M{"$size": "$$rows"}, 0}}, value, nil}},
	}}
}

type statisticsSeriesQuery struct {
	collection      string
	match           bson.M
	projection      bson.M
	afterProjection mongo.Pipeline
}

// Only the first real observation in each time bin goes over the wire.
// Project before binning so only requested fields are retained while Mongo
// groups observations. Empty bins stay absent.
func (s *Store) readStatisticsSeries(ctx context.Context, query statisticsSeriesQuery, window resources.SeriesWindow, dest any) error {
	pipeline := mongo.Pipeline{
		{{Key: "$match", Value: query.match}},
		{{Key: "$sort", Value: bson.D{{Key: "captured_at", Value: 1}}}},
		{{Key: "$project", Value: query.projection}},
	}
	pipeline = append(pipeline, query.afterProjection...)
	if window.Step > window.Cadence {
		bin := bson.M{"$floor": bson.M{"$divide": bson.A{
			bson.M{"$subtract": bson.A{"$captured_at", window.From}},
			(window.Step + time.Millisecond - 1).Milliseconds(),
		}}}
		pipeline = append(pipeline,
			bson.D{{Key: "$group", Value: bson.M{"_id": bin, "point": bson.M{"$first": "$$ROOT"}}}},
			bson.D{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
			bson.D{{Key: "$replaceWith", Value: "$point"}},
		)
	}
	pipeline = append(pipeline, bson.D{{Key: "$limit", Value: resources.MaxGraphPoints}})
	cursor, err := s.database.Collection(query.collection).Aggregate(ctx, pipeline)
	if err != nil {
		return err
	}
	return cursor.All(ctx, dest)
}
