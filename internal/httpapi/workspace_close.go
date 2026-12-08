package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

type workspaceEnd struct {
	err    error
	origin string
}

func logWorkspaceClosed(r *http.Request, streamID string, started time.Time, end workspaceEnd) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return
	}
	code := websocket.CloseStatus(end.err)
	outcome, reason := "unexpected", "transport_failure"
	switch {
	case code == websocket.StatusNormalClosure || code == websocket.StatusGoingAway:
		outcome, reason = "expected", "peer_closed"
	case errors.Is(end.err, context.Canceled):
		outcome, reason = "expected", "caller_canceled"
	case end.origin == "source" && errors.Is(end.err, io.EOF):
		outcome, reason = "expected", "end_of_stream"
	case end.origin == "authorization":
		outcome, reason = "expected", "authorization_expired"
	case end.origin == "server" && r.Context().Err() != nil:
		outcome, reason = "expected", "request_canceled"
	}
	attrs := []slog.Attr{slog.String("event", "workspace_stream_detached"), slog.String("stream_id", streamID), slog.String("close_origin", end.origin), slog.String("close_reason", reason), slog.String("outcome", outcome), slog.Int64("duration_ms", time.Since(started).Milliseconds())}
	if code != -1 {
		attrs = append(attrs, slog.Int("close_code", int(code)))
	}
	attrs = append(attrs, diagnostics.ErrorAttrs(end.err)...)
	logger.LogAttrs(r.Context(), slog.LevelInfo, "Workspace stream detached", attrs...)
}
