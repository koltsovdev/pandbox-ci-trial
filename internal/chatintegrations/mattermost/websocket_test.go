package mattermost

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestSocketHeartbeatKeepsIdleLinkConnected(t *testing.T) {
	const pingInterval = socketPingInterval / 100
	const idleTimeout = 2 * pingInterval
	const readTimeout = socketReadTimeout / 100
	for _, test := range []struct {
		name     string
		interval time.Duration
		alive    bool
	}{
		{"without pings", 2 * readTimeout, false},
		{"with pings", pingInterval, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var upgrader websocket.Upgrader
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				firstRead := time.Now()
				if err := conn.SetReadDeadline(firstRead.Add(idleTimeout)); err != nil {
					t.Error(err)
					return
				}
				pings := 0
				conn.SetPingHandler(func(payload string) error {
					pings++
					if err := conn.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
						return err
					}
					if pings == 2 {
						return conn.WriteMessage(websocket.TextMessage, []byte("still connected"))
					}
					return conn.WriteControl(websocket.PongMessage, []byte(payload), time.Now().Add(idleTimeout))
				})
				_, _, _ = conn.ReadMessage()
			}))
			defer server.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn, err := newClient(server.URL, "test-token").connect(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var event string
			err = readSocket(ctx, conn, test.interval, readTimeout, slog.Default(), func(raw []byte) {
				event = string(raw)
				cancel()
			})
			if test.alive {
				if event != "still connected" {
					t.Fatalf("idle client did not survive to its second ping: event=%q, reason=%s", event, socketDisconnectReason(err))
				}
			} else if event != "" || socketDisconnectReason(err) != "connection_lost" {
				t.Fatalf("idle control did not disconnect: event=%q, reason=%s", event, socketDisconnectReason(err))
			}
		})
	}
}

func TestSocketMissingPongWaitsForLegacyReadDeadline(t *testing.T) {
	const pingInterval = socketPingInterval / 100
	const readTimeout = socketReadTimeout / 100
	pings := make(chan struct{}, 5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.SetPingHandler(func(string) error {
			pings <- struct{}{}
			return nil
		})
		_, _, _ = conn.ReadMessage()
	}))
	defer server.Close()
	conn, err := newClient(server.URL, "test-token").connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err = readSocket(t.Context(), conn, pingInterval, readTimeout, slog.Default(), func([]byte) {
		t.Error("received an application message")
	})
	if got := socketDisconnectReason(err); got != "read_timeout" || len(pings) < 2 || time.Since(started) < readTimeout {
		t.Fatalf("missing pongs ended the reader early: reason=%s pings=%d elapsed=%s", got, len(pings), time.Since(started))
	}
}

func TestSocketActivityReportsOnlyTheCurrentBotsLastUse(t *testing.T) {
	svc := New(Dependencies{})
	config := credentials.MattermostConfig{
		BotID: "fixture-bot", BotToken: "fixture-token", ServerURL: "https://chat.example.test",
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &worker{service: svc, ctx: ctx, owner: "owner", config: config}
	svc.worker = w

	w.handleSocketMessage([]byte(`{"status":"OK"}`))
	if stamp := svc.public("owner", config).TokenLastUsedAt; stamp != nil {
		t.Fatal("an unrecognized response recorded use")
	}
	before := time.Now().Truncate(time.Millisecond)
	w.handleSocketMessage([]byte(`{"event":"status_change"}`))
	if stamp := svc.public("owner", config).TokenLastUsedAt; stamp == nil || stamp.Before(before) || stamp.After(time.Now()) {
		t.Fatalf("authenticated socket event did not record use: %v", stamp)
	}
	if stamp := svc.public("other", config).TokenLastUsedAt; stamp != nil {
		t.Fatal("the observation escaped its owner scope")
	}
	rotated := config
	rotated.BotToken = "new-fixture-token"
	if stamp := svc.public("owner", rotated).TokenLastUsedAt; stamp != nil {
		t.Fatal("a replacement token inherited an old observation")
	}
	cancel()
	if stamp := svc.public("owner", config).TokenLastUsedAt; stamp != nil {
		t.Fatal("a stopped worker supplied an observation")
	}
}
