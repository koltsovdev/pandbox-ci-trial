package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/execution"
)

// limitStoreFixture is the database and the executions behind the recorder.
type limitStoreFixture struct {
	mu                 sync.Mutex
	records            map[string]SubscriptionLimits
	started            map[string]time.Time
	saves              int
	failSave, failLoad error
	failDelete         error
}

func (f *limitStoreFixture) LoadSubscriptionLimits(_ context.Context, owner, kind string) (SubscriptionLimits, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.records[owner+"/"+kind], f.failLoad
}
func (f *limitStoreFixture) SaveSubscriptionLimits(_ context.Context, owner, kind string, limits SubscriptionLimits) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSave != nil {
		return f.failSave
	}
	f.saves++
	f.records[owner+"/"+kind] = limits
	return nil
}
func (f *limitStoreFixture) DeleteSubscriptionLimits(_ context.Context, owner, kind string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDelete == nil {
		delete(f.records, owner+"/"+kind)
	}
	return f.failDelete
}
func (f *limitStoreFixture) Lookup(_ context.Context, _, id string) (execution.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if at, ok := f.started[id]; ok {
		return execution.Record{StartedAt: &at}, nil
	}
	return execution.Record{}, execution.ErrNotFound
}
func (f *limitStoreFixture) set(change func()) { f.mu.Lock(); defer f.mu.Unlock(); change() }

type limitsHarness struct {
	*testing.T
	service   *Service
	publisher *claudePublisherFixture
	store     *limitStoreFixture
	notified  int
}

func testLimits(t *testing.T, run func(h *limitsHarness)) {
	synctest.Test(t, func(t *testing.T) {
		service, publisher, _ := newClaudeCheckFixture(t)
		h := &limitsHarness{T: t, service: service, publisher: publisher,
			store: &limitStoreFixture{records: map[string]SubscriptionLimits{}, started: map[string]time.Time{}}}
		service.ConfigureSubscriptionLimits(h.store, h.store)
		service.SetChangeNotifier(func(string) { h.store.set(func() { h.notified++ }) })
		service.wg.Add(1)
		go service.runLimitRecorder()
		run(h)
	})
}

// start is a process started now; later things happen after it.
func (h *limitsHarness) start(id string) {
	time.Sleep(time.Second)
	h.store.set(func() { h.store.started[id] = time.Now() })
	time.Sleep(time.Second)
}

func (h *limitsHarness) report(process string, minutes, percent int64, resets time.Duration) {
	h.service.ReportSubscriptionLimits(conversation.SubscriptionReport{OwnerID: "owner", ExecutionID: process,
		Windows: []agents.SubscriptionWindow{{DurationMinutes: minutes, UsedPercent: percent, ResetsAt: time.Now().Add(resets), MeasuredAt: time.Now()}}})
	synctest.Wait()
}

func (h *limitsHarness) connectClaude(token string) {
	h.Helper()
	if err := h.service.ConnectClaude(context.Background(), "owner", token); err != nil {
		h.Fatal(err)
	}
}

func (h *limitsHarness) connectCodex(generation string) {
	h.Helper()
	fresh := time.Now().Add(24 * time.Hour)
	metadata, _ := json.Marshal(codexConnectionMetadata{SchemaVersion: 1, Revision: 1, Phase: connectionActive, Step: stepVerifyAndAccept, Generation: generation,
		SessionID: "login", ContainerID: "container", RuntimeIncarnation: "incarnation", Acceptance: codexAcceptanceAccepted,
		Health: &codexConnectionHealth{Status: CodexConnectionStatus{State: "connected", FreshUntil: &fresh, AccessExpiresAt: &fresh}}})
	if _, err := h.service.credentials.Put(context.Background(), "owner", "codex", "connection", metadata); err != nil {
		h.Fatal(err)
	}
}

// shows compares the percents a status has, shortest window first.
func (h *limitsHarness) shows(what string, codex, claude []int64) {
	h.Helper()
	status, err := h.service.Status(context.Background(), "owner")
	if err != nil {
		h.Fatal(err)
	}
	for kind, pair := range map[string]struct {
		usage *agents.SubscriptionUsage
		want  []int64
	}{agents.Codex: {status.Codex.SubscriptionLimits, codex}, agents.Claude: {status.Claude.SubscriptionLimits, claude}} {
		var got []int64
		if pair.usage != nil {
			for _, window := range pair.usage.Windows {
				got = append(got, window.UsedPercent)
			}
		}
		if !slices.Equal(got, pair.want) || (pair.usage == nil) != (pair.want == nil) {
			h.Fatalf("%s: %s shows %+v, want %v", what, kind, pair.usage, pair.want)
		}
	}
}

const testWeek, testHours5 = 7 * 24 * 60, 5 * 60

func TestSubscriptionLimitsOfClaude(t *testing.T) {
	testLimits(t, func(h *limitsHarness) {
		h.report("early", testWeek, 5, time.Hour)
		h.shows("nothing connected", nil, nil)
		h.connectClaude("token")
		h.shows("nothing measured is no data", nil, nil)
		h.start("process")
		h.report("process", testWeek, 0, 2*time.Hour)
		h.report("process", testHours5, 30, time.Hour)
		h.shows("both windows", nil, []int64{30, 0})
		time.Sleep(time.Hour)
		h.shows("the short window has reset", nil, []int64{0})
		time.Sleep(time.Hour)
		h.shows("every window has reset", nil, nil)
	})
}

func TestSubscriptionLimitsFollowTheClaudeToken(t *testing.T) {
	testLimits(t, func(h *limitsHarness) {
		h.connectClaude("first")
		h.start("old")
		h.report("old", testWeek, 40, 48*time.Hour)
		h.shows("first token", nil, []int64{40})

		// A replaced token is not in use until it is delivered.
		h.store.set(func() { h.store.failDelete = errors.New("unavailable") })
		h.publisher.fail = true
		h.connectClaude("second")
		h.shows("measured with the previous token", nil, nil)
		h.start("between")
		h.report("between", testWeek, 41, 48*time.Hour)
		h.shows("token not delivered", nil, nil)

		h.publisher.fail = false
		if err := h.service.reconcileClaude(context.Background(), "owner"); err != nil {
			t.Fatal(err)
		}
		h.report("old", testWeek, 42, 48*time.Hour)
		h.report("between", testWeek, 43, 48*time.Hour)
		h.report("unknown", testWeek, 44, 48*time.Hour)
		h.shows("processes with the previous token", nil, nil)
		h.start("new")

		// New settings are another revision of the same token.
		if err := h.service.SetClaudeContextSettings(context.Background(), "owner", changedClaudeSettings); err != nil {
			t.Fatal(err)
		}
		h.report("new", testWeek, 3, 48*time.Hour)
		h.shows("second token", nil, []int64{3})
		h.report("old", testWeek, 45, 48*time.Hour)
		h.shows("a live process of the previous token", nil, []int64{3})
	})
}

func TestSubscriptionLimitsAreStoredWhenTheyChange(t *testing.T) {
	testLimits(t, func(h *limitsHarness) {
		h.connectClaude("token")
		h.start("p")
		h.store.set(func() { h.notified = 0 })
		resets := 48 * time.Hour
		expect := func(what string, saves int) {
			t.Helper()
			h.store.mu.Lock()
			defer h.store.mu.Unlock()
			if h.store.saves != saves || h.notified != saves {
				t.Fatalf("%s: %d saves and %d notifications, want %d", what, h.store.saves, h.notified, saves)
			}
		}
		h.report("p", testWeek, 10, resets)
		expect("first", 1)
		time.Sleep(30 * time.Second)
		h.report("p", testWeek, 10, resets-30*time.Second)
		expect("repeated within a minute", 1)
		time.Sleep(30 * time.Second)
		h.report("p", testWeek, 10, resets-time.Minute)
		expect("repeated after a minute", 2)
		h.report("p", testWeek, 11, resets-time.Minute)
		expect("another percent", 3)

		// A failed write is retried without another report.
		h.store.set(func() { h.store.failSave = errors.New("unavailable") })
		h.report("p", testWeek, 12, resets)
		h.shows("the last recorded", nil, []int64{11})
		h.store.set(func() { h.store.failSave = nil })
		time.Sleep(2 * limitRetryMax)
		synctest.Wait()
		expect("retried", 4)
		h.shows("retried", nil, []int64{12})

		h.store.set(func() { h.store.failLoad = errors.New("unavailable") })
		h.shows("an unreadable measurement is no data", nil, nil)
	})
}
