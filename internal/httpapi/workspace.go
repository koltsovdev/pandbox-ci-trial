package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/auth"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
)

type workspaceAPI struct {
	manager    *workspaceDomain.Manager
	sessions   sessionAPI
	statistics *statisticsFeed
}

func (api workspaceAPI) register(mux routes) {
	mux.HandleFunc("GET /v1/workspace/stream", api.stream)
}

func (api workspaceAPI) stream(w http.ResponseWriter, r *http.Request) {
	switch principal, call := mobileCaller(r); call {
	case mobileCallVerified:
		api.mobileStream(w, r, principal)
		return
	case mobileCallInconsistent:
		refuseInconsistentMobile(w, r)
		return
	}
	// Only a service token is exempt from the browser's origin check: the
	// same classification authorize uses, under which a cookie never counts.
	credential := workspaceCredentialOf(r)
	if credential != workspaceServiceCredential && !api.sessions.auth.validOrigin(r) {
		writeAPIError(w, http.StatusForbidden, "origin_forbidden", "WebSocket origin is not trusted")
		return
	}
	if !containsProtocol(r.Header.Get("Sec-WebSocket-Protocol"), workspaceDomain.Subprotocol) {
		w.Header().Set("Sec-WebSocket-Protocol", workspaceDomain.Subprotocol)
		writeAPIError(w, http.StatusUpgradeRequired, "workspace_client_upgrade_required", "Workspace client must use pandbox.workspace.v1")
		return
	}
	ownerID, revalidate, deadline, err := api.authorize(r)
	if err != nil {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Valid workspace credentials are required")
		return
	}
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{workspaceDomain.Subprotocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer connection.CloseNow()
	connection.SetReadLimit(8 << 10)
	ctx, cancel := workspaceStreamContext(r)
	defer cancel()
	readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
	_, payload, err := connection.Read(readCtx)
	readCancel()
	var request workspaceDomain.Subscribe
	if err != nil || json.Unmarshal(payload, &request) != nil || request.Type != "subscribe" {
		_ = connection.Close(websocket.StatusPolicyViolation, "workspace subscription required")
		return
	}
	// Older clients may send cursor. Subscribe always starts with a snapshot.
	subscription, err := api.manager.Subscribe(ctx, ownerID)
	if errors.Is(err, workspaceDomain.ErrCapacity) {
		_ = connection.Close(websocket.StatusTryAgainLater, "workspace capacity exhausted")
		return
	}
	if err != nil {
		_ = connection.Close(websocket.StatusInternalError, "workspace snapshot unavailable")
		return
	}
	defer subscription.Close()
	var statistics *workspaceStatistics
	if api.statistics != nil && !deadline.IsZero() && credential == workspaceBrowserCredential {
		statistics = newWorkspaceStatistics(ctx, api.statistics, subscription, ownerID)
		defer statistics.replaceRequest(statisticsRequest{}, true)
	}
	var statisticsAdvertised atomic.Bool
	streamID := w.Header().Get("X-Request-ID")
	logWorkspaceBoundary(r, ownerID, streamID, "subscribed", nil)
	started := time.Now()
	end := workspaceEnd{origin: "server"}
	defer func() { logWorkspaceClosed(r, streamID, started, end) }()
	errCh := make(chan workspaceEnd, 2)
	go func() {
		for {
			frame, nextErr := subscription.NextFrame(ctx)
			if nextErr != nil {
				errCh <- workspaceEnd{err: nextErr, origin: "source"}
				return
			}
			message := frame.Payload
			if statistics != nil && frame.Type == "heartbeat" {
				message = frame.WithStatisticsCapability().Payload
				statisticsAdvertised.Store(true)
			}
			if frame.Type == "statistics.snapshot" || frame.Type == "statistics.error" {
				if authErr := revalidate(ctx); authErr != nil {
					errCh <- workspaceEnd{err: authErr, origin: "authorization"}
					return
				}
			}
			if frame.Kind == "integrations" || frame.Type == "snapshot.begin" || frame.Type == "snapshot.end" {
				message = observeWorkspaceFrame(r, message, streamID, ownerID)
			}
			if writeErr := connection.Write(ctx, websocket.MessageText, message); writeErr != nil {
				logWorkspaceBoundary(r, ownerID, streamID, "write_failed", writeErr)
				errCh <- workspaceEnd{err: writeErr, origin: "write"}
				return
			}
			subscription.ObserveFrameWrite(frame, len(message))
			if statistics != nil && frame.StatisticsStorageVersion != 0 {
				statistics.writtenStorage.Store(frame.StatisticsStorageVersion)
			}
		}
	}()
	go func() {
		for {
			_, value, readErr := connection.Read(ctx)
			if readErr != nil {
				errCh <- workspaceEnd{err: readErr, origin: "read"}
				return
			}
			var control workspaceDomain.Subscribe
			if json.Unmarshal(value, &control) != nil {
				errCh <- workspaceEnd{err: errors.New("unsupported workspace control frame"), origin: "protocol"}
				return
			}
			switch control.Type {
			case "heartbeat":
			case "resync":
				logWorkspaceBoundary(r, ownerID, streamID, "client_resync", nil)
				api.manager.Invalidate(ownerID)
			case "statistics.subscribe", "statistics.unsubscribe":
				if statistics != nil && statisticsAdvertised.Load() {
					var settings statisticsControl
					if json.Unmarshal(value, &settings) == nil {
						statistics.control(settings)
					}
				}
			default:
				errCh <- workspaceEnd{err: errors.New("unsupported workspace control frame"), origin: "protocol"}
				return
			}
		}
	}()
	authentication := time.NewTicker(2 * time.Second)
	defer authentication.Stop()
	var expiry <-chan time.Time
	var expiryTimer *time.Timer
	if !deadline.IsZero() {
		expiryTimer = time.NewTimer(max(time.Until(deadline), 0))
		expiry = expiryTimer.C
		defer expiryTimer.Stop()
	}
	for {
		select {
		case streamEnd := <-errCh:
			end = streamEnd
			logWorkspaceBoundary(r, ownerID, streamID, "disconnect", end.err)
			if end.origin == "authorization" {
				_ = connection.Close(websocket.StatusPolicyViolation, "workspace access expired")
			} else {
				_ = connection.Close(websocket.StatusNormalClosure, "workspace detached")
			}
			return
		case <-authentication.C:
			if revalidate(ctx) != nil {
				end.origin = "authorization"
				logWorkspaceBoundary(r, ownerID, streamID, "authorization_expired", nil)
				_ = connection.Close(websocket.StatusPolicyViolation, "workspace access expired")
				return
			}
		case <-expiry:
			end.origin = "authorization"
			logWorkspaceBoundary(r, ownerID, streamID, "session_expired", nil)
			_ = connection.Close(websocket.StatusPolicyViolation, "workspace access expired")
			return
		case <-ctx.Done():
			end.err = ctx.Err()
			return
		}
	}
}

// workspaceStreamContext keeps the request values for an upgraded stream but
// not net/http's connection-close cancellation. The WebSocket upgrade writes
// 101 before Hijack stops the server's background read, so a client that drops
// the socket in that window cancels the request context, and the WebSocket
// read then reports that cancellation instead of the transport error. After
// the upgrade the client is observed only through the WebSocket transport;
// only the handler cancels the stream.
func workspaceStreamContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithCancel(context.WithoutCancel(r.Context()))
}

// workspaceCredential is the kind of credential a browser or service request
// is authorized with. A device is decided earlier, by the mobile gate.
type workspaceCredential int

const (
	workspaceBrowserCredential workspaceCredential = iota
	workspaceServiceCredential
)

// workspaceCredentialOf: a Bearer authorization is a service token, and a
// cookie beside it is refused as ambiguous; anything else is the browser
// session cookie, whatever other Authorization value comes with it.
func workspaceCredentialOf(r *http.Request) workspaceCredential {
	if strings.HasPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ") {
		return workspaceServiceCredential
	}
	return workspaceBrowserCredential
}

func (api workspaceAPI) authorize(r *http.Request) (string, func(context.Context) error, time.Time, error) {
	if workspaceCredentialOf(r) == workspaceServiceCredential {
		authorization := strings.TrimSpace(r.Header.Get("Authorization"))
		if _, cookieErr := r.Cookie(auth.SessionCookieName); cookieErr == nil {
			return "", nil, time.Time{}, errors.New("ambiguous credentials")
		}
		token := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
		if _, err := api.sessions.auth.service.AuthenticateService(r.Context(), token, "sessions:read"); err != nil {
			return "", nil, time.Time{}, err
		}
		return "owner", func(ctx context.Context) error {
			_, err := api.sessions.auth.service.AuthenticateService(ctx, token, "sessions:read")
			return err
		}, time.Time{}, nil
	}
	principal, err := api.sessions.auth.service.AuthenticatePrincipal(r.Context(), r)
	if err != nil {
		return "", nil, time.Time{}, err
	}
	deadline := *principal.SessionExpiry
	return principal.Owner.ID, func(ctx context.Context) error {
		_, err := api.sessions.auth.service.AuthenticatePrincipal(ctx, r.Clone(ctx))
		return err
	}, deadline, nil
}
