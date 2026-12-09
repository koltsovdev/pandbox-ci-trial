package httpapi

import (
	"encoding/json"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	workspaceDomain "github.com/koltsovdev/pandbox/internal/workspace"
	"log/slog"
	"net/http"
)

// Only additive transport metadata is attached. Raw business payloads, sequence,
// cursor and snapshot fields are preserved without decoding their contents.
func observeWorkspaceFrame(r *http.Request, payload []byte, streamID, ownerID string) []byte {
	var frame map[string]json.RawMessage
	if json.Unmarshal(payload, &frame) != nil {
		return payload
	}
	var kind, frameType string
	_ = json.Unmarshal(frame["kind"], &kind)
	_ = json.Unmarshal(frame["type"], &frameType)
	if kind != "integrations" && frameType != "snapshot.begin" && frameType != "snapshot.end" {
		return payload
	}
	var metadata workspaceDomain.Message
	_ = json.Unmarshal(payload, &metadata)
	attrs := []slog.Attr{slog.String("event", "codex_workspace_delivery"), slog.String("owner_id", diagnostics.ID(ownerID)), slog.String("stream_id", streamID), slog.String("frame_type", frameType), slog.Uint64("workspace_sequence", metadata.Sequence), slog.String("outcome", "write_pending")}
	if kind == "integrations" {
		var value workspaceDomain.IntegrationStatus
		if json.Unmarshal(frame["data"], &value) == nil {
			attrs = append(attrs, slog.String("state", diagnostics.ConnectionState(value.Codex.State)), slog.String("reason_code", diagnostics.ConnectionReason(value.Codex.Reason)), slog.Int64("persisted_connection_revision", value.Codex.Revision), slog.Int64("runtime_auth_revision", value.Codex.RuntimeRevision), slog.Int64("credential_revision", value.Codex.CredentialRevision))
		}
	}
	if logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger); ok {
		logger.LogAttrs(r.Context(), slog.LevelInfo, "Workspace frame queued for stream write", attrs...)
	}
	encoded, _ := json.Marshal(streamID)
	frame["diagnostic_stream_id"] = encoded
	output, err := json.Marshal(frame)
	if err != nil {
		return payload
	}
	return output
}
func logWorkspaceBoundary(r *http.Request, ownerID, streamID, stage string, err error) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return
	}
	attrs := []slog.Attr{slog.String("event", "codex_workspace_stream"), slog.String("owner_id", diagnostics.ID(ownerID)), slog.String("stream_id", streamID), slog.String("stage", stage)}
	attrs = append(attrs, diagnostics.ErrorAttrs(err)...)
	logger.LogAttrs(r.Context(), slog.LevelInfo, "Workspace stream boundary", attrs...)
}
