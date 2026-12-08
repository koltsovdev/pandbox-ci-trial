//go:build integration

package mongodb

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestStatisticsLegacyResourceRollback(t *testing.T) {
	mongoURI := os.Getenv("MONGO_TEST_URI")
	if mongoURI == "" {
		if os.Getenv("REQUIRE_MONGO") == "1" {
			t.Fatal("MONGO_TEST_URI is required")
		}
		t.Skip("MONGO_TEST_URI is not set")
	}
	uri, db := isolatedIntegrationURI(t, mongoURI)
	t.Cleanup(func() { dropIntegrationDatabase(t, uri, db) })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	connect := func() *Store {
		t.Helper()
		store, err := Connect(ctx, uri)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}

	// Legacy resource_samples schema and indexes, from 3db0754d. Recreate
	// only this contract, as an old manager would ignore the new collections.
	legacy := bson.M{"$jsonSchema": bson.M{
		"bsonType": "object",
		"required": bson.A{"captured_at", "total_cpus", "total_memory_bytes", "running_containers_memory_bytes", "running_containers_cpu_percent", "running_sessions", "sessions", "expires_at"},
		"properties": bson.M{
			"captured_at": bson.M{"bsonType": "date"}, "expires_at": bson.M{"bsonType": "date"},
			"total_cpus":                      bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"total_memory_bytes":              bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"running_containers_memory_bytes": bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"running_containers_cpu_percent":  bson.M{"bsonType": bson.A{"double", "int", "long"}, "minimum": 0},
			"running_sessions":                bson.M{"bsonType": bson.A{"int", "long"}, "minimum": 0},
			"sessions":                        bson.M{"bsonType": "array"},
		},
	}}
	initLegacyIndexes := func(store *Store) {
		t.Helper()
		indexes := []mongo.IndexModel{
			{Keys: bson.D{{Key: "captured_at", Value: 1}}, Options: options.Index().SetName("captured_at")},
			{Keys: bson.D{{Key: "expires_at", Value: 1}}, Options: options.Index().SetName("expires_at_ttl").SetExpireAfterSeconds(0)},
		}
		if _, err := store.database.Collection(ResourceSamplesCollection).Indexes().CreateMany(ctx, indexes); err != nil {
			t.Fatal(err)
		}
	}
	old := connect()
	if err := old.database.CreateCollection(ctx, ResourceSamplesCollection, options.CreateCollection().SetValidator(legacy)); err != nil {
		t.Fatal(err)
	}
	initLegacyIndexes(old)
	clock := time.Now().UTC().Truncate(5 * time.Minute).Add(4 * time.Minute)
	coarseAt := clock.Truncate(5 * time.Minute).Add(10 * time.Second)
	oldSample := func(store *Store, at time.Time) {
		t.Helper()
		doc := bson.M{"captured_at": at, "expires_at": at.Add(24 * time.Hour), "total_cpus": 8,
			"total_memory_bytes": 32 << 30, "running_containers_memory_bytes": 1000, "running_containers_cpu_percent": 10,
			"running_sessions": 0, "sessions": bson.A{}}
		if _, err := store.database.Collection(ResourceSamplesCollection).InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}
	oldSample(old, clock.Add(-24*time.Hour-time.Second))
	oldSample(old, coarseAt.Add(-time.Minute))
	if err := old.Close(ctx); err != nil {
		t.Fatal(err)
	}

	current := connect()
	if err := current.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	containers := []appRuntime.SessionResources{
		{SessionID: "selected", CPUPercent: 120, MemoryBytes: 100},
		{SessionID: "other", CPUPercent: 900, MemoryBytes: 500},
		{SessionID: "selected", CPUPercent: 30, MemoryBytes: 200},
	}
	for index := range 2 {
		sample := appRuntime.ResourceSnapshot{CapturedAt: coarseAt.Add(time.Duration(index) * time.Minute), TotalCPUs: 8, Sessions: containers, RunningContainersCPUPercent: float64(31 + index)}
		if err := current.InsertResourceSample(ctx, sample, sample.CapturedAt.Add(resources.Retention)); err != nil {
			t.Fatal(err)
		}
		if err := current.InsertCoarseResourceSample(ctx, sample); err != nil {
			t.Fatal(err)
		}
	}
	partialAt := coarseAt.Add(2 * time.Minute)
	oldest, latest := partialAt.Add(-39*time.Second), partialAt.Add(-time.Second)
	memoryCoverage := &resources.MetricCoverage{Known: 1, Expected: 2, OldestObservedAt: oldest, LatestObservedAt: latest}
	partial := resources.ComputeSample{
		Point: resources.ComputePoint{At: partialAt, CPUs: 8, MemoryTotal: 3200, MemoryBytes: new(uint64),
			CPUCoverage: &resources.MetricCoverage{Expected: 2}, MemoryCoverage: memoryCoverage},
		Sandboxes: map[string]*resources.SandboxCompute{
			"selected": {MemoryBytes: new(uint64), CPUCoverage: &resources.MetricCoverage{Expected: 1}, MemoryCoverage: &resources.MetricCoverage{Known: 1, Expected: 1}},
		},
	}
	if err := current.InsertStatisticsCompute(ctx, partial, false); err != nil {
		t.Fatal(err)
	}
	currentCompute, err := current.LatestStatisticsCompute(ctx, partialAt, clock)
	if coverage := currentCompute.Point.MemoryCoverage; err != nil || coverage == nil || !coverage.OldestObservedAt.Equal(oldest) || !coverage.LatestObservedAt.Equal(latest) {
		t.Fatalf("current coverage = %+v, %v", coverage, err)
	}
	for i := range 2 {
		partial.Point.At = partialAt.Add(time.Duration(i) * time.Minute)
		if err := current.InsertStatisticsCompute(ctx, partial, true); err != nil {
			t.Fatal(err)
		}
	}
	statsWindow := resources.GraphWindow(clock.Add(-24*time.Hour), clock, resources.MinuteCadence)
	minutes, err := current.StatisticsCompute(ctx, statsWindow, false, "selected")
	if err != nil || len(minutes) != 4 || minutes[0].SandboxVCPU != nil || minutes[1].SandboxVCPU == nil || *minutes[1].SandboxVCPU != 1.5 || minutes[1].SandboxMemory == nil || *minutes[1].SandboxMemory != 300 {
		t.Fatalf("minute points = %+v, %v", minutes, err)
	}
	if p := minutes[3]; !p.At.Equal(partialAt) || p.CPUPercent != nil || p.MemoryBytes == nil || *p.MemoryBytes != 0 ||
		p.SandboxVCPU != nil || p.SandboxMemory == nil || *p.SandboxMemory != 0 || p.SandboxCPUCoverage == nil || p.SandboxCPUCoverage.Expected != 1 ||
		p.MemoryCoverage == nil || p.MemoryCoverage.Known != 1 || !p.MemoryCoverage.OldestObservedAt.IsZero() || !p.MemoryCoverage.LatestObservedAt.IsZero() {
		t.Fatalf("partial point projection = %+v", p)
	}
	coarse, err := current.StatisticsCompute(ctx, statsWindow, true, "selected")
	if err != nil || len(coarse) != 1 || coarse[0].CPUPercent == nil || *coarse[0].CPUPercent != 31 || !coarse[0].At.Equal(coarseAt) {
		t.Fatalf("coarse points = %+v, %v", coarse, err)
	}
	if err := current.Close(ctx); err != nil {
		t.Fatal(err)
	}

	rollback := connect()
	defer rollback.Close(ctx)
	validation, err := rollback.currentValidators(ctx)
	if err != nil || !validation[ResourceSamplesCollection].enforces(legacy) {
		t.Fatalf("legacy validation changed: %v", err)
	}
	if err := rollback.database.RunCommand(ctx, bson.D{{Key: "collMod", Value: ResourceSamplesCollection}, {Key: "validator", Value: legacy}}).Err(); err != nil {
		t.Fatal(err)
	}
	initLegacyIndexes(rollback)
	oldSample(rollback, clock.Add(-time.Second))
	minuteCollection := rollback.database.Collection(ResourceSamplesCollection)
	legacyPoints, err := rollback.ListResourceSamples(ctx, clock.Add(-24*time.Hour))
	if err != nil || len(legacyPoints) != 4 {
		t.Fatalf("legacy samples after rollback = %+v, %v", legacyPoints, err)
	}
	for _, point := range legacyPoints {
		checkStatisticsExpiry(t, ctx, rollback, ResourceSamplesCollection, point.CapturedAt, 24*time.Hour)
	}
	checkStatisticsExpiry(t, ctx, rollback, CoarseResourceSamplesCollection, coarseAt, 30*24*time.Hour)
	canonical := rollback.database.Collection(StatisticsComputeCollection)
	checkStatisticsExpiry(t, ctx, rollback, StatisticsComputeCollection, partialAt, resources.Retention)
	if count, err := canonical.CountDocuments(ctx, bson.M{"coarse": true}); err != nil || count != 0 {
		t.Fatalf("partial points created %d coarse buckets, %v", count, err)
	}
	count, err := rollback.database.Collection(CoarseResourceSamplesCollection).CountDocuments(ctx, bson.M{})
	if err != nil || count != 1 {
		t.Fatalf("coarse count after rollback = %d, %v", count, err)
	}
	indexes, err := minuteCollection.Indexes().ListSpecifications(ctx)
	if err != nil || len(indexes) != 3 {
		t.Fatalf("legacy indexes = %+v, %v", indexes, err)
	}
	assertIndexContract(t, ctx, rollback.database)
	t.Run("collector observations across the restart", func(t *testing.T) {
		assertCollectorHistory(t, ctx, rollback, clock.Add(10*time.Minute).Truncate(resources.CoarseCadence))
	})
}

func assertCollectorHistory(t *testing.T, ctx context.Context, store *Store, base time.Time) {
	t.Helper()
	ram, cpu := uint64(1024), 5.0
	last := base.Add(59 * time.Second)
	lowCoverage := &resources.MetricCoverage{Known: 59, Expected: 72}
	usableCoverage := &resources.MetricCoverage{Known: 72, Expected: 74}
	startup := resources.ComputePoint{At: base.Add(12 * time.Second), MemoryBytes: &ram, CPUPercent: &cpu,
		MemoryCoverage: lowCoverage, CPUCoverage: lowCoverage, ManagerGeneration: 40}
	// An older Manager could insert both partial sums in the coarse bucket.
	if _, err := store.database.Collection(StatisticsComputeCollection).InsertOne(ctx, struct {
		ID                     string `bson:"_id"`
		Coarse                 bool   `bson:"coarse"`
		resources.ComputePoint `bson:",inline"`
		ExpiresAt              time.Time `bson:"expires_at"`
	}{"true/" + base.Format(time.RFC3339Nano), true, startup, startup.At.Add(resources.LongRetention)}); err != nil {
		t.Fatal(err)
	}
	points := []resources.ComputePoint{
		startup,
		{At: last, MemoryBytes: &ram, CPUPercent: &cpu, MemoryCoverage: usableCoverage, CPUCoverage: usableCoverage, ManagerGeneration: 40},
		{At: last.Add(time.Microsecond), MemoryBytes: &ram, CPUPercent: &cpu, ManagerGeneration: 40, CollectorShutdown: true},
		{At: base.Add(67 * time.Second), MemoryBytes: &ram, CPUPercent: &cpu, ManagerGeneration: 41},
	}
	for _, point := range points {
		for _, coarse := range []bool{false, true} {
			if err := store.InsertStatisticsCompute(ctx, resources.ComputeSample{Point: point}, coarse); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Matching timestamps retain the final observation, while the same minute
	// can contain other real readings.
	window := resources.GraphWindow(base, base.Add(2*time.Minute), resources.MinuteCadence)
	fine, err := store.StatisticsCompute(ctx, window, false, "")
	if err != nil || len(fine) != 3 || fine[0].Usable() || fine[0].CPUPercent == nil || !fine[1].At.Equal(last) ||
		!fine[1].CollectorShutdown || fine[1].ManagerGeneration != 40 || fine[2].ManagerGeneration != 41 {
		t.Fatalf("unexpected restart observations: %+v, %v", fine, err)
	}
	window = resources.GraphWindow(base, base.Add(2*time.Minute), resources.CoarseCadence)
	coarse, err := store.StatisticsCompute(ctx, window, true, "")
	if err != nil || len(coarse) != 1 || !coarse[0].At.Equal(last) || !coarse[0].Usable() ||
		coarse[0].CPUCoverage == nil || coarse[0].CPUCoverage.Known != 72 {
		t.Fatalf("coarse bucket did not retain the first usable observation: %+v, %v", coarse, err)
	}
	var row struct {
		ExpiresAt time.Time `bson:"expires_at"`
	}
	if err := store.database.Collection(StatisticsComputeCollection).FindOne(ctx, bson.M{"coarse": true, "captured_at": last}).Decode(&row); err != nil ||
		!row.ExpiresAt.Equal(last.Add(resources.LongRetention)) {
		t.Fatalf("usable coarse observation expiry = %v, %v", row.ExpiresAt, err)
	}
}

func checkStatisticsExpiry(t *testing.T, ctx context.Context, store *Store, collection string, captured time.Time, retention time.Duration) {
	t.Helper()
	var row struct {
		ExpiresAt time.Time `bson:"expires_at"`
	}
	err := store.database.Collection(collection).FindOne(ctx, bson.M{"captured_at": captured}).Decode(&row)
	if err != nil || !row.ExpiresAt.Equal(captured.Add(retention)) {
		t.Fatalf("%s expiry = %s, %v", collection, row.ExpiresAt, err)
	}
}

func TestStatisticsMongoHistoryCapAndDiskStreams(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	to := time.Now().UTC().Truncate(time.Second)
	from := to.Add(-resources.LongRetention)
	window := resources.GraphWindow(from, to, resources.CoarseCadence)
	var observations []any
	const gapBegin = 200
	const gapEnd = 500
	for index := 0; index < int(resources.LongRetention/resources.CoarseCadence); index++ {
		if index >= gapBegin && index < gapEnd {
			continue
		}
		captured := from.Add(time.Duration(index) * resources.CoarseCadence).Add(time.Second)
		observations = append(observations, bson.M{"_id": captured.Truncate(resources.CoarseCadence), "captured_at": captured, "expires_at": captured.Add(resources.LongRetention),
			"total_cpus": 4, "total_memory_bytes": 100, "running_containers_memory_bytes": 1, "running_containers_cpu_percent": 1,
			"running_sessions": 0, "sessions": bson.A{}})
	}
	if _, err := store.database.Collection(CoarseResourceSamplesCollection).InsertMany(ctx, observations); err != nil {
		t.Fatal(err)
	}
	points, err := store.StatisticsCompute(ctx, window, true, "")
	if err != nil || len(points) < 1800 || len(points) >= resources.MaxGraphPoints {
		t.Fatalf("capped points = %d, %v", len(points), err)
	}
	gap := false
	for index, point := range points {
		if point.At.Sub(from)%resources.CoarseCadence != time.Second {
			t.Fatalf("changed observation time: %s", point.At)
		}
		if index > 0 && point.At.Sub(points[index-1].At) > 20*time.Hour {
			gap = true
		}
	}
	if !gap || to.Sub(points[len(points)-1].At) > window.Step+resources.CoarseCadence {
		t.Fatal("decimation lost the gap or the tail")
	}

	fs := resources.FilesystemUsage{UsedBytes: 20, TotalBytes: 100, AvailableBytes: 75}
	usage := int64(0)
	diskAt := to.Add(-22 * time.Minute)
	failedAt := to.Add(-2 * time.Minute)
	disk := []resources.DiskObservation{
		{Stream: resources.SandboxDiskStream, At: diskAt, Sandboxes: []resources.SandboxDiskUsage{{SandboxID: "s", AttributedUsage: resources.AttributedUsage{Bytes: &usage, UnknownObjects: 1}}}},
		{Stream: resources.SandboxDiskStream, At: failedAt, Failed: true},
		{Stream: resources.FilesystemStream, At: to, Filesystem: &fs},
	}
	for _, observation := range disk {
		if err := store.InsertStatisticsDisk(ctx, observation); err != nil {
			t.Fatal(err)
		}
	}
	readings, err := store.StatisticsDisk(ctx, resources.GraphWindow(from, to, resources.DiskCadence), resources.SandboxDiskStream, "s")
	if err != nil || len(readings) != 1 || !readings[0].At.Equal(diskAt) || readings[0].Sandbox == nil || readings[0].Sandbox.Bytes == nil || *readings[0].Sandbox.Bytes != 0 {
		t.Fatalf("attributed history = %+v, %v", readings, err)
	}
	latest, lastFailure, err := store.LatestStatisticsDisk(ctx, resources.SandboxDiskStream, from, to)
	if err != nil || !latest.At.Equal(diskAt) || !lastFailure.Equal(failedAt) {
		t.Fatalf("last good = %v, failure = %v, err = %v", latest.At, lastFailure, err)
	}
	latest, lastFailure, err = store.LatestStatisticsDisk(ctx, resources.FilesystemStream, from, to)
	if err != nil || !latest.At.Equal(to) || !lastFailure.IsZero() || latest.Filesystem == nil || *latest.Filesystem != fs {
		t.Fatalf("independent filesystem = %+v, failure = %v, err = %v", latest, lastFailure, err)
	}
	checkStatisticsExpiry(t, ctx, store, StatisticsDiskCollection, diskAt, resources.LongRetention)
}
