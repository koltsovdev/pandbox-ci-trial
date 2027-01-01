package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/resources"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/storage"
)

// liveSource counts the reads behind the live stream. It panics when the
// stream reads a graph.
type liveSource struct {
	storageFixture
	saved chan struct{}

	mu                               sync.Mutex
	uptime                           int64
	disk                             time.Time
	version                          storage.StatisticsVersion
	err, limitsErr                   error
	reads, limitReads, versionChecks int
	storageChecks                    int
	storageErr                       error
	// The time a read takes. A read of the limits ends with its context and
	// then answers that error or, with calm, as if nothing happened.
	readingsTake, limitsTake time.Duration
	calm                     bool
}

func (s *liveSource) Saved() <-chan struct{} { return s.saved }

func (s *liveSource) Statistics(context.Context, string, string, resources.Range) (resources.Statistics, error) {
	panic("the live stream read a graph")
}

func (s *liveSource) DiskVersion(context.Context) ([2]time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.versionChecks++
	return [2]time.Time{s.disk}, nil
}

func (s *liveSource) Readings(_ context.Context, owner string) (resources.Readings, error) {
	s.mu.Lock()
	take := s.readingsTake
	s.mu.Unlock()
	time.Sleep(take)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if owner != auth.OwnerID {
		panic("wrong owner")
	}
	state := resources.StreamState{State: "unavailable"}
	return resources.Readings{Filesystem: state, SandboxDisk: state, Sandboxes: []resources.SandboxReading{{ID: "s1", Compute: &resources.SandboxCompute{UptimeSeconds: s.uptime}}}}, s.err
}

func (s *liveSource) StatisticsVersion(context.Context) (storage.StatisticsVersion, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storageChecks++
	return s.version, s.storageErr
}

// liveLimits are the sandbox limits of a liveSource.
type liveLimits struct {
	WorkspaceLimitsService
	source *liveSource
}

func (l liveLimits) WorkspaceLimits(ctx context.Context) (appRuntime.WorkspaceLimitsState, error) {
	l.source.mu.Lock()
	l.source.limitReads++
	state := appRuntime.WorkspaceLimitsState{Settings: appRuntime.WorkspaceLimitSettings{Revision: int64(l.source.limitReads)}}
	take, calm, err := l.source.limitsTake, l.source.calm, l.source.limitsErr
	l.source.mu.Unlock()
	if take > 0 {
		select {
		case <-time.After(take):
		case <-ctx.Done():
			if !calm {
				err = ctx.Err()
			}
		}
	}
	return state, err
}

type liveFixture struct {
	*mobileHTTPFixture
	t       *testing.T
	source  *liveSource
	feed    *statisticsFeed
	latest  *latestReadings
	handler http.Handler
}

// newLiveFixture runs inside a synctest bubble.
func newLiveFixture(t *testing.T) *liveFixture {
	f := &liveFixture{t: t, mobileHTTPFixture: newMobileHTTPFixture(t, true, nil), source: &liveSource{saved: make(chan struct{}, 1)}}
	f.feed = newStatisticsFeed(t.Context(), f.source, f.source)
	f.latest = newLatestReadings(t.Context(), f.feed, liveLimits{source: f.source})
	mux := http.NewServeMux()
	resourceAPI{sessions: sessionAPI{auth: f.authAPI()}, feed: f.feed, latest: f.latest}.register(mux)
	f.handler = mobileGate{service: f.service, mux: mux, available: true, next: mux}
	return f
}

const readingsPath = "/v1/settings/statistics/events"

func (f *liveFixture) open(sign func(*http.Request) *http.Request) *resourceStream {
	ctx, cancel := context.WithCancel(f.t.Context())
	stream := &resourceStream{openStream: openStream{done: make(chan struct{}), result: httptest.NewRecorder(), cancel: cancel}}
	r := sign(httptest.NewRequest(http.MethodGet, readingsPath, nil).WithContext(ctx))
	go func() { defer close(stream.done); f.handler.ServeHTTP(stream, r) }()
	stillOpen(f.t, &stream.openStream, "opened")
	return stream
}

// device signs a new device in.
func (f *liveFixture) device(r *http.Request) *http.Request { return withBearer(r, f.signIn()) }

// change edits the source, tells of a saved measurement and waits.
func (f *liveFixture) change(edit func(*liveSource)) {
	f.source.mu.Lock()
	edit(f.source)
	f.source.mu.Unlock()
	f.source.saved <- struct{}{}
	synctest.Wait()
}

func (f *liveFixture) wantReads(what string, readings, limits int) {
	f.t.Helper()
	synctest.Wait()
	f.source.mu.Lock()
	defer f.source.mu.Unlock()
	if f.source.reads != readings || f.source.limitReads != limits {
		f.t.Fatalf("%s: %d readings and %d limits were read, want %d and %d", what, f.source.reads, f.source.limitReads, readings, limits)
	}
}

// events are the data of the readings a stream was sent.
func (s *resourceStream) events() (data []string) {
	_, body, _ := s.snapshot()
	for frame := range strings.SplitSeq(body, "\n\n") {
		if event, ok := strings.CutPrefix(frame, "event: readings\ndata: "); ok {
			data = append(data, event)
		}
	}
	return data
}

func liveEvent(uptime, limits, revision string) string {
	return `{"compute":null,"filesystem":{"state":"unavailable"},"sandbox_disk":{"state":"unavailable"},` +
		`"sandboxes":[{"id":"s1","compute":{"vcpu":null,"memory_bytes":null,"uptime_seconds":` + uptime + `,"unusable":true}}],` +
		`"limits":` + limits + `,"storage_revision":` + revision + `}`
}

func savedLimits(revision string) string {
	return `{"settings":{"revision":` + revision + `},"capacity":null}`
}

func wantEvents(t *testing.T, what string, stream *resourceStream, want ...string) {
	t.Helper()
	synctest.Wait()
	if got := stream.events(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n got %s\nwant %s", what, strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
}

func TestLiveReadingsAreReadOnceForAllStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLiveFixture(t)
		f.change(func(s *liveSource) { s.uptime = 1 })
		time.Sleep(time.Minute)
		wakeStatistics(f.latest.wake) // as a change told just before the last stream left
		f.wantReads("nobody watches", 0, 0)
		if f.source.versionChecks != 0 {
			t.Fatal("versions were checked for nobody")
		}

		first := f.open(f.device)
		second := f.open(f.device)
		browser := f.open(func(r *http.Request) *http.Request { return withBrowser(r, f.browser, false) })
		streams := []*resourceStream{first, second, browser}
		f.wantReads("three streams opened", 1, 1)
		want := []string{liveEvent("1", savedLimits("1"), "1")}
		for _, stream := range streams {
			wantEvents(t, "first event", stream, want...)
		}

		// The first check of the versions finds what the streams already show.
		time.Sleep(3 * statisticsPollPeriod)
		f.change(func(*liveSource) {})
		for _, stream := range streams {
			wantEvents(t, "nothing changed", stream, want...)
		}

		f.source.mu.Lock()
		reads := f.source.reads
		f.source.mu.Unlock()
		f.change(func(s *liveSource) { s.uptime = 2 })
		f.wantReads("one change", reads+1, 1)
		want = append(want, liveEvent("2", savedLimits("1"), "1"))
		for _, stream := range streams {
			wantEvents(t, "a new measurement", stream, want...)
		}

		// Both disk versions change on the same tick. One read covers both.
		f.source.mu.Lock()
		f.source.disk = time.Now()
		f.source.version.Requested++
		f.source.mu.Unlock()
		time.Sleep(statisticsPollPeriod)
		f.wantReads("both disk versions changed", reads+2, 1)
		want = append(want, liveEvent("2", savedLimits("1"), "2"))
		for _, stream := range streams {
			wantEvents(t, "the disk breakdown", stream, want...)
		}

		for _, stream := range streams {
			stream.cancel()
			<-stream.done
		}
		if f.feed.active() {
			t.Fatal("a closed stream left a listener")
		}
		f.source.mu.Lock()
		reads = f.source.reads
		f.source.mu.Unlock()
		f.change(func(s *liveSource) { s.uptime = 3 })
		f.wantReads("all streams closed", reads, 1)
		wantEvents(t, "opened again", f.open(f.device), liveEvent("3", savedLimits("1"), "2"))
	})
}

// The disk breakdown has one shared check per tick. The first reading
// after a gap checks again, keeping the same revision sequence.
func TestLiveReadingsShareStorageRevision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLiveFixture(t)
		checks := func(want int) {
			t.Helper()
			synctest.Wait()
			f.source.mu.Lock()
			defer f.source.mu.Unlock()
			if got := f.source.storageChecks; got != want {
				t.Fatalf("%d storage checks, want %d", got, want)
			}
		}
		event := func(revision string) string { return liveEvent("0", savedLimits("1"), revision) }
		first, second := f.open(f.device), f.open(f.device)
		wantEvents(t, "initial", first, event("1"))
		checks(1)
		f.change(func(s *liveSource) { s.version.Requested++ })
		checks(1)
		time.Sleep(statisticsPollPeriod)
		for _, stream := range []*resourceStream{first, second} {
			wantEvents(t, "first tick", stream, event("1"), event("2"))
		}
		checks(2)

		second.cancel()
		<-second.done
		second = f.open(f.device)
		wantEvents(t, "rejoined", second, event("2"))
		checks(2)
		first.cancel()
		second.cancel()
		<-first.done
		<-second.done
		f.change(func(s *liveSource) { s.version.Completed++ })
		time.Sleep(statisticsPollPeriod)
		checks(2)
		reopened := f.open(f.device)
		wantEvents(t, "changed while idle", reopened, event("3"))
		checks(3)

		f.change(func(s *liveSource) {
			s.storageErr = errors.New("unavailable")
			s.version.Requested++
		})
		time.Sleep(statisticsPollPeriod)
		wantEvents(t, "failed check", reopened, event("3"))
		f.change(func(s *liveSource) { s.storageErr = nil })
		time.Sleep(statisticsPollPeriod)
		wantEvents(t, "recovered", reopened, event("3"), event("4"))
		checks(5)

		// A reading started before the gap must not supply the first
		// revision after it, even if it finishes on the new stream.
		f.change(func(s *liveSource) { s.readingsTake = time.Second })
		reopened.cancel()
		<-reopened.done
		f.change(func(s *liveSource) {
			s.readingsTake = 0
			s.version.Completed++
		})
		next := f.open(f.device)
		time.Sleep(time.Second)
		wantEvents(t, "reopened during a read", next, event("5"))
		checks(6)
	})
}

func TestLiveReadingsWarnOncePerStorageFailure(t *testing.T) {
	logs := defaultLogs(t)
	source := &liveSource{}
	feed := &statisticsFeed{storage: source}
	for want := 1; want <= 2; want++ {
		source.storageErr = nil
		feed.checkStorage(t.Context(), nil)
		source.storageErr = errors.New("unavailable")
		feed.checkStorage(t.Context(), nil)
		feed.checkStorage(t.Context(), nil)
		if got := strings.Count(logs.String(), "The state of the disk breakdown could not be read"); got != want {
			t.Fatalf("got %d warnings, want %d: %s", got, want, logs.String())
		}
	}
}

// Each read of the limits may ask Docker three times.
func TestLiveReadingsReadTheLimitsOnceAMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLiveFixture(t)
		started := time.Now()
		stream := f.open(f.device)
		for second := int64(1); second <= 180; second++ {
			time.Sleep(time.Second)
			f.change(func(s *liveSource) { s.uptime = second })
			f.source.mu.Lock()
			limits := f.source.limitReads
			f.source.mu.Unlock()
			if most := 1 + int(time.Since(started)/time.Minute); limits > most {
				t.Fatalf("%d reads of the limits in %v", limits, time.Since(started))
			}
		}
		f.source.mu.Lock()
		if f.source.limitReads != 4 {
			t.Fatalf("%d reads of the limits in three minutes, want 4", f.source.limitReads)
		}
		f.source.limitsErr = errors.New(mobileSecret)
		f.source.mu.Unlock()
		time.Sleep(time.Minute)
		f.change(func(s *liveSource) { s.uptime = 1000 })
		f.change(func(s *liveSource) { s.uptime = 1001 })
		if events := stream.events(); events[len(events)-1] != liveEvent("1001", "null", "1") {
			t.Fatalf("limits that cannot be read: %s", events[len(events)-1])
		}
		f.source.mu.Lock()
		defer f.source.mu.Unlock()
		if f.source.limitReads != 5 {
			t.Fatalf("a failed read was repeated within a minute: %d", f.source.limitReads)
		}
	})
}

// Failed readings cancel the read of the limits beside them. That says nothing
// of the limits, so the next reading asks for them again. The service may
// also answer a canceled read without an error: its pool then looks blocked.
func TestLiveReadingsForgetACanceledReadOfTheLimits(t *testing.T) {
	for name, calm := range map[string]bool{"an error": false, "an answer": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := defaultLogs(t)
				f := newLiveFixture(t)
				f.source.err, f.source.calm = errors.New("lost"), calm
				f.source.readingsTake, f.source.limitsTake = time.Second, 2*time.Second
				f.open(f.device)
				time.Sleep(time.Second)
				f.wantReads("failed readings", 1, 1)
				if strings.Contains(logs.String(), "Sandbox limits") {
					t.Fatalf("a canceled read was logged: %s", logs)
				}
				f.source.mu.Lock()
				f.source.err, f.source.readingsTake, f.source.limitsTake = nil, 0, 0
				f.source.mu.Unlock()
				stream := f.open(f.device)
				wantEvents(t, "the next reading", stream, liveEvent("0", savedLimits("2"), "1"))
				f.wantReads("the next reading", 2, 2)
			})
		})
	}
}

// Limits that do not come in time are a failed read, kept for a minute.
func TestLiveReadingsRememberLimitsThatTookTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := defaultLogs(t)
		f := newLiveFixture(t)
		f.source.limitsTake = 2 * statisticsReadBudget
		stream := f.open(f.device)
		time.Sleep(statisticsReadBudget)
		wantEvents(t, "no limits in time", stream, liveEvent("0", "null", "1"))
		if !strings.Contains(logs.String(), "Sandbox limits are left out") {
			t.Fatalf("a late read left no trace: %s", logs)
		}
		f.change(func(s *liveSource) { s.uptime, s.limitsTake = 1, 0 })
		f.wantReads("within a minute", 2, 1)
		time.Sleep(time.Minute)
		f.change(func(s *liveSource) { s.uptime = 2 })
		wantEvents(t, "a minute later", stream, liveEvent("0", "null", "1"), liveEvent("1", "null", "1"), liveEvent("2", savedLimits("2"), "1"))
	})
}

// defaultLogs are the lines of the default logger until the test ends.
func defaultLogs(t *testing.T) *bytes.Buffer {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func TestLiveReadingsStreamEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newLiveFixture(t)
		wantError(t, serveWith(f.handler, withBearer(httptest.NewRequest(http.MethodGet, readingsPath, nil), "service-token")), 403, "browser_owner_required")
		f.wantReads("a service token", 0, 0)

		stream := f.open(f.device)
		header, _, _ := stream.snapshot()
		if header.Get("Content-Type") != "text/event-stream" || header.Get("Cache-Control") != "no-store" || header.Get("X-Accel-Buffering") != "no" {
			t.Fatalf("headers = %v", header)
		}
		time.Sleep(eventKeepalive)
		stillOpen(t, &stream.openStream, "keepalive")
		if _, body, _ := stream.snapshot(); !strings.HasSuffix(body, ": keepalive\n\n") {
			t.Fatal(body)
		}
		f.change(func(s *liveSource) { s.err = errors.New(mobileSecret) })
		awaitEnd(t, &stream.openStream, 0)
		if body := stream.result.Body.String(); !strings.HasSuffix(body, sourceUnavailableEvent) || strings.Contains(body, mobileSecret) {
			t.Fatal(body)
		}
		f.source.mu.Lock()
		f.source.err, f.source.uptime = nil, 7
		f.source.mu.Unlock()
		wantEvents(t, "after a failure", f.open(f.device), liveEvent("7", savedLimits("1"), "1"))

		token := f.signIn()
		revoked := f.open(func(r *http.Request) *http.Request { return withBearer(r, token) })
		if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
		awaitEnd(t, &revoked.openStream, mobileRevocationBound)

		browser := f.open(func(r *http.Request) *http.Request { return withBrowser(r, f.browser, false) })
		f.store.mu.Lock()
		clear(f.store.sessions)
		f.store.mu.Unlock()
		awaitEnd(t, &browser.openStream, eventRevalidation)
	})
}
