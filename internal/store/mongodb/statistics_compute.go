package mongodb

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func (s *Store) InsertCoarseResourceSample(ctx context.Context, snapshot appRuntime.ResourceSnapshot) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	document := struct {
		ID                          time.Time `bson:"_id"`
		appRuntime.ResourceSnapshot `bson:",inline"`
		ExpiresAt                   time.Time `bson:"expires_at"`
	}{snapshot.CapturedAt.UTC().Truncate(resources.CoarseCadence), snapshot, snapshot.CapturedAt.Add(resources.LongRetention)}
	_, err := s.database.Collection(CoarseResourceSamplesCollection).InsertOne(ctx, document)
	if mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}

func (s *Store) InsertStatisticsCompute(ctx context.Context, sample resources.ComputeSample, coarse bool) error {
	if err := s.checkMutation(); err != nil {
		return err
	}
	if coarse && !sample.Point.Usable() {
		return nil
	}
	keyTime, retention := sample.Point.At, resources.Retention
	if coarse {
		keyTime = keyTime.Truncate(resources.CoarseCadence)
		retention = resources.LongRetention
	}
	document := struct {
		ID                      string `bson:"_id"`
		Coarse                  bool   `bson:"coarse"`
		Usable                  bool   `bson:"usable,omitempty"`
		resources.ComputeSample `bson:",inline"`
		ExpiresAt               time.Time `bson:"expires_at"`
	}{strconv.FormatBool(coarse) + "/" + keyTime.Format(time.RFC3339Nano), coarse, coarse, sample, sample.Point.At.Add(retention)}
	collection := s.database.Collection(StatisticsComputeCollection)
	var err error
	if coarse {
		var previous resources.ComputePoint
		err = collection.FindOne(ctx, bson.M{"_id": document.ID}, options.FindOne().SetProjection(bson.M{"sandboxes": 0})).Decode(&previous)
		if err == nil && previous.Usable() {
			return nil
		}
		if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
			return err
		}
		// Older buckets lack the flag. Classify them using their measurements
		// above, and preserve the first usable replacement if writes race.
		filter := bson.M{"_id": document.ID, "usable": bson.M{"$ne": true}}
		_, err = collection.ReplaceOne(ctx, filter, document, options.Replace().SetUpsert(true))
	} else {
		_, err = collection.InsertOne(ctx, document)
	}
	if mongo.IsDuplicateKeyError(err) {
		return nil
	}
	return err
}

func (s *Store) LatestStatisticsCompute(ctx context.Context, from, to time.Time) (resources.ComputeSample, error) {
	var sample resources.ComputeSample
	err := s.database.Collection(StatisticsComputeCollection).FindOne(ctx, bson.M{
		"coarse": false, "captured_at": capturedBetween(from, to),
	}, options.FindOne().SetSort(bson.D{{Key: "captured_at", Value: -1}})).Decode(&sample)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = nil
	}
	return sample, err
}

func (s *Store) StatisticsIncarnations(ctx context.Context, ids []string) (map[string]string, error) {
	cursor, err := s.database.Collection(SessionsCollection).Find(ctx, bson.M{"_id": bson.M{"$in": ids}},
		options.Find().SetProjection(bson.M{"runtime_incarnation": 1}))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		ID          string `bson:"_id"`
		Incarnation string `bson:"runtime_incarnation"`
	}
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, err
	}
	result := make(map[string]string, len(rows))
	for _, row := range rows {
		result[row.ID] = row.Incarnation
	}
	return result, nil
}

func (s *Store) LatestResourceSample(ctx context.Context, from, to time.Time) (appRuntime.ResourceSnapshot, error) {
	var snapshot appRuntime.ResourceSnapshot
	err := s.database.Collection(ResourceSamplesCollection).FindOne(ctx, bson.M{
		"captured_at": capturedBetween(from, to),
	}, options.FindOne().SetSort(bson.D{{Key: "captured_at", Value: -1}})).Decode(&snapshot)
	if errors.Is(err, mongo.ErrNoDocuments) {
		err = nil
	}
	return snapshot, err
}

func (s *Store) StatisticsCompute(ctx context.Context, window resources.SeriesWindow, coarse bool, sandbox string) ([]resources.ComputePoint, error) {
	collection := ResourceSamplesCollection
	if coarse {
		collection = CoarseResourceSamplesCollection
	}
	projection := bson.M{
		"_id": 0, "captured_at": 1, "total_cpus": 1, "total_memory_bytes": 1,
		"running_containers_memory_bytes": 1, "running_containers_cpu_percent": 1,
	}
	canonical := bson.M{}
	for key, value := range projection {
		canonical[key] = value
	}
	canonical["cpu_coverage"], canonical["memory_coverage"] = 1, 1
	canonical["canonical"] = bson.M{"$literal": true}
	if !coarse {
		canonical["manager_generation"], canonical["collector_shutdown"] = 1, 1
	}
	if sandbox != "" {
		rows := sandboxOverlay("$sessions", "session_id", sandbox)
		projection["sandbox_vcpu"] = availableOverlay(rows, bson.M{"$divide": bson.A{bson.M{"$sum": "$$rows.cpu_percent"}, 100}})
		projection["sandbox_memory_bytes"] = availableOverlay(rows, bson.M{"$sum": "$$rows.memory_bytes"})
		for destination, field := range map[string]string{"sandbox_vcpu": "vcpu", "sandbox_memory_bytes": "memory_bytes", "sandbox_cpu_coverage": "cpu_coverage", "sandbox_memory_coverage": "memory_coverage"} {
			canonical[destination] = bson.M{"$getField": bson.M{"field": field, "input": bson.M{"$getField": bson.M{
				"field": bson.M{"$literal": sandbox}, "input": "$sandboxes",
			}}}}
		}
	}
	match := capturedBetween(window.From, window.To)
	unit := any("$captured_at")
	if coarse {
		unit = bson.M{"$dateTrunc": bson.M{"date": "$captured_at", "unit": "minute", "binSize": int(resources.CoarseCadence.Minutes())}}
	}
	query := statisticsSeriesQuery{
		collection: collection, match: bson.M{"captured_at": match},
		projection: projection,
		afterProjection: mongo.Pipeline{
			{{Key: "$unionWith", Value: bson.M{"coll": StatisticsComputeCollection, "pipeline": mongo.Pipeline{
				{{Key: "$match", Value: bson.M{"coarse": coarse, "captured_at": match}}},
				{{Key: "$project", Value: canonical}},
				{{Key: "$unset", Value: historyCoverageTimes()}},
			}}}},
			// Prefer the first observation in the old/new seam. A canonical
			// copy of the same observation adds coverage to the legacy one.
			{{Key: "$sort", Value: bson.D{{Key: "captured_at", Value: 1}, {Key: "canonical", Value: -1}, {Key: "collector_shutdown", Value: -1}}}},
			{{Key: "$group", Value: bson.M{"_id": unit, "point": bson.M{"$first": "$$ROOT"}}}},
			{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
			{{Key: "$replaceWith", Value: "$point"}},
		},
	}
	var points []resources.ComputePoint
	err := s.readStatisticsSeries(ctx, query, window, &points)
	return points, err
}

// Observation clocks are needed for the current readings. Dropping them from
// history keeps the full 30-day Workspace frame within its existing budget.
func historyCoverageTimes() bson.A {
	var fields bson.A
	for _, coverage := range []string{"cpu_coverage", "memory_coverage", "sandbox_cpu_coverage", "sandbox_memory_coverage"} {
		fields = append(fields, coverage+".oldest_observed_at", coverage+".latest_observed_at")
	}
	return fields
}
