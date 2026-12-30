package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/terminal"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type workspaceStreamSource struct{}

func (workspaceStreamSource) ListSessions(context.Context, string) ([]session.Record, error) {
	return []session.Record{{ID: "sandbox", Status: session.StateReady}}, nil
}

func (workspaceStreamSource) ListTerminals(context.Context, string, string) ([]terminal.Record, int, string, error) {
	return nil, 8, "next-tab-page", nil
}

func TestWorkspaceSubscribeStartsFullSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := workspace.DefaultConfig()
	cfg.HeartbeatEvery = 20 * time.Millisecond
	manager, err := workspace.NewManager(ctx, workspaceStreamSource{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	service, err := auth.NewService(browserDiagnosticRepository{})
	if err != nil {
		t.Fatal(err)
	}
	api := workspaceAPI{manager: manager, sessions: sessionAPI{auth: authAPI{service: service}}}
	server := httptest.NewServer(http.HandlerFunc(api.stream))
	defer server.Close()
	connect := func(t *testing.T, cursor string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, server.URL+"/v1/workspace/stream", &websocket.DialOptions{
			Subprotocols: []string{workspace.Subprotocol},
			HTTPHeader:   http.Header{"Cookie": {auth.SessionCookieName + "=browser-secret"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		request := map[string]string{"type": "subscribe"}
		if cursor != "" {
			request["cursor"] = cursor
		}
		if err := wsjson.Write(ctx, conn, request); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	read := func(t *testing.T, conn *websocket.Conn, kind string) workspace.Message {
		t.Helper()
		var frame workspace.Message
		if err := wsjson.Read(ctx, conn, &frame); err != nil || (kind != "" && frame.Type != kind) {
			t.Fatalf("frame %+v, want %s: %v", frame, kind, err)
		}
		return frame
	}
	t.Run("without_cursor", func(t *testing.T) {
		conn := connect(t, "")
		read(t, conn, "snapshot.begin")
		for read(t, conn, "").Type != "snapshot.end" {
		}
	})
	t.Run("legacy_cursor_after_interruption", func(t *testing.T) {
		const cursor = "last-frame-on-old-manager"
		first := connect(t, cursor)
		read(t, first, "snapshot.begin")
		read(t, first, "snapshot.chunk")
		first.CloseNow()

		second := connect(t, cursor)
		replacement := read(t, second, "snapshot.begin")
		if replacement.SnapshotID == "" {
			t.Fatalf("expected a snapshot identity, got %+v", replacement)
		}
		var pagination any
		for frame := read(t, second, ""); frame.Type != "snapshot.end"; frame = read(t, second, "") {
			if frame.Type != "snapshot.chunk" || frame.SnapshotID != replacement.SnapshotID || frame.SnapshotBoundary != replacement.SnapshotBoundary {
				t.Fatalf("unexpected snapshot frame %+v", frame)
			}
			if frame.Kind == "terminal_cursor" {
				pagination = frame.Data
			}
		}
		if pagination != "next-tab-page" {
			t.Fatalf("terminal pagination cursor = %v", pagination)
		}
		for _, control := range []string{"heartbeat", "resync"} {
			if err := wsjson.Write(ctx, second, map[string]string{"type": control, "cursor": "legacy"}); err != nil {
				t.Fatal(err)
			}
		}
		for read(t, second, "").Type != "heartbeat" {
		}
	})
}

func TestWorkspaceStreamWithPerformanceMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	manager, err := workspace.NewManager(ctx, workspaceStreamSource{}, workspace.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth, err = auth.NewService(browserDiagnosticRepository{})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordedFeedOpens{}
	cfg.Sessions, cfg.Workspace, cfg.FeedOpens = &session.Service{}, manager, sink
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The close handshake can finish before the handler records the stream.
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	diagnostics.FlushTraffic(nil)
	conn, _, err := websocket.Dial(ctx, server.URL+"/v1/workspace/stream", &websocket.DialOptions{
		Subprotocols: []string{workspace.Subprotocol},
		HTTPHeader:   http.Header{"Cookie": {auth.SessionCookieName + "=browser-secret"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if err := wsjson.Write(ctx, conn, workspace.Subscribe{Type: "subscribe"}); err != nil {
		t.Fatal(err)
	}
	var frame workspace.Message
	if err := wsjson.Read(ctx, conn, &frame); err != nil || frame.Type != "snapshot.begin" {
		t.Fatalf("first frame = %q, err = %v", frame.Type, err)
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(sink.groups) != 1 || sink.groups[0] != "workspace" {
		t.Fatalf("HTTP groups = %v", sink.groups)
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	diagnostics.FlushTraffic(nil)
	decoder := json.NewDecoder(&logs)
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == "http_traffic_stats" {
			for key := range event {
				if strings.HasSuffix(key, "_requests") {
					t.Fatalf("workspace counted as ordinary HTTP: %v", event)
				}
			}
			return
		}
	}
	t.Fatal("missing HTTP traffic report")
}

func TestWorkspaceCloseRetainsProtocolCodeAndRedactsPeerReason(t *testing.T) {
	for _, tc := range []struct {
		code    websocket.StatusCode
		outcome string
	}{{websocket.StatusNormalClosure, "expected"}, {websocket.StatusGoingAway, "expected"}, {websocket.StatusInternalError, "unexpected"}} {
		var logs bytes.Buffer
		req := httptest.NewRequest("GET", "/v1/workspace/stream", nil)
		req = req.WithContext(context.WithValue(req.Context(), loggerContextKey{}, slog.New(slog.NewJSONHandler(&logs, nil))))
		logWorkspaceClosed(req, "stream", time.Now(), workspaceEnd{origin: "read", err: websocket.CloseError{Code: tc.code, Reason: "PRIVATE_CANARY token=secret"}})
		raw := logs.String()
		if !strings.Contains(raw, `"outcome":"`+tc.outcome+`"`) || !strings.Contains(raw, `"close_code":`) {
			t.Fatal(raw)
		}
		if strings.Contains(raw, "PRIVATE_CANARY") {
			t.Fatal("peer reason leaked")
		}
	}
}

func TestWorkspaceTransportEOFRequiresCloseHandshake(t *testing.T) {
	for _, origin := range []string{"read", "write", "source"} {
		var logs bytes.Buffer
		req := httptest.NewRequest("GET", "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), loggerContextKey{}, slog.New(slog.NewJSONHandler(&logs, nil))))
		logWorkspaceClosed(req, "stream", time.Now(), workspaceEnd{origin: origin, err: io.EOF})
		want := "unexpected"
		if origin == "source" {
			want = "expected"
		}
		if !strings.Contains(logs.String(), `"outcome":"`+want+`"`) {
			t.Fatal(logs.String())
		}
	}
}

// The upgrade flushes 101 before Hijack stops net/http's background read.
// A client that drops the socket in that window cancels the request context;
// after Hijack it does not. Both are the same abrupt close.
func TestWorkspaceAbruptSocketCloseIsUnexpected(t *testing.T) {
	for _, closeBeforeHijack := range []bool{true, false} {
		t.Run(map[bool]string{true: "closed_before_hijack", false: "closed_after_hijack"}[closeBeforeHijack], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			upgrade := &orderedUpgrade{deadline: ctx, closeFirst: closeBeforeHijack, hijacked: make(chan struct{})}
			result := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				result <- readUntilAbruptClose(upgrade.wrap(w, r), r)
			}))
			defer server.Close()
			connection, _, err := websocket.Dial(ctx, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !closeBeforeHijack {
				<-upgrade.hijacked
			}
			connection.CloseNow()
			select {
			case raw := <-result:
				if !strings.Contains(raw, `"outcome":"unexpected"`) || !strings.Contains(raw, `"close_reason":"transport_failure"`) {
					t.Fatal(raw)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

// readUntilAbruptClose reads like the workspace stream and logs its end.
func readUntilAbruptClose(w http.ResponseWriter, r *http.Request) string {
	connection, err := websocket.Accept(w, r, nil)
	if err != nil {
		return "accept failed: " + err.Error()
	}
	defer connection.CloseNow()
	ctx, cancel := workspaceStreamContext(r)
	defer cancel()
	_, _, err = connection.Read(ctx)
	var logs bytes.Buffer
	r = r.WithContext(context.WithValue(r.Context(), loggerContextKey{}, slog.New(slog.NewJSONHandler(&logs, nil))))
	logWorkspaceClosed(r, "stream", time.Now(), workspaceEnd{origin: "read", err: err})
	return logs.String()
}

// orderedUpgrade fixes the order of the client's close and the server's
// Hijack, which the network otherwise decides.
type orderedUpgrade struct {
	deadline   context.Context
	closeFirst bool
	hijacked   chan struct{}
}

func (u *orderedUpgrade) wrap(w http.ResponseWriter, r *http.Request) http.ResponseWriter {
	return orderedHijacker{ResponseWriter: w, upgrade: u, request: r}
}

type orderedHijacker struct {
	http.ResponseWriter
	upgrade *orderedUpgrade
	request *http.Request
}

func (h orderedHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h.upgrade.closeFirst {
		// Deliver 101 so the client can close, then wait until net/http saw it.
		h.ResponseWriter.(http.Flusher).Flush()
		select {
		case <-h.request.Context().Done():
		case <-h.upgrade.deadline.Done():
			return nil, nil, h.upgrade.deadline.Err()
		}
	}
	defer close(h.upgrade.hijacked)
	return h.ResponseWriter.(http.Hijacker).Hijack()
}
