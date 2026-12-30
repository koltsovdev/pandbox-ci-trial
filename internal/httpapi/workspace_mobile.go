package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/auth"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
)

// A device's workspace stream is rechecked every mobileRevalidateEvery
// within mobileRevalidateTimeout, apart from reads and writes, and no write
// outlives mobileWriteBudget: data stops within mobileRevocationBound after
// a device is revoked.
const (
	mobileWorkspaceSubscribeTimeout = 5 * time.Second

	// statusReplaced closes a stream that a newer stream of the same device
	// replaced. The app does not reconnect on it.
	statusReplaced websocket.StatusCode = 4001
)

// Why a device's workspace stream ended; each decides its close code.
var (
	errMobileAccessEnded      = errors.New("mobile device no longer authenticates")
	errMobileAccessExpired    = errors.New("mobile device token expired")
	errMobileAccessUnverified = errors.New("mobile device could not be rechecked")
	errMobileReplaced         = errors.New("replaced by a newer stream of the device")
	errMobileProtocol         = errors.New("mobile workspace protocol violation")
	errMobileDelivery         = errors.New("mobile workspace delivery ended")
	errMobileInvariant        = errors.New("mobile workspace frame invariant")
	errMobileTransport        = errors.New("mobile workspace transport ended")
)

// mobileStream serves the workspace stream of a verified device. Its
// context carries the token's expiry from the upgrade on, before the
// subscribe frame is read, so the expiry bounds reads, the subscription
// and every write. Frames come only from the mobile publication.
func (api workspaceAPI) mobileStream(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	if !containsProtocol(r.Header.Get("Sec-WebSocket-Protocol"), workspaceDomain.MobileSubprotocol) {
		w.Header().Set("Sec-WebSocket-Protocol", workspaceDomain.MobileSubprotocol)
		writeAPIError(w, http.StatusUpgradeRequired, "workspace_client_upgrade_required", "Workspace client must use "+workspaceDomain.MobileSubprotocol)
		return
	}
	// The library's own origin check stays: a device sends no Origin.
	connection, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{workspaceDomain.MobileSubprotocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	defer connection.CloseNow()
	connection.SetReadLimit(8 << 10)
	streamCtx, end := context.WithCancelCause(context.WithoutCancel(r.Context()))
	defer end(nil)
	ctx, cancelExpiry := context.WithDeadlineCause(streamCtx, principal.Device.ExpiresAt, errMobileAccessExpired)
	defer cancelExpiry()
	go api.revalidateMobileWorkspace(ctx, end, principal)

	ownerID, streamID := principal.Owner.ID, w.Header().Get("X-Request-ID")
	started := time.Now()
	// Without a subscribe within 5 seconds the stream closes without a
	// code: the read whose context expired has already closed the
	// transport. This is the contract, not a gap.
	readCtx, readCancel := context.WithTimeout(ctx, mobileWorkspaceSubscribeTimeout)
	kind, payload, err := connection.Read(readCtx)
	readCancel()
	if err != nil {
		closeMobileWorkspace(connection, ctx, errMobileTransport)
		return
	}
	if mobileControl(kind, payload) != "subscribe" {
		closeMobileWorkspace(connection, ctx, errMobileProtocol)
		return
	}
	subscription, err := api.manager.SubscribeMobile(ctx, ownerID, principal.Device.ID)
	if err != nil {
		closeMobileWorkspace(connection, ctx, errMobileDelivery)
		return
	}
	logWorkspaceBoundary(r, ownerID, streamID, "mobile_subscribed", nil)
	finish := workspaceEnd{origin: "server"}
	defer func() { logWorkspaceClosed(r, streamID, started, finish) }()

	go func() {
		for {
			frame, nextErr := subscription.NextFrame(ctx)
			if nextErr != nil {
				select {
				case <-subscription.Evicted():
					end(errMobileReplaced)
				default:
					if errors.Is(nextErr, workspaceDomain.ErrAudience) {
						end(errMobileInvariant)
					}
					end(errMobileDelivery)
				}
				return
			}
			// Nothing is written once the stream ended or a newer stream of
			// the device was accepted; a write already begun is bounded by
			// its context.
			select {
			case <-subscription.Evicted():
				end(errMobileReplaced)
				return
			default:
			}
			if ctx.Err() != nil {
				return
			}
			writeCtx, writeCancel := context.WithTimeout(ctx, mobileWriteBudget)
			writeErr := connection.Write(writeCtx, websocket.MessageText, frame.Payload)
			writeCancel()
			if writeErr != nil {
				end(errMobileTransport)
				return
			}
			subscription.ObserveFrameWrite(frame, len(frame.Payload))
		}
	}()
	// A read whose context ends closes the transport at once, so the reader
	// has its own context, ended only after the close code was attempted.
	readerCtx, stopReader := context.WithCancel(context.WithoutCancel(ctx))
	defer stopReader()
	go func() {
		for {
			kind, value, readErr := connection.Read(readerCtx)
			if readErr != nil {
				end(errMobileTransport)
				return
			}
			// resync and statistics are not offered to a device: they end
			// the stream without any other effect.
			if mobileControl(kind, value) != "heartbeat" {
				end(errMobileProtocol)
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
	case <-subscription.Evicted():
		end(errMobileReplaced)
	}
	cause := context.Cause(ctx)
	finish = workspaceEnd{err: cause, origin: mobileEndOrigin(cause)}
	logWorkspaceBoundary(r, ownerID, streamID, "disconnect", cause)
	// The slot is free before the close handshake waits for the device.
	subscription.Close()
	closeMobileWorkspace(connection, ctx, cause)
}

// mobileControl is the type of a frame from the device, or "" when the
// frame is not a text message holding a JSON object with a type.
func mobileControl(kind websocket.MessageType, payload []byte) string {
	var control workspaceDomain.Subscribe
	if kind != websocket.MessageText || json.Unmarshal(payload, &control) != nil {
		return ""
	}
	return control.Type
}

// closeMobileWorkspace closes the stream with the code of its cause; a
// cause recorded on the context wins over the caller's. The code is best
// effort: a stuck write may already have closed the transport.
func closeMobileWorkspace(connection *websocket.Conn, ctx context.Context, fallback error) {
	cause := fallback
	if ctx.Err() != nil {
		cause = context.Cause(ctx)
	}
	switch cause {
	case errMobileAccessEnded, errMobileAccessExpired:
		_ = connection.Close(websocket.StatusPolicyViolation, "workspace access ended")
	case errMobileAccessUnverified, errMobileDelivery:
		_ = connection.Close(websocket.StatusTryAgainLater, "workspace temporarily unavailable")
	case errMobileReplaced:
		_ = connection.Close(statusReplaced, "workspace stream replaced")
	case errMobileProtocol:
		_ = connection.Close(websocket.StatusProtocolError, "workspace protocol violation")
	case errMobileInvariant:
		_ = connection.Close(websocket.StatusInternalError, "workspace stream failed")
	default:
		// A timed out subscribe or a lost transport is no part of the
		// contract: the transport is just closed.
		_ = connection.CloseNow()
	}
}

func mobileEndOrigin(cause error) string {
	switch cause {
	case errMobileAccessEnded, errMobileAccessExpired:
		return "authorization"
	case errMobileProtocol:
		return "protocol"
	case errMobileTransport:
		return "read"
	default:
		return "source"
	}
}

// revalidateMobileWorkspace rechecks the device every period within its
// own budget. A definite refusal ends access; a check that cannot be made
// ends the stream as temporary. Last use is not recorded.
func (api workspaceAPI) revalidateMobileWorkspace(ctx context.Context, end context.CancelCauseFunc, principal auth.Principal) {
	ticker := time.NewTicker(mobileRevalidateEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		check, cancel := context.WithTimeout(ctx, mobileRevalidateTimeout)
		err := api.sessions.auth.service.RevalidateMobile(check, principal)
		cancel()
		var rejected *auth.MobileAuthError
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return
		case errors.As(err, &rejected):
			end(errMobileAccessEnded)
			return
		default:
			end(errMobileAccessUnverified)
			return
		}
	}
}
