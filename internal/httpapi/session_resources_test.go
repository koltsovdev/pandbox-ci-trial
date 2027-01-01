package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/resources"
	"github.com/koltsovdev/pandbox/internal/session"
)

type sandboxMeasurements struct {
	statisticsStreamSource
	err error
}

func (s *sandboxMeasurements) Statistics(ctx context.Context, owner, id string, period resources.Range) (resources.Statistics, error) {
	if id != "s1" || period.Duration != time.Hour || period.Coarse {
		panic("unexpected sandbox or time range")
	}
	stats, _ := s.statisticsStreamSource.Statistics(ctx, owner, id, period)
	return stats, s.err
}

// A keepalive can write again after synctest.Wait returns. Inspect a copy
// of the response while holding the same lock as the writer.
type resourceStream struct {
	openStream
	mu sync.Mutex
}

func (s *resourceStream) Header() http.Header { return s.result.Header() }

func (s *resourceStream) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result.WriteHeader(code)
}

func (s *resourceStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result.Write(p)
}

func (s *resourceStream) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result.Flush()
}

func (s *resourceStream) snapshot() (http.Header, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.result.Header().Clone(), s.result.Body.String(), s.result.Flushed
}

func TestSandboxResourceEvents(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		source := &sandboxMeasurements{statisticsStreamSource: statisticsStreamSource{saved: make(chan struct{}, 1)}}
		feed := newStatisticsFeed(ctx, source, nil)
		repo := &metadataHTTPStore{record: secretSession()}
		sessions, err := session.NewService(repo, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
		if err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		resourceAPI{sessions: sessionAPI{service: sessions, auth: f.authAPI()}, feed: feed}.register(mux)
		handler := mobileGate{service: f.service, mux: mux, available: true, next: mux}
		const path = "/v1/sessions/s1/resources/events"
		request := func(path string) *http.Request {
			return withBearer(httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx), token)
		}
		start := func(r *http.Request) *resourceStream {
			child, stop := context.WithCancel(ctx)
			stream := &resourceStream{openStream: openStream{
				done: make(chan struct{}), result: httptest.NewRecorder(), cancel: stop,
			}}
			go func() { defer close(stream.done); handler.ServeHTTP(stream, r.WithContext(child)) }()
			stillOpen(t, &stream.openStream, "first measurement")
			header, body, flushed := stream.snapshot()
			if !flushed || !strings.HasPrefix(body, "event: resources\ndata: ") || !feed.active() ||
				header.Get("Content-Type") != "text/event-stream" || header.Get("Cache-Control") != "no-store" || header.Get("X-Accel-Buffering") != "no" {
				t.Fatalf("first event = %v %s", header, body)
			}
			return stream
		}
		ended := func(s *resourceStream, frame string) {
			awaitEnd(t, &s.openStream, mobileRevocationBound)
			if feed.active() || !strings.HasSuffix(s.result.Body.String(), frame) {
				t.Fatalf("listeners left=%t, stream=%s", feed.active(), s.result.Body)
			}
		}

		for _, closed := range []string{"/v1/settings/statistics", "/v1/resources/current", "/v1/resources/history"} {
			wantError(t, serveWith(handler, request(closed)), 403, "mobile_route_forbidden")
		}
		wantError(t, serveWith(handler, withBearer(request(path), "service-token")), 403, "browser_owner_required")
		wantError(t, serveWith(handler, request("/v1/sessions/missing/resources/events")), 404, "not_found")
		repo.record.OwnerID = "other"
		wantError(t, serveWith(handler, request(path)), 404, "not_found")
		repo.record = secretSession()
		if source.calls.Load() != 0 || feed.active() {
			t.Fatal("looked up statistics or kept a watcher for an unknown session")
		}

		stream := start(request(path))
		time.Sleep(15 * time.Second)
		stillOpen(t, &stream.openStream, "keepalive")
		_, body, _ := stream.snapshot()
		if !strings.HasSuffix(body, ": keepalive\n\n") || source.calls.Load() != 1 {
			t.Fatal("keepalive polled the source or was missing")
		}
		source.saved <- struct{}{}
		stillOpen(t, &stream.openStream, "second measurement")
		_, body, _ = stream.snapshot()
		if strings.Count(body, "event: resources\n") != 2 || source.calls.Load() != 2 {
			t.Fatal(body)
		}
		repo.record.Status = session.StateDeleted
		source.saved <- struct{}{}
		ended(stream, "event: end\ndata: {}\n\n")
		repo.record = secretSession()

		stream = start(withBrowser(httptest.NewRequest(http.MethodGet, path, nil), f.browser, false))
		source.err = errors.New(mobileSecret)
		source.saved <- struct{}{}
		ended(stream, "event: error\ndata: {\"code\":\"source_unavailable\",\"retryable\":true}\n\n")
		source.err = nil
		stream = start(request(path))
		stream.cancel()
		ended(stream, "")
		func() {
			for i := 0; i < mobileStreamsPerDevice; i++ {
				release, ok := mobileStreamSlots.acquire(deviceID(token))
				if !ok {
					t.Fatal("slot leaked")
				}
				defer release()
			}
			denied := serveWith(handler, request(path))
			wantError(t, denied, 429, "too_many_streams")
			if denied.Header().Get("Retry-After") == "" || feed.active() {
				t.Fatal("invalid stream refusal")
			}
		}()
		stream = start(request(path))
		if err := f.service.RevokeMobileDevice(ctx, auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
		ended(stream, "")
	})
}
