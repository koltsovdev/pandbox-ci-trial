package httpapi

import (
	"encoding/json"
	"log/slog"
)

// maximumBrowserTrafficValue bounds one untrusted browser counter.
const maximumBrowserTrafficValue = 1 << 50

// browserTrafficStats is the complete numeric allowlist for one browser minute.
// Frame types and resource kinds mirror workspace_stream_stats; unknown names
// are rejected by the strict decoder rather than becoming log fields.
type browserTrafficStats struct {
	HTTPAuth                 int64 `json:"http_auth,omitempty"`
	HTTPDiagnostics          int64 `json:"http_diagnostics,omitempty"`
	HTTPIntegrations         int64 `json:"http_integrations,omitempty"`
	HTTPProfiles             int64 `json:"http_profiles,omitempty"`
	HTTPSessions             int64 `json:"http_sessions,omitempty"`
	HTTPOther                int64 `json:"http_other,omitempty"`
	FramesReceived           int64 `json:"frames_received,omitempty"`
	BytesReceived            int64 `json:"bytes_received,omitempty"`
	FramesUpsert             int64 `json:"frames_resource_upsert,omitempty"`
	FramesRemove             int64 `json:"frames_resource_remove,omitempty"`
	FramesHealth             int64 `json:"frames_source_health,omitempty"`
	FramesHeartbeat          int64 `json:"frames_heartbeat,omitempty"`
	FramesSnapshot           int64 `json:"frames_snapshot,omitempty"`
	BytesUpsert              int64 `json:"bytes_resource_upsert,omitempty"`
	BytesRemove              int64 `json:"bytes_resource_remove,omitempty"`
	BytesHealth              int64 `json:"bytes_source_health,omitempty"`
	BytesHeartbeat           int64 `json:"bytes_heartbeat,omitempty"`
	BytesSnapshot            int64 `json:"bytes_snapshot,omitempty"`
	FramesSession            int64 `json:"frames_kind_session,omitempty"`
	FramesTerminal           int64 `json:"frames_kind_terminal,omitempty"`
	FramesEnvironmentProfile int64 `json:"frames_kind_environment_profile,omitempty"`
	FramesPreparation        int64 `json:"frames_kind_preparation,omitempty"`
	FramesPIDSample          int64 `json:"frames_kind_pid_sample,omitempty"`
	FramesIntegrations       int64 `json:"frames_kind_integrations,omitempty"`
	BytesSession             int64 `json:"bytes_kind_session,omitempty"`
	BytesTerminal            int64 `json:"bytes_kind_terminal,omitempty"`
	BytesEnvironmentProfile  int64 `json:"bytes_kind_environment_profile,omitempty"`
	BytesPreparation         int64 `json:"bytes_kind_preparation,omitempty"`
	BytesPIDSample           int64 `json:"bytes_kind_pid_sample,omitempty"`
	BytesIntegrations        int64 `json:"bytes_kind_integrations,omitempty"`
	HTTPRequests             int64 `json:"http_requests,omitempty"`
	HTTPBytes                int64 `json:"http_bytes,omitempty"`
	DiagnosticsSent          int64 `json:"diagnostics_sent,omitempty"`
	DiagnosticsDropped       int64 `json:"diagnostics_dropped,omitempty"`
	Reconnects               int64 `json:"reconnects,omitempty"`
	Resyncs                  int64 `json:"resyncs,omitempty"`
	VisibleMS                int64 `json:"visible_ms,omitempty"`
	HiddenMS                 int64 `json:"hidden_ms,omitempty"`
}

// attrs reuses the struct's JSON names so the allowlist has one definition.
func (s browserTrafficStats) attrs() []slog.Attr {
	encoded, _ := json.Marshal(s)
	values := map[string]int64{}
	_ = json.Unmarshal(encoded, &values)
	result := []slog.Attr{}
	for name, value := range values {
		if value > 0 {
			result = append(result, slog.Int64(name, min(value, maximumBrowserTrafficValue)))
		}
	}
	return result
}

func validBrowserObservation(input browserConnectionObservation) bool {
	if safeDiagnosticID(input.BrowserID) == "" {
		return false
	}
	return enum(input.Event, "auth_transition", "workspace_received", "workspace_applied", "workspace_state", "workspace_disconnect", "workspace_resync", "integration_applied", "integration_ignored", "connection_effective", "connection_expired", "connection_check", "action_request", "action_result", "creation_accepted", "action_blocked", "diagnostics_dropped", "browser_traffic_stats") != "unrecognized"
}
