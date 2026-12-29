package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/conversation"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

// pipeListener serves HTTP over in-memory pipes, so a WebSocket stream
// runs inside a synctest bubble on the real default timings.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// mobileWorkspaceSource is a small inventory: one headless session.
type mobileWorkspaceSource struct {
	mu      sync.Mutex
	loads   int
	release chan struct{}
	records []session.Record
}

func (s *mobileWorkspaceSource) ListSessions(ctx context.Context, _ string) ([]session.Record, error) {
	s.mu.Lock()
	s.loads++
	release, records := s.release, append([]session.Record(nil), s.records...)
	s.mu.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return records, nil
}

func (s *mobileWorkspaceSource) ListTerminals(context.Context, string, string) ([]terminal.Record, int, string, error) {
	return nil, 0, "", nil
}

func (s *mobileWorkspaceSource) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads
}

type mobileWorkspaceFixture struct {
	t       *testing.T
	f       *mobileHTTPFixture
	source  *mobileWorkspaceSource
	manager *workspace.Manager
	handler http.Handler
	client  *http.Client
}

// newMobileWorkspaceFixture serves the workspace stream behind the gate.
// It runs inside the caller's synctest bubble.
func newMobileWorkspaceFixture(t *testing.T) *mobileWorkspaceFixture {
	t.Helper()
	ensureMobileOpen(t, "GET /v1/workspace/stream")
	f := newMobileHTTPFixture(t, true, nil)
	source := &mobileWorkspaceSource{records: []session.Record{{ID: "s1", Title: "Title", Status: session.StateReady, LaunchMode: session.LaunchHeadless,
		RuntimeReachable: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}}}
	manager, err := workspace.NewManager(t.Context(), source, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	workspaceAPI{manager: manager, sessions: sessionAPI{auth: f.authAPI()}}.register(mux)
	return serveMobileWorkspace(t, f, source, manager, mux)
}

func serveMobileWorkspace(t *testing.T, f *mobileHTTPFixture, source *mobileWorkspaceSource, manager *workspace.Manager, mux *http.ServeMux) *mobileWorkspaceFixture {
	t.Helper()
	handler := mobileGate{service: f.service, mux: mux, available: true, next: mux}
	listener := newPipeListener()
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		manager.Close()
	})
	return &mobileWorkspaceFixture{t: t, f: f, source: source, manager: manager, handler: handler,
		client: &http.Client{Transport: &http.Transport{DialContext: listener.dial}}}
}

// ensureMobileOpen opens a route to devices for the test if the route
// table does not open it yet.
func ensureMobileOpen(t *testing.T, pattern string) {
	t.Helper()
	if mobileRoutePolicy[pattern] == mobileOpen {
		return
	}
	previous, known := mobileRoutePolicy[pattern]
	mobileRoutePolicy[pattern] = mobileOpen
	t.Cleanup(func() {
		if known {
			mobileRoutePolicy[pattern] = previous
		} else {
			delete(mobileRoutePolicy, pattern)
		}
	})
}

func (w *mobileWorkspaceFixture) dial(token, protocol string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(w.t.Context(), "http://pandbox/v1/workspace/stream", &websocket.DialOptions{
		HTTPClient: w.client, Subprotocols: []string{protocol}, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
}

// open connects a device and sends its subscribe frame.
func (w *mobileWorkspaceFixture) open(token string) *websocket.Conn {
	w.t.Helper()
	conn, _, err := w.dial(token, workspace.MobileSubprotocol)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { conn.CloseNow() })
	if err := conn.Write(w.t.Context(), websocket.MessageText, []byte(`{"type":"subscribe"}`)); err != nil {
		w.t.Fatal(err)
	}
	return conn
}

type deviceFrame struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

// readFrame reads one frame or returns the close status of the stream.
func readFrame(t *testing.T, conn *websocket.Conn) (deviceFrame, websocket.StatusCode, error) {
	t.Helper()
	_, payload, err := conn.Read(t.Context())
	if err != nil {
		return deviceFrame{}, websocket.CloseStatus(err), err
	}
	var frame deviceFrame
	if err := json.Unmarshal(payload, &frame); err != nil {
		t.Fatalf("frame %s: %v", payload, err)
	}
	return frame, -1, nil
}

// readUntilClosed reads frames until the stream ends and returns its
// close status with the frames read.
func readUntilClosed(t *testing.T, conn *websocket.Conn) (websocket.StatusCode, []deviceFrame) {
	t.Helper()
	var frames []deviceFrame
	for {
		frame, status, err := readFrame(t, conn)
		if err != nil {
			return status, frames
		}
		frames = append(frames, frame)
	}
}

func (w *mobileWorkspaceFixture) deviceID(token string) string {
	w.t.Helper()
	principal, err := w.f.service.AuthenticateMobile(context.Background(), token)
	if err != nil {
		w.t.Fatal(err)
	}
	return principal.Device.ID
}

func (w *mobileWorkspaceFixture) revoke(token string) {
	w.t.Helper()
	if err := w.f.store.RevokeMobileDevice(context.Background(), auth.OwnerID, w.deviceID(token), time.Now(), auth.MobileRevocation("owner_revoked")); err != nil {
		w.t.Fatal(err)
	}
}

// The subprotocol is the one of the verified credential: a device asking
// for the web's is told its own, and the web's answer is unchanged.
func TestMobileWorkspaceHandshake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newMobileWorkspaceFixture(t)
		token := w.f.signIn()
		_, response, err := w.dial(token, workspace.Subprotocol)
		if err == nil || response == nil || response.StatusCode != http.StatusUpgradeRequired || response.Header.Get("Sec-WebSocket-Protocol") != workspace.MobileSubprotocol {
			t.Fatalf("device with the web subprotocol: %v %+v", err, response)
		}
		conn := w.open(token)
		frame, _, err := readFrame(t, conn)
		if err != nil || frame.Type != "snapshot.begin" || conn.Subprotocol() != workspace.MobileSubprotocol {
			t.Fatalf("first frame %+v (%s): %v", frame, conn.Subprotocol(), err)
		}
		browser := withBrowser(httptest.NewRequest(http.MethodGet, "/v1/workspace/stream", nil), w.f.browser, true)
		browser.Header.Set("Sec-WebSocket-Protocol", workspace.MobileSubprotocol)
		result := httptest.NewRecorder()
		w.handler.ServeHTTP(result, browser)
		if result.Code != http.StatusUpgradeRequired || result.Header().Get("Sec-WebSocket-Protocol") != workspace.Subprotocol {
			t.Fatalf("browser with the mobile subprotocol: %d %q", result.Code, result.Header().Get("Sec-WebSocket-Protocol"))
		}
	})
}

// Only a service token is exempt from the origin check: a cookie with any
// other Authorization value is checked as a browser.
func TestWorkspaceOriginExemptionFollowsTheCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newMobileWorkspaceFixture(t)
		request := withBrowser(httptest.NewRequest(http.MethodGet, "/v1/workspace/stream", nil), w.f.browser, false)
		request.Header.Set("Origin", "https://evil.example")
		request.Header.Set("Authorization", "Basic eDp5")
		request.Header.Set("Sec-WebSocket-Protocol", workspace.Subprotocol)
		result := httptest.NewRecorder()
		w.handler.ServeHTTP(result, request)
		wantError(t, result, http.StatusForbidden, "origin_forbidden")
		service := httptest.NewRequest(http.MethodGet, "/v1/workspace/stream", nil)
		service.Header.Set("Origin", "https://evil.example")
		service.Header.Set("Authorization", "Bearer not-a-service-token")
		service.Header.Set("Sec-WebSocket-Protocol", workspace.Subprotocol)
		result = httptest.NewRecorder()
		w.handler.ServeHTTP(result, service)
		wantError(t, result, http.StatusUnauthorized, "unauthorized")
	})
}

// A frame the contract does not allow ends the stream with 1002 and does
// nothing else: resync and statistics are not offered to a device.
func TestMobileWorkspaceProtocolViolations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newMobileWorkspaceFixture(t)
		token := w.f.signIn()
		for _, control := range []string{`{"type":"resync"}`, `{"type":"statistics.subscribe"}`, `{"type":"statistics.unsubscribe"}`, `{"type":"other"}`, `not json`} {
			conn := w.open(token)
			device := follow(t, conn)
			device.until(t, "snapshot.end")
			loads := w.source.loadCount()
			if err := conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"heartbeat"}`)); err != nil {
				t.Fatal(err)
			}
			if err := conn.Write(t.Context(), websocket.MessageText, []byte(control)); err != nil {
				t.Fatal(err)
			}
			if status, _ := device.end(); status != websocket.StatusProtocolError {
				t.Fatalf("%s closed with %d", control, status)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if w.source.loadCount() != loads {
				t.Fatalf("%s reloaded the owner", control)
			}
		}
		// A first frame other than subscribe is a violation too.
		conn, _, err := w.dial(token, workspace.MobileSubprotocol)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.CloseNow()
		_ = conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"heartbeat"}`))
		if status, _ := readUntilClosed(t, conn); status != websocket.StatusProtocolError {
			t.Fatalf("first frame heartbeat closed with %d", status)
		}
		// The contract is text: valid JSON in a binary message is a
		// violation, as the first frame and later.
		binary, _, err := w.dial(token, workspace.MobileSubprotocol)
		if err != nil {
			t.Fatal(err)
		}
		defer binary.CloseNow()
		_ = binary.Write(t.Context(), websocket.MessageBinary, []byte(`{"type":"subscribe"}`))
		if status, _ := readUntilClosed(t, binary); status != websocket.StatusProtocolError {
			t.Fatalf("binary subscribe closed with %d", status)
		}
		later := w.open(token)
		device := follow(t, later)
		device.until(t, "snapshot.end")
		_ = later.Write(t.Context(), websocket.MessageBinary, []byte(`{"type":"heartbeat"}`))
		if status, _ := device.end(); status != websocket.StatusProtocolError {
			t.Fatalf("binary heartbeat closed with %d", status)
		}
		// No subscribe within 5 seconds is no part of the contract: the
		// transport just closes, without a code.
		silent, _, err := w.dial(token, workspace.MobileSubprotocol)
		if err != nil {
			t.Fatal(err)
		}
		defer silent.CloseNow()
		started := time.Now()
		if status, frames := readUntilClosed(t, silent); status == websocket.StatusProtocolError || len(frames) != 0 || time.Since(started) > 6*time.Second {
			t.Fatalf("silent stream: status %d, %d frames after %s", status, len(frames), time.Since(started))
		}
	})
}

// follower reads a stream continuously, as a device does, and reports
// how it ended. In-memory pipes have no buffer: a device that stops
// reading blocks the server's next write.
type follower struct {
	mu     sync.Mutex
	frames []deviceFrame
	done   chan struct{}
	status websocket.StatusCode
	ended  time.Time
}

func follow(t *testing.T, conn *websocket.Conn) *follower {
	f := &follower{done: make(chan struct{})}
	go func() {
		defer close(f.done)
		for {
			_, payload, err := conn.Read(context.Background())
			if err != nil {
				f.status, f.ended = websocket.CloseStatus(err), time.Now()
				return
			}
			var frame deviceFrame
			_ = json.Unmarshal(payload, &frame)
			f.mu.Lock()
			f.frames = append(f.frames, frame)
			f.mu.Unlock()
		}
	}()
	return f
}

// until waits for a frame of the type.
func (f *follower) until(t *testing.T, frameType string) {
	t.Helper()
	for {
		synctest.Wait()
		f.mu.Lock()
		found := false
		for _, frame := range f.frames {
			found = found || frame.Type == frameType
		}
		f.mu.Unlock()
		select {
		case <-f.done:
			if !found {
				t.Fatalf("stream ended with %d before %s", f.status, frameType)
			}
		default:
		}
		if found {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (f *follower) end() (websocket.StatusCode, time.Time) {
	<-f.done
	return f.status, f.ended
}

func readUntilBegin(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	frame, status, err := readFrame(t, conn)
	if err != nil || frame.Type != "snapshot.begin" {
		t.Fatalf("first frame %+v status %d: %v", frame, status, err)
	}
}

// A revoked device stops receiving data within the default recheck period
// and budget, wherever the stream is: still subscribing, or with a write
// blocked on a device that does not read.
func TestMobileWorkspaceEndsForARevokedDevice(t *testing.T) {
	limit := mobileRevalidateEvery + mobileRevalidateTimeout
	t.Run("before the subscription completes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newMobileWorkspaceFixture(t)
			w.source.release = make(chan struct{})
			token := w.f.signIn()
			conn, _, err := w.dial(token, workspace.MobileSubprotocol)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			// The subscription waits for a load the source holds; the
			// recheck finds the device revoked meanwhile.
			time.Sleep(4 * time.Second)
			w.revoke(token)
			revoked := time.Now()
			if err := conn.Write(t.Context(), websocket.MessageText, []byte(`{"type":"subscribe"}`)); err != nil {
				t.Fatal(err)
			}
			status, frames := readUntilClosed(t, conn)
			if status != websocket.StatusPolicyViolation || len(frames) != 0 || time.Since(revoked) > limit {
				t.Fatalf("status %d, %d frames, after %s", status, len(frames), time.Since(revoked))
			}
		})
	})
	// The stream runs and passes its first recheck; then the device is
	// revoked, the store stops answering and the device stops reading, so
	// the next write blocks. The recheck ends the stream before that
	// write's own budget would, and within the revocation bound.
	blocked := func(t *testing.T, revoke bool) {
		w := newMobileWorkspaceFixture(t)
		token := w.f.signIn()
		conn := w.open(token)
		for {
			frame, _, err := readFrame(t, conn)
			if err != nil {
				t.Fatal(err)
			}
			if frame.Type == "heartbeat" {
				break
			}
		}
		time.Sleep(time.Second)
		if revoke {
			w.revoke(token)
			w.f.store.mu.Lock()
			w.f.store.stallDeviceReads = true
			w.f.store.mu.Unlock()
		}
		revoked := time.Now()
		// Next heartbeat at +4 s blocks; the recheck at +4 s waits out its
		// budget; the blocked write alone would end at +7 s.
		time.Sleep(mobileRevalidateEvery - time.Second + mobileRevalidateTimeout + 500*time.Millisecond)
		synctest.Wait()
		connections := w.manager.Stats().Connections
		switch {
		case revoke && connections != 0:
			t.Fatalf("the revoked stream is still subscribed after %s", time.Since(revoked))
		case !revoke && connections != 1:
			t.Fatal("without a revocation the blocked write ended the stream as early")
		}
		if revoke && time.Since(revoked) > mobileRevocationBound {
			t.Fatalf("ended after %s", time.Since(revoked))
		}
	}
	t.Run("with a blocked write and a stalled recheck", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { blocked(t, true) })
	})
	t.Run("control: the same blocked write without a revocation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { blocked(t, false) })
	})
	t.Run("on the default timings with a reading device", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newMobileWorkspaceFixture(t)
			token := w.f.signIn()
			// Both timers tick every 5s. Offset the device recheck so it
			// cannot cancel a heartbeat write before the close frame is sent.
			time.Sleep(time.Second)
			device := follow(t, w.open(token))
			device.until(t, "snapshot.end")
			time.Sleep(2 * time.Second)
			w.revoke(token)
			revoked := time.Now()
			status, ended := device.end()
			if status != websocket.StatusPolicyViolation || ended.Sub(revoked) > 10*time.Second {
				t.Fatalf("status %d after %s", status, ended.Sub(revoked))
			}
		})
	})
}

// The token's expiry ends the stream at that time, also during the
// subscribe read and with a blocked write.
func TestMobileWorkspaceEndsAtTheTokenExpiry(t *testing.T) {
	expireIn := func(w *mobileWorkspaceFixture, token string, d time.Duration) {
		id := w.deviceID(token)
		w.f.store.mu.Lock()
		device := w.f.store.devices[id]
		device.ExpiresAt = time.Now().Add(d)
		w.f.store.devices[device.ID] = device
		w.f.store.mu.Unlock()
	}
	t.Run("before the subscription completes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newMobileWorkspaceFixture(t)
			w.source.release = make(chan struct{})
			token := w.f.signIn()
			expireIn(w, token, 3*time.Second)
			started := time.Now()
			conn := w.open(token)
			status, frames := readUntilClosed(t, conn)
			if status != websocket.StatusPolicyViolation || len(frames) != 0 || time.Since(started) > 3*time.Second {
				t.Fatalf("status %d, %d frames after %s", status, len(frames), time.Since(started))
			}
		})
	})
	t.Run("with a blocked write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newMobileWorkspaceFixture(t)
			token := w.f.signIn()
			expireIn(w, token, 2*time.Second)
			conn := w.open(token)
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if stats := w.manager.Stats(); stats.Connections != 0 {
				t.Fatal("the stream outlived its token")
			}
			if _, frames := readUntilClosed(t, conn); len(frames) != 0 {
				t.Fatalf("%d frames after the expiry", len(frames))
			}
		})
	})
}

// A recheck that cannot be made is temporary: 1013, not 1008.
func TestMobileWorkspaceStorageFailureIsTemporary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newMobileWorkspaceFixture(t)
		token := w.f.signIn()
		// Keep the failing recheck one second after the heartbeat write
		// so the transport stays open for the close frame.
		time.Sleep(time.Second)
		device := follow(t, w.open(token))
		device.until(t, "snapshot.end")
		w.f.store.mu.Lock()
		w.f.store.deviceReadErr = errors.New("storage unavailable")
		w.f.store.mu.Unlock()
		if status, _ := device.end(); status != websocket.StatusTryAgainLater {
			t.Fatalf("storage failure closed with %d", status)
		}
	})
}

// A new stream of the device replaces the old one, whose write may be
// blocked; a refused new stream leaves the old one alone.
func TestMobileWorkspaceStreamIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newMobileWorkspaceFixture(t)
		token := w.f.signIn()
		refused, _, err := w.dial(token, workspace.MobileSubprotocol)
		if err != nil {
			t.Fatal(err)
		}
		defer refused.CloseNow()
		old := w.open(token)
		readUntilBegin(t, old)
		_ = refused.Write(t.Context(), websocket.MessageText, []byte(`{"type":"resync"}`))
		if status, _ := readUntilClosed(t, refused); status != websocket.StatusProtocolError {
			t.Fatalf("refused stream: %d", status)
		}
		// The old stream lives on and is now blocked writing the rest of
		// its snapshot.
		synctest.Wait()
		if w.manager.Stats().Connections != 1 {
			t.Fatalf("connections = %d", w.manager.Stats().Connections)
		}
		fresh := w.open(token)
		readUntilBegin(t, fresh)
		synctest.Wait()
		if w.manager.Stats().Connections != 1 {
			t.Fatalf("connections after replacement = %d", w.manager.Stats().Connections)
		}
		status, _ := readUntilClosed(t, old)
		if status != statusReplaced && status != -1 {
			t.Fatalf("old stream closed with %d", status)
		}
		frame, _, err := readFrame(t, fresh)
		if err != nil || frame.Type == "" {
			t.Fatalf("new stream: %+v %v", frame, err)
		}
	})
}

// A replaced stream that is not blocked hears why: 4001.
func TestMobileWorkspaceReplacedStreamHearsWhy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newMobileWorkspaceFixture(t)
		token := w.f.signIn()
		old := follow(t, w.open(token))
		old.until(t, "snapshot.end")
		fresh := w.open(token)
		readUntilBegin(t, fresh)
		if status, _ := old.end(); status != statusReplaced {
			t.Fatalf("old stream closed with %d", status)
		}
		if !strings.Contains(fresh.Subprotocol(), "mobile") {
			t.Fatal("new stream protocol")
		}
	})
}

// The runner's notification on a confirmed save is tested in conversation.
// Model that boundary here with the real HTTP handlers and both sockets.
type questionStreamSource struct {
	*mobileWorkspaceSource
	questionFixture
	manager       *workspace.Manager
	answered      atomic.Bool
	hold, release chan struct{}
}

func (s *questionStreamSource) SessionConversations(ctx context.Context, _ string, _ []string) (map[string]workspace.SessionConversation, error) {
	card := workspace.SessionConversation{Mode: "solo", AsksQuestions: true}
	if !s.answered.Load() {
		card.OpenQuestions = []int64{17}
	}
	if s.hold != nil && s.loadCount() == 2 && len(card.OpenQuestions) > 0 {
		close(s.hold)
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return map[string]workspace.SessionConversation{"sandbox": card}, nil
}

func (s *questionStreamSource) AnswerQuestion(ctx context.Context, in conversation.AnswerRequest) (conversation.Message, error) {
	s.answered.Store(true)
	s.manager.InvalidateConversations(in.OwnerID, "sandbox")
	return s.questionFixture.AnswerQuestion(ctx, in)
}

func (s *questionStreamSource) Questions(ctx context.Context, owner string) (conversation.QuestionList, error) {
	list, err := s.questionFixture.Questions(ctx, owner)
	if s.answered.Load() {
		list.Closed, list.Open = list.Open, nil
		list.Closed[0].State = conversation.QuestionAnswered
	}
	return list, err
}

func TestQuestionAnswerSignalsBothWorkspaceStreams(t *testing.T) {
	for _, name := range []string{"idle", "during refresh"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testAnswerSignal(t, name == "during refresh") })
		})
	}
}

func testAnswerSignal(t *testing.T, duringRefresh bool) {
	f := newMobileHTTPFixture(t, true, nil)
	token := f.signIn()
	source := &questionStreamSource{mobileWorkspaceSource: &mobileWorkspaceSource{records: []session.Record{{
		ID: "sandbox", Title: "Test", Status: session.StateReady, LaunchMode: session.LaunchHeadless, RuntimeReachable: true, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}}}}
	if duringRefresh {
		source.hold, source.release = make(chan struct{}), make(chan struct{})
	}
	manager, err := workspace.NewManager(t.Context(), source, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	source.manager = manager
	mux := http.NewServeMux()
	workspaceAPI{manager: manager, sessions: sessionAPI{auth: f.authAPI()}}.register(mux)
	questionAPI{service: source, auth: f.authAPI()}.register(mux)
	w := serveMobileWorkspace(t, f, source.mobileWorkspaceSource, manager, mux)
	phone := w.open(token)
	browser := w.openBrowser()
	next := func(c *websocket.Conn, kind string) deviceFrame {
		t.Helper()
		for {
			frame, _, err := readFrame(t, c)
			if err != nil {
				t.Fatal(err)
			}
			if frame.Type == "heartbeat" {
				t.Fatalf("no %s before the 5s tick", kind)
			}
			if frame.Type == kind || frame.Kind == kind && frame.ID == "sandbox" {
				return frame
			}
		}
	}
	for _, c := range []*websocket.Conn{phone, browser} {
		frame := next(c, "session")
		if !strings.Contains(string(frame.Data), `"open_questions":[17]`) {
			t.Fatalf("initial card: %s", frame.Data)
		}
		next(c, "snapshot.end")
	}
	if source.hold != nil {
		manager.Invalidate(auth.OwnerID)
		select {
		case <-source.hold:
		case <-time.After(time.Second):
			t.Fatal("refresh did not start")
		}
	}
	time.Sleep(150 * time.Millisecond)
	req := withBrowser(jsonRequest(http.MethodPost, mobileAnswerPath, map[string]int{"choice": 1}), f.browser, true)
	req.Header.Set("Idempotency-Key", "reply")
	result := httptest.NewRecorder()
	w.handler.ServeHTTP(result, req)
	accepted := time.Now()
	if result.Code != 202 {
		t.Fatalf("answer = %d %s", result.Code, result.Body)
	}
	for label, c := range map[string]*websocket.Conn{"mobile": phone, "web": browser} {
		frame := next(c, "conversation_list")
		elapsed := time.Since(accepted)
		t.Logf("202 to %s signal: %s", label, elapsed)
		if frame.Type != "resource.upsert" || elapsed > 400*time.Millisecond {
			t.Fatalf("%s signal at %s: %+v", label, elapsed, frame)
		}
	}
	get := httptest.NewRecorder()
	w.handler.ServeHTTP(get, withBearer(httptest.NewRequest(http.MethodGet, "/v1/questions", nil), token))
	var list conversation.QuestionList
	if get.Code != 200 || json.Unmarshal(get.Body.Bytes(), &list) != nil || len(list.Open) != 0 || len(list.Closed) != 1 || list.Closed[0].Number != 17 {
		t.Fatalf("GET after signal: %d %s", get.Code, get.Body)
	}
	if source.release != nil {
		close(source.release)
	}
	for _, c := range []*websocket.Conn{phone, browser} {
		frame := next(c, "session")
		if strings.Contains(string(frame.Data), `"open_questions"`) || time.Since(accepted) > time.Second {
			t.Fatalf("stale session after %s: %s", time.Since(accepted), frame.Data)
		}
	}
	t.Logf("202 to both updated sessions: %s", time.Since(accepted))
}

func (w *mobileWorkspaceFixture) openBrowser() *websocket.Conn {
	t := w.t
	t.Helper()
	browser, _, err := websocket.Dial(t.Context(), "http://pandbox.example/v1/workspace/stream", &websocket.DialOptions{
		HTTPClient: w.client, Subprotocols: []string{workspace.Subprotocol},
		HTTPHeader: http.Header{"Origin": {mobileHTTPOrigin}, "Cookie": {auth.SessionCookieName + "=" + w.f.browser}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { browser.CloseNow() })
	if err := browser.Write(t.Context(), websocket.MessageText, []byte(`{"type":"subscribe"}`)); err != nil {
		t.Fatal(err)
	}
	return browser
}
