package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
)

// mobileStreamHandler serves the conversation API over the fixture behind
// the gate. The browser's recheck period is an hour: a device must be
// rechecked on its own fixed period, whatever the handler's.
func mobileStreamHandler(f *mobileHTTPFixture, fixture *pairServiceFixture, slots *deviceSlots) http.Handler {
	return mobileStreamHandlerWith(f, fixture, slots, 3*time.Second)
}

func mobileStreamHandlerWith(f *mobileHTTPFixture, service ConversationService, slots *deviceSlots, keepalive time.Duration) http.Handler {
	mux := http.NewServeMux()
	conversationAPI{service: service, sessions: sessionAPI{auth: f.authAPI()}, keepalive: keepalive, revalidate: time.Hour, streams: slots}.register(mux)
	return mobileGate{service: f.service, mux: mux, available: true, next: mux}
}

type openStream struct {
	result *httptest.ResponseRecorder
	done   chan struct{}
	cancel context.CancelFunc
}

func startStream(handler http.Handler, token string) *openStream {
	return startStreamTo(handler, token, httptest.NewRecorder(), "")
}

// startStreamTo serves the stream into w; lastEventID resumes it.
func startStreamTo(handler http.Handler, token string, w http.ResponseWriter, lastEventID string) *openStream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &openStream{done: make(chan struct{}), cancel: cancel}
	if recorder, ok := w.(*httptest.ResponseRecorder); ok {
		s.result = recorder
	} else {
		s.result = w.(*slowWriter).ResponseRecorder
	}
	r := withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/events", nil).WithContext(ctx), token)
	if lastEventID != "" {
		r.Header.Set("Last-Event-ID", lastEventID)
	}
	go func() { defer close(s.done); handler.ServeHTTP(w, r) }()
	return s
}

// awaitEnd waits, in the bubble's time, for the stream to end and fails
// once the bound has passed.
func awaitEnd(t *testing.T, s *openStream, bound time.Duration) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(bound + time.Millisecond):
		s.cancel()
		<-s.done
		t.Fatalf("stream still open after %v", bound)
	}
}

// stillOpen fails when the stream has ended.
func stillOpen(t *testing.T, s *openStream, what string) {
	t.Helper()
	synctest.Wait()
	select {
	case <-s.done:
		t.Fatalf("%s: stream ended: %d %s", what, s.result.Code, s.result.Body.String())
	default:
	}
}

// secretPair is a conversation whose snapshot carries markers in what a
// device must not receive: native and execution IDs, a running tool's
// input, the inbox and usage.
func secretPair(fixture *pairServiceFixture) {
	for index := range fixture.pair.Participants {
		p := &fixture.pair.Participants[index]
		p.ConversationID, p.ConversationStarted, p.ExecutionID = mobileSecret, true, mobileSecret
		p.ActiveTools = []conversation.ActiveTool{{ID: mobileSecret, Name: "Bash", Input: mobileSecret}}
	}
	fixture.pair.Inbox = []conversation.InboxEntry{{ID: mobileSecret, To: conversation.Primary, State: conversation.MessageAccepted}}
}

// wantNoSecrets fails when a device's stream carries anything of the
// events or of the conversation's snapshot.
func wantNoSecrets(t *testing.T, body string) {
	t.Helper()
	for _, marker := range []string{mobileSecret, `"type"`, `"text"`, "participants", "execution_id", "state_seq", "active_tools", "inbox"} {
		if strings.Contains(body, marker) {
			t.Fatalf("a device's stream carries %q:\n%s", marker, body)
		}
	}
}

// A quiet stream ends after the device is revoked; the next request gets
// a typed 401. The recheck does not record last use.
func TestMobileQuietStreamEndsWhenTheDeviceIsRevoked(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		handler := mobileStreamHandler(f, fixture, newDeviceSlots(mobileStreamsPerDevice))
		stream := startStream(handler, token)
		synctest.Wait()
		f.store.mu.Lock()
		touched := f.store.devices[deviceID(token)].LastUsedAt
		f.store.mu.Unlock()
		// Several rechecks pass while the device is valid.
		time.Sleep(35 * time.Second)
		stillOpen(t, stream, "valid device")
		f.store.mu.Lock()
		if got := f.store.devices[deviceID(token)].LastUsedAt; touched == nil || got == nil || !got.Equal(*touched) {
			t.Errorf("a recheck recorded last use: %v -> %v", touched, got)
		}
		f.store.mu.Unlock()
		if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
		awaitEnd(t, stream, mobileRevocationBound)
		if fixture.released.Load() == 0 {
			t.Fatal("the waiter was not released")
		}
		if got := stream.result.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q", got)
		}
		next := httptest.NewRecorder()
		handler.ServeHTTP(next, withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/events", nil), token))
		wantMobile401(t, next, "revoked")
	})
}

// A device's stream signals each batch of stored events with its last
// seq, nothing of the events, and ends after revocation without writing a
// frame once it has ended.
func TestMobileActiveStreamSignalsAndEndsWhenTheDeviceIsRevoked(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		secretPair(fixture)
		for seq := uint64(1); seq <= 450; seq++ {
			fixture.events = append(fixture.events, conversation.Event{Seq: seq, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": mobileSecret}})
		}
		fixture.pair.EventSeq = 450
		stream := startStream(mobileStreamHandler(f, fixture, newDeviceSlots(mobileStreamsPerDevice)), token)
		stop := make(chan struct{})
		go func() {
			for seq := uint64(451); ; seq++ {
				select {
				case <-stop:
					return
				case <-time.After(500 * time.Millisecond):
				}
				fixture.publish(conversation.Event{Seq: seq, Type: conversation.EventAgentText, Role: conversation.Primary, Data: map[string]any{"text": mobileSecret}}, false)
			}
		}()
		time.Sleep(4 * time.Second)
		if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
		awaitEnd(t, stream, mobileRevocationBound)
		close(stop)
		body := stream.result.Body.String()
		// The backlog is three batches of the stream's read: one signal each.
		for _, frame := range []string{"id: 200\nevent: conversation\ndata: {\"seq\":200}\n\n", "id: 400\nevent: conversation\ndata: {\"seq\":400}\n\n",
			"id: 450\nevent: conversation\ndata: {\"seq\":450}\n\n", "event: caught_up\ndata: {\"seq\":450}\n\n", "id: 451\nevent: conversation\ndata: {\"seq\":451}\n\n"} {
			if !strings.Contains(body, frame) {
				t.Fatalf("no frame %q in:\n%.600s", frame, body)
			}
		}
		if strings.Contains(body, "id: 1\n") || strings.Contains(body, "id: 199\n") {
			t.Fatalf("a frame per event:\n%.600s", body)
		}
		wantNoSecrets(t, body)
		// Events published after the stream ended were not written.
		written := stream.result.Body.Len()
		synctest.Wait()
		if stream.result.Body.Len() != written {
			t.Fatal("a frame was written after the stream ended")
		}
	})
}

// A terminal conversation's stream ends with a signal of the published
// seq, never its snapshot.
func TestMobileStreamEndsWithASignalOnly(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		secretPair(fixture)
		for seq := uint64(1); seq <= 3; seq++ {
			fixture.events = append(fixture.events, conversation.Event{Seq: seq, Type: conversation.EventAgentText, Data: map[string]any{"text": mobileSecret}})
		}
		fixture.pair.EventSeq, fixture.pair.Status = 3, conversation.StatusStopped
		stream := startStream(mobileStreamHandler(f, fixture, newDeviceSlots(mobileStreamsPerDevice)), token)
		awaitEnd(t, stream, time.Second)
		want := ": conversation events\n\nid: 3\nevent: conversation\ndata: {\"seq\":3}\n\nevent: caught_up\ndata: {\"seq\":3}\n\nevent: end\ndata: {\"seq\":3}\n\n"
		if body := stream.result.Body.String(); body != want {
			t.Fatalf("stream =\n%q\nwant\n%q", body, want)
		}
	})
}

// A cursor past what is published proves nothing: caught_up names the
// published seq, and later events are still signalled.
func TestMobileStreamDoesNotTrustTheClientCursor(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		fixture.events = []conversation.Event{{Seq: 1, Type: conversation.EventAgentText}, {Seq: 2, Type: conversation.EventAgentText}}
		fixture.pair.EventSeq = 2
		stream := startStreamTo(mobileStreamHandler(f, fixture, newDeviceSlots(mobileStreamsPerDevice)), token, httptest.NewRecorder(), "99")
		stillOpen(t, stream, "resumed")
		fixture.publish(conversation.Event{Seq: 3, Type: conversation.EventAgentText}, false)
		stillOpen(t, stream, "after a publication")
		stream.cancel()
		<-stream.done
		body := stream.result.Body.String()
		if !strings.Contains(body, "event: caught_up\ndata: {\"seq\":2}\n\n") || !strings.Contains(body, "id: 3\nevent: conversation\ndata: {\"seq\":3}\n\n") {
			t.Fatalf("stream =\n%s", body)
		}
	})
}

// raceWindowService publishes one event, once, between reading the
// conversation and subscribing, as the service can: the read conversation
// does not count it, and its publication wakes no one of this stream.
type raceWindowService struct {
	*pairServiceFixture
	once sync.Once
	next conversation.Event
}

func (s *raceWindowService) Events(ctx context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	raced, before := false, conversation.Conversation{}
	s.once.Do(func() {
		s.mu.Lock()
		before = s.pair
		s.mu.Unlock()
		s.publish(s.next, false)
		raced = true
	})
	events, wake, p, err := s.pairServiceFixture.Events(ctx, owner, id, after, limit)
	if raced {
		p = before
	}
	return events, wake, p, err
}

// A device resuming past the published seq is signalled an event
// published while the conversation was read, without a later event to
// wake it.
func TestMobileStreamResumeSeesAnEventPublishedWhileReading(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		fixture.events = []conversation.Event{{Seq: 1, Type: conversation.EventAgentText}, {Seq: 2, Type: conversation.EventAgentText}}
		fixture.pair.EventSeq = 2
		service := &raceWindowService{pairServiceFixture: fixture, next: conversation.Event{Seq: 3, Type: conversation.EventAgentText}}
		stream := startStreamTo(mobileStreamHandlerWith(f, service, newDeviceSlots(mobileStreamsPerDevice), 3*time.Second), token, httptest.NewRecorder(), "99")
		stillOpen(t, stream, "resumed")
		stream.cancel()
		<-stream.done
		body := stream.result.Body.String()
		if !strings.Contains(body, "id: 3\nevent: conversation\ndata: {\"seq\":3}\n\n") || !strings.Contains(body, "event: caught_up\ndata: {\"seq\":3}\n\n") {
			t.Fatalf("stream =\n%s", body)
		}
	})
}

// A device is never told a lower seq than it was: an event stored past
// what the read conversation counts as published is signalled once, and
// caught_up names it.
func TestMobileStreamDoesNotLowerASentSeq(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		fixture.events = []conversation.Event{{Seq: 1, Type: conversation.EventAgentText}, {Seq: 2, Type: conversation.EventAgentText}, {Seq: 3, Type: conversation.EventAgentText}}
		fixture.pair.EventSeq = 2
		stream := startStream(mobileStreamHandler(f, fixture, newDeviceSlots(mobileStreamsPerDevice)), token)
		stillOpen(t, stream, "open")
		stream.cancel()
		<-stream.done
		body := stream.result.Body.String()
		want := ": conversation events\n\nid: 3\nevent: conversation\ndata: {\"seq\":3}\n\nevent: caught_up\ndata: {\"seq\":3}\n\n"
		if body != want {
			t.Fatalf("stream =\n%q\nwant\n%q", body, want)
		}
	})
}

// laggingService answers every read after the first with conversation
// metadata that counts fewer published events than the journal holds, as a
// reader moving from the live snapshot to the stored conversation can; it
// records the cursor of every read.
type laggingService struct {
	*pairServiceFixture
	reads  []uint64
	lagged uint64
}

func (s *laggingService) Events(ctx context.Context, owner, id string, after uint64, limit int) ([]conversation.Event, <-chan struct{}, conversation.Conversation, error) {
	events, wake, p, err := s.pairServiceFixture.Events(ctx, owner, id, after, limit)
	s.mu.Lock()
	if len(s.reads) > 0 {
		p.EventSeq = s.lagged
	}
	s.reads = append(s.reads, after)
	s.mu.Unlock()
	return events, wake, p, err
}

// Within one stream a device is never told a seq below one caught_up
// confirmed: a later read whose conversation lags behind the confirmed
// cursor neither lowers it nor signals the backlog again.
func TestMobileStreamDoesNotLowerAConfirmedCursor(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		fixture := newPairServiceFixture()
		for seq := uint64(1); seq <= 300; seq++ {
			fixture.events = append(fixture.events, conversation.Event{Seq: seq, Type: conversation.EventAgentText})
		}
		fixture.pair.EventSeq = 300
		service := &laggingService{pairServiceFixture: fixture}
		stream := startStreamTo(mobileStreamHandlerWith(f, service, newDeviceSlots(mobileStreamsPerDevice), 3*time.Second), token, httptest.NewRecorder(), "300")
		stillOpen(t, stream, "resumed")
		// A wake without an event: the next read sees the lagging metadata.
		fixture.mu.Lock()
		wake := fixture.wake
		fixture.wake = make(chan struct{})
		fixture.mu.Unlock()
		close(wake)
		stillOpen(t, stream, "woken")
		stream.cancel()
		<-stream.done
		want := ": conversation events\n\nevent: caught_up\ndata: {\"seq\":300}\n\n"
		if body := stream.result.Body.String(); body != want {
			t.Fatalf("stream =\n%q\nwant\n%q", body, want)
		}
		service.mu.Lock()
		defer service.mu.Unlock()
		if len(service.reads) < 2 {
			t.Fatalf("reads = %v, the wake was not read", service.reads)
		}
		for _, after := range service.reads {
			if after != 300 {
				t.Fatalf("reads = %v, a read below the confirmed cursor", service.reads)
			}
		}
	})
}

// A device's cursor is a 63-bit sequence; past it the request is refused
// before any read.
func TestMobileStreamCursorIsSixtyThreeBits(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	handler := mobileStreamHandler(f, newPairServiceFixture(), newDeviceSlots(mobileStreamsPerDevice))
	for _, cursor := range []string{"9223372036854775808", "18446744073709551615"} {
		result := httptest.NewRecorder()
		// Bounded, so an accepted cursor ends the stream instead of hanging.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		r := withBearer(httptest.NewRequest(http.MethodGet, "/v1/conversations/p1/events", nil).WithContext(ctx), token)
		r.Header.Set("Last-Event-ID", cursor)
		handler.ServeHTTP(result, r)
		wantError(t, result, http.StatusBadRequest, "invalid_cursor")
	}
	synctest.Test(t, func(t *testing.T) {
		stream := startStreamTo(mobileStreamHandler(f, newPairServiceFixture(), newDeviceSlots(mobileStreamsPerDevice)), token, httptest.NewRecorder(), "9223372036854775807")
		stillOpen(t, stream, "the largest cursor")
		stream.cancel()
		<-stream.done
		if body := stream.result.Body.String(); !strings.Contains(body, "event: caught_up\ndata: {\"seq\":0}\n\n") {
			t.Fatalf("stream =\n%s", body)
		}
	})
}

// A stream ends at the token's fixed expiry.
func TestMobileStreamEndsAtTheTokenExpiry(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		expires := time.Now().Add(25 * time.Second)
		f.store.mu.Lock()
		device := f.store.devices[deviceID(token)]
		device.ExpiresAt = expires
		f.store.devices[deviceID(token)] = device
		f.store.mu.Unlock()
		stream := startStream(mobileStreamHandler(f, newPairServiceFixture(), newDeviceSlots(mobileStreamsPerDevice)), token)
		time.Sleep(time.Until(expires) - time.Second)
		stillOpen(t, stream, "before expiry")
		awaitEnd(t, stream, time.Second)
	})
}

// slowWriter is a client that takes a write until just before its
// deadline once it stalls, as a slow network does.
type slowWriter struct {
	*httptest.ResponseRecorder
	mu       sync.Mutex
	deadline time.Time
	stalled  atomic.Bool
}

func (w *slowWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deadline = deadline
	return nil
}

func (w *slowWriter) Write(b []byte) (int, error) {
	if w.stalled.Load() {
		w.mu.Lock()
		deadline := w.deadline
		w.mu.Unlock()
		time.Sleep(time.Until(deadline) - time.Millisecond)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseRecorder.Write(b)
}

func (w *slowWriter) Flush() {}

// The promise holds with the device's real periods: a revoked device loses
// its stream within mobileRevocationBound (10 s) even when the recheck
// takes its whole budget and a slow write is in progress when it ends.
func TestMobileRevocationBoundWithASlowRecheckAndWrite(t *testing.T) {
	if mobileRevocationBound != 10*time.Second {
		t.Fatalf("mobileRevocationBound = %v, the contract is 10s", mobileRevocationBound)
	}
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	synctest.Test(t, func(t *testing.T) {
		// A keepalive just before the recheck that ends the stream: its
		// write is in progress when the context ends.
		handler := mobileStreamHandlerWith(f, newPairServiceFixture(), newDeviceSlots(mobileStreamsPerDevice), 2*mobileRevalidateEvery+mobileRevalidateTimeout-100*time.Millisecond)
		writer := &slowWriter{ResponseRecorder: httptest.NewRecorder()}
		stream := startStreamTo(handler, token, writer, "")
		// The first recheck passes; then the device is revoked, the store
		// stops answering and the client becomes slow.
		time.Sleep(mobileRevalidateEvery + time.Second)
		stillOpen(t, stream, "valid device")
		if err := f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(token)); err != nil {
			t.Fatal(err)
		}
		f.store.mu.Lock()
		f.store.stallDeviceReads = true
		f.store.mu.Unlock()
		writer.stalled.Store(true)
		awaitEnd(t, stream, mobileRevocationBound)
		if !strings.Contains(stream.result.Body.String(), ": keepalive") {
			t.Fatal("the keepalive write was not in progress")
		}
	})
}

// One device holds a bounded number of streams; a closed stream frees its
// slot.
func TestMobileStreamsPerDeviceAreBounded(t *testing.T) {
	f := newMobileHTTPFixture(t, true, nil)
	token, other := f.signIn(), f.signIn()
	synctest.Test(t, func(t *testing.T) {
		handler := mobileStreamHandler(f, newPairServiceFixture(), newDeviceSlots(2))
		first, second := startStream(handler, token), startStream(handler, token)
		stillOpen(t, first, "first")
		stillOpen(t, second, "second")
		third := startStream(handler, token)
		awaitEnd(t, third, 0)
		wantError(t, third.result, http.StatusTooManyRequests, "too_many_streams")
		if third.result.Header().Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		// Another device has its own slots.
		elsewhere := startStream(handler, other)
		stillOpen(t, elsewhere, "another device")
		first.cancel()
		<-first.done
		again := startStream(handler, token)
		stillOpen(t, again, "a freed slot")
		for _, s := range []*openStream{second, elsewhere, again} {
			s.cancel()
			<-s.done
		}
	})
}
