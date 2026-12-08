package mattermost

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	socketPingInterval = 30 * time.Second
	socketReadTimeout  = 90 * time.Second
	socketWriteTimeout = 5 * time.Second
)

var errSocketHandshake = errors.New("could not connect to the Mattermost WebSocket")

func (c client) connect(ctx context.Context) (*websocket.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, restRequestTimeout)
	defer cancel()
	url := "ws" + strings.TrimPrefix(c.base, "http") + "/api/v4/websocket"
	headers := http.Header{"Authorization": {"Bearer " + c.token}}
	dialer := *websocket.DefaultDialer
	// The upgrade response can stall after TCP connects. Close that socket
	// when the worker is replaced or the handshake budget expires.
	var stopHandshakeClose func() bool
	dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		raw, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err == nil {
			stopHandshakeClose = context.AfterFunc(dialCtx, func() { _ = raw.Close() })
		}
		return raw, err
	}
	conn, response, err := dialer.DialContext(dialCtx, url, headers)
	if stopHandshakeClose != nil {
		stopHandshakeClose()
	}
	if err != nil {
		if response != nil {
			response.Body.Close()
			return nil, statusError(response.StatusCode)
		}
		return nil, errSocketHandshake
	}
	conn.SetReadLimit(4 << 20)
	return conn, nil
}

func (w *worker) runSocket() (time.Duration, error) {
	conn, err := w.client.connect(w.ctx)
	if err != nil {
		return 0, err
	}
	connected := time.Now()
	err = readSocket(w.ctx, conn, socketPingInterval, socketReadTimeout, w.service.deps.Logger, w.handleSocketMessage)
	return time.Since(connected), err
}

func readSocket(ctx context.Context, conn *websocket.Conn, pingInterval, readTimeout time.Duration, logger *slog.Logger, received func([]byte)) error {
	defer conn.Close()
	stopCancelClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancelClose()
	conn.SetPingHandler(func(payload string) error {
		if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			return err
		}
		return conn.WriteControl(websocket.PongMessage, []byte(payload), time.Now().Add(socketWriteTimeout))
	})

	stopPings := make(chan struct{})
	defer close(stopPings)
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopPings:
				return
			case <-ticker.C:
				// Like Legacy, the write is fire-and-forget. Missing pongs do
				// not affect the reader, and a failed write stops only pings.
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(socketWriteTimeout)); err != nil {
					if ctx.Err() == nil {
						logger.Warn("Mattermost WebSocket ping write failed")
					}
					return
				}
			}
		}
	}()

	for ctx.Err() == nil {
		if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			return err
		}
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		received(raw)
	}
	return ctx.Err()
}

func socketDisconnectReason(err error) string {
	var status statusError
	var netErr net.Error
	switch {
	case errors.As(err, &status):
		return "handshake_http"
	case errors.Is(err, errSocketHandshake):
		return "handshake_transport"
	case websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway):
		return "peer_closed"
	case websocket.IsCloseError(err, websocket.CloseAbnormalClosure):
		return "connection_lost"
	case errors.Is(err, websocket.ErrReadLimit):
		return "read_limit"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "read_timeout"
	default:
		return "read_error"
	}
}

func (w *worker) handleSocketMessage(raw []byte) {
	var event socketEvent
	if json.Unmarshal(raw, &event) != nil || event.Event == "" {
		return
	}
	w.lastUsed.Store(time.Now().UnixMilli())
	switch event.Event {
	case "hello":
		// A reconnect can hide new posts or changed membership.
		w.launch(w.discover)
	case "user_added":
		userID := event.value("user_id")
		if userID == w.config.BotID || w.authorized(userID) {
			w.launch(func() { w.resumeLinkedRoom(event.Broadcast.ChannelID) })
		}
	case "posted":
		var p post
		if json.Unmarshal([]byte(event.value("post")), &p) == nil {
			p.channelType = event.value("channel_type")
			w.enqueuePost(p)
		}
	}
}
