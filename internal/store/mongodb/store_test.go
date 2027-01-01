package mongodb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/koltsovdev/pandbox/internal/execution"
)

// canonicalValidator ignores document key order and normalizes integral
// doubles. Revisit those rules before introducing order-sensitive literals
// or numbers outside the exact integer range of a double.
func TestCollectionValidatorsFitCanonicalComparison(t *testing.T) {
	var check func(string, any, bool)
	check = func(path string, value any, literal bool) {
		switch v := value.(type) {
		case bson.D:
			if literal {
				t.Errorf("%s contains a document literal", path)
			}
			for _, field := range v {
				check(path+"."+field.Key, field.Value, field.Key == "enum" || field.Key == "$eq")
			}
		case bson.A:
			for i, item := range v {
				check(fmt.Sprintf("%s[%d]", path, i), item, literal)
			}
		case float64:
			if math.Trunc(v) != v || math.Abs(v) >= 1<<53 {
				t.Errorf("%s contains double %v", path, v)
			}
		}
	}
	for name, validator := range collectionValidators() {
		raw, err := bson.Marshal(validator)
		if err != nil {
			t.Fatal(err)
		}
		var doc bson.D
		if err := bson.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		check(name, doc, false)
	}
}

func TestOpenValidatesConfigurationBeforeConnecting(t *testing.T) {
	tests := []struct {
		name    string
		ctx     context.Context
		uri     string
		wantErr string
	}{
		{name: "missing context", uri: "mongodb://localhost:27017/pandbox", wantErr: "context is required"},
		{name: "missing URI", ctx: context.Background(), wantErr: "URI is required"},
		{name: "invalid URI", ctx: context.Background(), uri: "://bad", wantErr: "parse MongoDB URI"},
		{name: "missing database", ctx: context.Background(), uri: "mongodb://localhost:27017", wantErr: "must include a database name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := Open(tt.ctx, tt.uri)
			if store != nil {
				t.Fatal("Open() store is non-nil, want nil")
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Open() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestOwnedCollectionNamesMatchDatabaseContract(t *testing.T) {
	names := OwnedCollectionNames()
	want := []string{
		"tab_closes", "deleted_files",
		"owners",
		"web_sessions",
		"service_tokens",
		"mobile_devices",
		"credentials",
		"sessions",
		"terminals",
		"executions",
		"resource_samples",
		"resource_samples_coarse",
		"statistics_compute_samples",
		"statistics_disk_samples",
		"sandbox_pid_samples",
		"installations",
		"manager_locks",
		"tool_releases",
		"tool_catalogs",
		"tool_artifacts",
		"tool_units",
		"tool_worker_state",
		"environment_profiles",
		"api_connections",
		"conversations",
		"conversation_events",
		"conversation_retention",
		"conversation_reads",
		"conversation_messages",
		"conversation_recent_configurations",
		"recent_agent_models",
		"merge_branch_choices",
		"subscription_limits",
		"mattermost_room_links",
		"telegram_room_links",
		"storage_measurements",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("OwnedCollectionNames() = %q, want %q", names, want)
	}
	if len(names) > 0 {
		names[0] = "mutated"
		if OwnedCollectionNames()[0] == "mutated" {
			t.Fatal("OwnedCollectionNames exposes mutable package state")
		}
	}
}

func TestStoreCheckValidatesReceiverAndContext(t *testing.T) {
	var nilStore *Store
	if err := nilStore.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("nil Store.Check() error = %v, want initialization error", err)
	}
	//lint:ignore SA1012 This verifies the adapter's explicit nil-context guard.
	if err := (&Store{client: &mongo.Client{}}).Check(nil); err == nil || !strings.Contains(err.Error(), "context is required") {
		t.Fatalf("Store.Check(nil) error = %v, want context error", err)
	}
}

func TestStoreRejectsApplicationWriteAtExpiredFence(t *testing.T) {
	mutationCtx, cancel := context.WithCancel(context.Background())
	cancel()
	store := &Store{}
	if err := store.SetMutationContext(mutationCtx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.InsertExecution(context.Background(), execution.Record{}); err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("InsertExecution() error = %v, want fenced failure before MongoDB call", err)
	}
}

// The floors kept in memory stay bounded; a forgotten one is read again,
// and a known one is never lowered.
func TestEventFloorsInMemoryAreBounded(t *testing.T) {
	var floors eventFloors
	for i := range floorMemory {
		floors.remember(fmt.Sprintf("conversation-%d", i), uint64(i))
	}
	last := fmt.Sprintf("conversation-%d", floorMemory)
	floors.remember(last, 7) // forgets the others
	if len(floors.known) != 1 {
		t.Fatalf("%d floors in memory after forgetting, want the new one", len(floors.known))
	}
	if floor, ok := floors.cached(last); !ok || floor != 7 {
		t.Fatalf("latest floor = %d, %v", floor, ok)
	}
	floors.remember(last, 3)
	if floor, _ := floors.cached(last); floor != 7 {
		t.Fatalf("a known floor was lowered to %d", floor)
	}
}

type historyClockStore struct {
	*Store
	finished  time.Time
	firstStep time.Time
	steps     int
	delays    []time.Duration
}

func (*historyClockStore) HistoryPolicy(context.Context) (HistoryPolicy, error) {
	return HistoryPolicy{LimitBytes: 100}, nil
}

func (*historyClockStore) finishFloors(context.Context, bson.M) error { return nil }
func (s *historyClockStore) finishMarkedSets(context.Context) error {
	s.finished = time.Now()
	return nil
}

func (s *historyClockStore) estimateStep(_ context.Context, name string, _ *stepPosition, _ int, _ *HistoryCollectionUsage, _ map[string]int64) (*stepPosition, bool, error) {
	if s.steps == 0 {
		s.firstStep = time.Now()
	}
	s.steps++
	if name == ConversationEventsCollection && len(s.delays) > 0 {
		time.Sleep(s.delays[0])
		s.delays = s.delays[1:]
		return nil, false, nil
	}
	return nil, true, nil
}

func TestHistoryFirstEstimate(t *testing.T) {
	for _, reason := range []string{"start", "over_limit", "request", "limit_changed", "retry"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				store := &historyClockStore{}
				k := NewHistoryKeeper(nil, slog.New(slog.NewTextHandler(&log, nil)))
				k.store = store
				var measured atomic.Int32
				var shown atomic.Value // the error at the last event
				k.OnMeasured(func() {
					measured.Add(1)
					shown.Store(k.Usage().Error)
				})
				quick := int64(1)
				var reads []time.Duration
				started := time.Now()
				k.quickUse = func(context.Context) (int64, error) {
					reads = append(reads, time.Since(started))
					if reason == "retry" && len(reads) == 1 {
						return 0, errors.New("unavailable")
					}
					return quick, nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go k.Run(ctx)
				synctest.Wait()
				time.Sleep(15 * time.Second)
				want := 15 * time.Second
				switch reason {
				case "start":
					k.RequestRetention(true)
					want = 3 * time.Minute
				case "over_limit":
					quick = 101
					k.RequestRetention(false)
				case "request":
					k.Usage()
				case "limit_changed":
					k.LimitChanged()
				case "retry":
					want = time.Minute
				}
				time.Sleep(3 * time.Minute)
				cancel()
				synctest.Wait()
				if len(reads) == 0 || reads[0] != 0 || (reason != "retry" && !store.finished.Equal(started)) {
					t.Fatalf("startup: quick checks at %v, finished marked sets at %v", reads, store.finished.Sub(started))
				}
				if reason == "start" && (len(reads) < 2 || reads[1] != 15*time.Second) {
					t.Fatalf("missing quick check on wake: %v", reads)
				}
				if got := store.firstStep.Sub(started); got != want {
					t.Fatalf("first estimate at %v, want %v", got, want)
				}
				told := int32(1)
				if reason == "retry" {
					told = 3 // the failure, the estimate and the cleared error
				}
				if measured.Load() != told || shown.Load() != "" {
					t.Fatalf("told %d times of a new use, want %d, the last with the error %q", measured.Load(), told, shown.Load())
				}
				if store.steps != 4 || strings.Count(log.String(), "conversation history estimated") != 1 ||
					!strings.Contains(log.String(), "reason="+reason) ||
					!strings.Contains(log.String(), fmt.Sprintf("quick_bytes=%d limit_bytes=100 duration_ms=0 steps=4", quick)) {
					t.Fatalf("steps=%d, log=%s", store.steps, log.String())
				}
			})
		})
	}
}

func TestHistoryEventStepPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := NewHistoryKeeper(nil, slog.Default())
		store := &historyClockStore{delays: []time.Duration{time.Second, 8 * time.Second}}
		k.store = store
		start := time.Now()
		if _, err := k.estimateUse(t.Context()); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 15*time.Second {
			t.Fatalf("elapsed %v, want 9s reading plus 1s and 5s pauses", elapsed)
		}
		store.delays = []time.Duration{time.Second}
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		before := store.steps
		if _, err := k.estimateUse(ctx); err != context.DeadlineExceeded || store.steps != before+1 {
			t.Fatalf("interrupted pause: %v, %d steps", err, store.steps-before)
		}
	})
}

// After a failed pass a request (stored events) waits for the retry; the
// retry or a limit change starts a pass.
func TestFailedKeeperTakesOnlyItsRetryOrALimitChange(t *testing.T) {
	keeper := NewHistoryKeeper(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	keeper.checkEvery = 0
	ctx := context.Background()
	keeper.failed = true
	keeper.RequestRetention(false)
	if keeper.take(ctx) {
		t.Fatal("a failed keeper started a pass for stored events")
	}
	keeper.retryDue = true
	if !keeper.take(ctx) || keeper.retryDue {
		t.Fatal("the due retry did not start a pass once")
	}
	keeper.RequestRetention(false)
	if keeper.take(ctx) {
		t.Fatal("a request after the retry started a pass")
	}
	keeper.LimitChanged()
	if !keeper.take(ctx) {
		t.Fatal("a limit change did not start a pass")
	}
	keeper.failed = false
	keeper.RequestRetention(false)
	if !keeper.take(ctx) {
		t.Fatal("a healthy keeper did not take a request")
	}
}

func TestCreationResolutionRequiresConfirmedWellFormedWinner(t *testing.T) {
	const key = "lost-response"
	marker := func() bson.M {
		return creationReservation(bson.NewObjectID(), "owner", key, strings.Repeat("a", 64), bson.NewDateTimeFromTime(time.Now()))
	}
	for _, failure := range []error{mongo.ErrNoDocuments, context.DeadlineExceeded, mongo.WriteException{
		WriteErrors: mongo.WriteErrors{{Code: 11000}}, WriteConcernError: &mongo.WriteConcernError{Code: 64},
	}} {
		if record, err := confirmedCreation(mongo.NewSingleResultFromDocument(marker(), failure, nil), key); err == nil || record.ID != "" || err.Error() != failure.Error() {
			t.Fatalf("unconfirmed response returned %q, %v", record.ID, err)
		}
	}
	unconfirmed := mongo.NewSingleResultFromDocument(marker(), nil, nil)
	unconfirmed.Acknowledged = false
	record, err := confirmedCreation(unconfirmed, key)
	if err == nil || record.ID != "" || err.Error() != "unacknowledged session creation resolution" {
		t.Fatalf("unacknowledged write returned %q, %v", record.ID, err)
	}
	for name, damage := range map[string]func(bson.M){
		"unversioned":         func(m bson.M) { delete(m, "creation_reservation") },
		"future":              func(m bson.M) { m["creation_reservation"] = int32(2) },
		"bad type":            func(m bson.M) { m["creation_reservation"] = true },
		"string id":           func(m bson.M) { m["_id"] = "session" },
		"empty session":       func(m bson.M) { delete(m, "creation_reservation"); m["_id"] = "" },
		"profile":             func(m bson.M) { m["profile_id"] = "default" },
		"extra id":            func(m bson.M) { m["_id"].(bson.M)["extra"] = "other" },
		"slot":                func(m bson.M) { m["namespace_slot"] = int32(0) },
		"different key":       func(m bson.M) { m["idempotency_key"] = "other" },
		"invalid fingerprint": func(m bson.M) { m["request_fingerprint"] = "malformed" },
		"scheduled":           func(m bson.M) { m["lifecycle"].(bson.M)["next_attempt_at"] = time.Now() },
	} {
		t.Run(name, func(t *testing.T) {
			doc := marker()
			damage(doc)
			confirmed := mongo.NewSingleResultFromDocument(doc, nil, nil)
			confirmed.Acknowledged = true
			record, err := confirmedCreation(confirmed, key)
			if !errors.Is(err, errInvalidCreation) || record.ID != "" {
				t.Fatalf("invalid outcome returned %q, %v", record.ID, err)
			}
		})
	}
}
