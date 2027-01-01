package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	c "github.com/koltsovdev/pandbox/internal/conversation"
	f "github.com/koltsovdev/pandbox/internal/mobilefeed"
	v "github.com/koltsovdev/pandbox/internal/mobileview"
)

// A completed standalone tool and a display message let the real reader
// use a tiny journal. Any unexpected storage operation fails the test.
type mobileFeedJournal struct {
	f.Store
	owner            string
	accesses, bounds int
	unavailable      bool
	failure          error
}

const (
	feedInput   = "private-tool-input"
	feedOutput  = "private-tool-output"
	feedMessage = "private-message-body"
	feedURL     = "/v1/conversations/c1/feed"
)

func (j *mobileFeedJournal) HistorySession(_ context.Context, owner, id string) (string, error) {
	j.accesses++
	if owner != j.owner || id != "c1" {
		return "", c.ErrNotFound
	}
	return "s1", nil
}
func (j *mobileFeedJournal) FeedReady() bool                                   { return !j.unavailable }
func (j *mobileFeedJournal) FeedFloor(context.Context, string) (uint64, error) { return 0, nil }
func (j *mobileFeedJournal) FeedBounds(context.Context, string) (uint64, uint64, error) {
	j.bounds++
	return 0, 2, j.failure
}
func (j *mobileFeedJournal) FeedEventsAt(_ context.Context, _ *f.Budget, _ string, seqs []uint64) ([]f.Event, error) {
	if seqs[0] != 1 {
		return nil, nil
	}
	return []f.Event{{Event: c.Event{Seq: 1, Type: c.EventAgentTool, Data: map[string]any{
		"name": "bash", "phase": "completed", "input": feedInput, "output": feedOutput + strings.Repeat("z", 2*v.FeedToolChunkBytes)}}}}, nil
}
func (j *mobileFeedJournal) FeedWindow(ctx context.Context, b *f.Budget, id string, lo, hi uint64, n int, desc bool) ([]f.Event, error) {
	tool, _ := j.FeedEventsAt(ctx, b, id, []uint64{1})
	return []f.Event{{Event: c.Event{Seq: 2, Type: c.EventAgentText, Data: map[string]any{"text": feedMessage}}}, tool[0]}, nil
}
func (j *mobileFeedJournal) FeedQuestionEvent(context.Context, *f.Budget, string, int64, uint64, uint64, bool) (*f.Event, error) {
	return nil, nil
}

func TestMobileFeedAccessAndLogs(t *testing.T) {
	var logs bytes.Buffer
	journal := &mobileFeedJournal{owner: auth.OwnerID}
	fixture := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.MobileFeed = f.Reader{Store: journal}
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	token, revoked := fixture.signIn(), fixture.signIn()
	if err := fixture.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(revoked)); err != nil {
		t.Fatal(err)
	}
	_, service, err := fixture.service.CreateServiceToken(t.Context(), "automation", []string{"sessions:read"})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		return fixture.serve(withBearer(httptest.NewRequest(http.MethodGet, feedURL+path, nil), token))
	}
	logs.Reset()
	check := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		access, bounds := journal.accesses, journal.bounds
		request := func() *http.Request { return httptest.NewRequest(http.MethodGet, feedURL+path, nil) }
		wantMobile401(t, fixture.serve(withBrowser(request(), fixture.browser, false)), "invalid")
		wantMobile401(t, fixture.serve(withBearer(request(), service)), "invalid")
		wantMobile401(t, fixture.serve(withBearer(request(), revoked)), "revoked")
		if journal.accesses != access {
			t.Fatal("non-device request reached storage")
		}
		journal.owner = "other"
		wantError(t, get(path), 404, "not_found")
		if journal.bounds != bounds {
			t.Fatal("journal read before owner check")
		}
		journal.owner = auth.OwnerID
		w := get(path)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || journal.accesses != access+2 || journal.bounds != bounds+1 {
			t.Fatalf("status %d, accesses %d, bounds %d", w.Code, journal.accesses-access, journal.bounds-bounds)
		}
		if w.Header().Get("Content-Type") != "application/json" || !bytes.HasSuffix(w.Body.Bytes(), []byte("}\n")) || !json.Valid(w.Body.Bytes()) {
			t.Fatal("expected one JSON object followed by a newline")
		}
		return w
	}
	page := check("")
	if !strings.Contains(page.Body.String(), feedMessage) {
		t.Fatal("missing text")
	}
	changes := decodeBody(t, page)["changes"].(string)
	check("/changes?after=" + url.QueryEscape(changes))
	sensitive := []string{feedInput, feedOutput, feedMessage, changes, token, "bad-cursor-private"}
	path := "/tools/1?rev=1"
	var text strings.Builder
	for n := 0; n < 3; n++ {
		var part v.FeedToolDetail
		w := check(path)
		if err = json.Unmarshal(w.Body.Bytes(), &part); err != nil {
			t.Fatal(err)
		}
		if part.Input != nil {
			text.WriteString(*part.Input)
		}
		if part.Output != nil {
			text.WriteString(*part.Output)
		}
		if (part.Next == "") != (n == 2) {
			t.Fatalf("part %d", n)
		}
		if part.Next != "" {
			sensitive = append(sensitive, part.Next)
			path = "/tools/1?rev=1&cursor=" + url.QueryEscape(part.Next)
		}
	}
	if text.String() != feedInput+feedOutput+strings.Repeat("z", 2*v.FeedToolChunkBytes) {
		t.Fatal("incomplete detail")
	}
	wantError(t, get("/tools/1?rev=1&cursor=bad-cursor-private"), 400, "invalid_cursor")
	wantError(t, get("/tools/1?rev=2"), 409, "tool_detail_stale")
	wantError(t, get("/tools/2?rev=2"), 404, "not_found")
	wantError(t, get("?around_question=99"), 404, "not_found")
	wantError(t, get("?around_seq=3"), 400, "invalid_request")
	if around := check("?around_seq=1"); !strings.Contains(around.Body.String(), `"origin_seq":1,`) || decodeBody(t, around)["changes"] != nil {
		t.Fatalf("around the first event: %s", around.Body)
	}
	journal.unavailable = true
	w := get("")
	wantError(t, w, 503, "feed_unavailable")
	if w.Header().Get("Retry-After") != "30" {
		t.Fatal("missing retry delay")
	}
	journal.unavailable = false
	journal.failure = errors.New(strings.Join(sensitive, " "))
	for _, suffix := range []string{"", "/changes?after=" + changes, path} {
		w = get(suffix)
		wantError(t, w, 503, "feed_unavailable")
		for _, s := range sensitive {
			if strings.Contains(w.Body.String(), s) || strings.Contains(logs.String(), s) {
				t.Fatal("private data in error or request log")
			}
		}
	}
	for _, cause := range []error{f.ErrBudget, context.DeadlineExceeded} {
		journal.failure = cause
		wantError(t, get(path), 503, "feed_unavailable")
	}
	for _, reason := range []string{"indexes_pending", "storage", "read_budget", "timeout"} {
		if strings.Count(logs.String(), `"reason_code":"`+reason+`"`) != 1 {
			t.Fatalf("expected exactly one %s diagnostic", reason)
		}
	}
	for _, s := range sensitive {
		if strings.Contains(logs.String(), s) {
			t.Fatal("private data in failure diagnostics")
		}
	}
}

func TestMobileFeedParameters(t *testing.T) {
	fixture := newMobileHTTPFixture(t, true, nil)
	token := fixture.signIn()
	for _, query := range []string{"?after=1&before=2", "?before=x&before=y", "?limit=1", "?around_question=-1", "?around_question=9223372036854775808", "?around_seq=0", "?around_seq=-1", "?around_seq=x", "?around_seq=9223372036854775808", "?around_seq=1&after=x", "?around_seq=1&before=x", "?around_seq=1&around_question=6", "?after=", "?before=%EF%XX", "/changes", "/changes?after=x&open=,", "/changes?after=x&open=" + strings.Repeat("t:1,", 64) + "t:2", "/tools/0?rev=1", "/tools/1", "/tools/1?rev=0", "/tools/1?rev=3&after=x"} {
		w := fixture.serve(withBearer(httptest.NewRequest(http.MethodGet, feedURL+query, nil), token))
		wantError(t, w, 400, "invalid_request")
	}
}

func TestMobileFeedGateNoStore(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	get := func() *http.Request { return withBearer(httptest.NewRequest(http.MethodGet, feedURL, nil), token) }
	check := func(r *http.Request, status int) {
		t.Helper()
		w := f.serve(r)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status %d, cache %q", w.Code, w.Header().Get("Cache-Control"))
		}
	}
	check(withBrowser(get(), f.browser, false), 400)
	head := get()
	head.Method = http.MethodHead
	check(head, 403)
	f.store.deviceReadErr = errors.New("unavailable")
	check(get(), 503)
	f.store.deviceReadErr = nil
	if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
		t.Fatal(err)
	}
	check(get(), 401)
}

type busyFeedJournal struct {
	f.Store
	entered chan struct{}
	release chan struct{}
}

func (j *busyFeedJournal) HistorySession(ctx context.Context, owner, id string) (string, error) {
	select {
	case j.entered <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case <-j.release:
		return "", c.ErrNotFound
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func TestMobileFeedReadLimits(t *testing.T) {
	j := &busyFeedJournal{entered: make(chan struct{}, mobileFeedTotal+1), release: make(chan struct{})}
	var logs bytes.Buffer
	fixture := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
		cfg.MobileFeed = f.Reader{Store: j}
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	})
	first, second, third := fixture.signIn(), fixture.signIn(), fixture.signIn()
	get := func(token, path string) *httptest.ResponseRecorder {
		return fixture.serve(withBearer(httptest.NewRequest(http.MethodGet, feedURL+path, nil), token))
	}
	done := make(chan *httptest.ResponseRecorder, mobileFeedTotal)
	hold := func(token string) {
		t.Helper()
		go func() { done <- get(token, "") }()
		select {
		case <-j.entered:
		case w := <-done:
			t.Fatalf("read returned early: %d", w.Code)
		}
	}
	busy := func(token, path string) {
		t.Helper()
		w := get(token, path)
		wantError(t, w, 503, "feed_unavailable")
		if w.Header().Get("Retry-After") != "2" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Header())
		}
	}
	for range mobileFeedPerDevice {
		hold(first)
	}
	busy(first, "/tools/1?rev=1")
	for range mobileFeedTotal - mobileFeedPerDevice {
		hold(second)
	}
	busy(third, "/changes?after=cursor")
	close(j.release)
	for range mobileFeedTotal {
		wantError(t, <-done, 404, "not_found")
	}
	wantError(t, get(first, ""), 404, "not_found")
	if strings.Count(logs.String(), `"reason_code":"read_limit"`) != 1 {
		t.Fatal("expected one diagnostic for both read limits")
	}
}

type pacedFeedResponse struct {
	*httptest.ResponseRecorder
	deadline time.Time
	stalled  bool
}

func (w *pacedFeedResponse) SetWriteDeadline(d time.Time) error {
	w.deadline = d
	return nil
}

func (w *pacedFeedResponse) Write(p []byte) (int, error) {
	delay := time.Duration(len(p)) * time.Second / (16 << 10)
	if w.stalled || delay >= time.Until(w.deadline) {
		time.Sleep(time.Until(w.deadline))
		return 0, context.DeadlineExceeded
	}
	time.Sleep(delay)
	return w.ResponseRecorder.Write(p)
}

func TestMobileFeedWriteProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &pacedFeedResponse{ResponseRecorder: httptest.NewRecorder()}
		body := bytes.Repeat([]byte("x"), v.FeedAnswerBytes)
		start := time.Now()
		n, err := (mobileFeedWriter{w}).Write(body)
		if err != nil || n != len(body) || !bytes.Equal(w.Body.Bytes(), body) || time.Since(start) != 256*time.Second {
			t.Fatalf("4 MiB at 16 KiB/s: %d bytes in %v: %v", n, time.Since(start), err)
		}
	})
}

func TestMobileFeedStalledWritesReleaseSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) {
			cfg.MobileFeed = f.Reader{Store: &mobileFeedJournal{owner: auth.OwnerID}}
		})
		token := fixture.signIn()
		for range mobileFeedPerDevice + 1 {
			w := &pacedFeedResponse{ResponseRecorder: httptest.NewRecorder(), stalled: true}
			start := time.Now()
			fixture.handler.ServeHTTP(w, withBearer(httptest.NewRequest(http.MethodGet, feedURL, nil), token))
			if w.Code != http.StatusOK || time.Since(start) != 30*time.Second {
				t.Fatalf("stalled write: %d after %v", w.Code, time.Since(start))
			}
		}
	})
}
