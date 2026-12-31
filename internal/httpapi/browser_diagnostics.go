package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
)

// This is untrusted client telemetry, never an authorization/status input.
type browserConnectionObservation struct {
	AuthTransitionID               int64                `json:"auth_transition_id,omitempty"`
	AuthGeneration                 int64                `json:"auth_generation,omitempty"`
	AuthChallengeID                int64                `json:"auth_challenge_id,omitempty"`
	AuthDecision                   string               `json:"auth_decision,omitempty"`
	RuntimeIncarnation             string               `json:"runtime_incarnation,omitempty"`
	RecoveryReason                 string               `json:"recovery_reason,omitempty"`
	LastReceivedRuntimeRevision    int64                `json:"last_received_runtime_revision,omitempty"`
	LastReceivedConnectionRevision int64                `json:"last_received_connection_revision,omitempty"`
	LastReceivedCredentialRevision int64                `json:"last_received_credential_revision,omitempty"`
	LastReceivedFreshForMS         int64                `json:"last_received_fresh_for_ms,omitempty"`
	LastReceivedAgeMS              int64                `json:"last_received_age_ms,omitempty"`
	LastReceivedGeneration         string               `json:"last_received_generation,omitempty"`
	LastReceivedSource             string               `json:"last_received_source,omitempty"`
	DroppedCount                   int64                `json:"dropped_count,omitempty"`
	PreviousState                  string               `json:"previous_state,omitempty"`
	PreviousReason                 string               `json:"previous_reason_code,omitempty"`
	SourceHealth                   string               `json:"source_health,omitempty"`
	LastObservedAt                 string               `json:"last_observed_at,omitempty"`
	BlockedReason                  string               `json:"blocked_reason,omitempty"`
	Event                          string               `json:"event"`
	BrowserID                      string               `json:"browser_id"`
	StreamID                       string               `json:"stream_id,omitempty"`
	HTTPRequestID                  string               `json:"http_request_id,omitempty"`
	State                          string               `json:"state,omitempty"`
	ServerState                    string               `json:"server_state,omitempty"`
	Reason                         string               `json:"reason_code,omitempty"`
	Generation                     string               `json:"connection_generation,omitempty"`
	RuntimeRevision                int64                `json:"runtime_auth_revision,omitempty"`
	PersistedRevision              int64                `json:"persisted_connection_revision,omitempty"`
	CredentialRevision             int64                `json:"credential_revision,omitempty"`
	Sequence                       int64                `json:"workspace_sequence,omitempty"`
	FreshForMS                     int64                `json:"fresh_for_ms,omitempty"`
	ElapsedMS                      int64                `json:"elapsed_ms,omitempty"`
	CheckedAt                      string               `json:"checked_at,omitempty"`
	LastSuccessAt                  string               `json:"last_success_at,omitempty"`
	FreshUntil                     string               `json:"fresh_until,omitempty"`
	AccessExpiresAt                string               `json:"access_expires_at,omitempty"`
	Outcome                        string               `json:"outcome,omitempty"`
	Endpoint                       string               `json:"endpoint_category,omitempty"`
	HTTPStatus                     int                  `json:"http_status,omitempty"`
	ErrorCode                      string               `json:"error_code,omitempty"`
	WorkspaceState                 string               `json:"workspace_state,omitempty"`
	Visibility                     string               `json:"visibility,omitempty"`
	FrameType                      string               `json:"frame_type,omitempty"`
	Cursor                         string               `json:"cursor,omitempty"`
	ProfileID                      string               `json:"profile_id,omitempty"`
	SandboxID                      string               `json:"sandbox_id,omitempty"`
	OperationID                    string               `json:"operation_id,omitempty"`
	CancellationReason             string               `json:"cancellation_reason,omitempty"`
	AcceptanceSource               string               `json:"acceptance_source,omitempty"`
	ConversationID                 string               `json:"conversation_id,omitempty"`
	HistoryPages                   int64                `json:"history_pages,omitempty"`
	HistoryPosts                   int64                `json:"history_posts,omitempty"`
	HistoryBefore                  int64                `json:"history_before,omitempty"`
	HistoryFloor                   int64                `json:"history_floor,omitempty"`
	HistoryOlder                   bool                 `json:"history_older,omitempty"`
	HistoryFills                   bool                 `json:"history_fills,omitempty"`
	HistoryButton                  bool                 `json:"history_button,omitempty"`
	HistoryReason                  string               `json:"history_reason,omitempty"`
	HistoryFirstContinuation       bool                 `json:"history_first_continuation,omitempty"`
	Traffic                        *browserTrafficStats `json:"traffic,omitempty"`
	// Feed openings come only with browser_traffic_stats and only reach a
	// configured sink; each sample is checked on its own (feedopen.Decode).
	Performance        []json.RawMessage `json:"performance,omitempty"`
	PerformanceDropped json.RawMessage   `json:"performance_dropped,omitempty"`
	FeedOpens          []json.RawMessage `json:"feed_opens,omitempty"`
	FeedOpensCompleted json.RawMessage   `json:"feed_opens_completed,omitempty"`
	FeedOpensDropped   json.RawMessage   `json:"feed_opens_dropped,omitempty"`
}

var diagnosticHex = regexp.MustCompile(`^[a-f0-9-]{16,64}$`)
var diagnosticCursor = regexp.MustCompile(`^[A-Za-z0-9_-]{1,192}$`)
var diagnosticResource = regexp.MustCompile(`^(default|[a-z]+-[a-f0-9]{16,64}|[a-f0-9]{24,64}|[a-f0-9-]{36})$`)
var diagnosticOperation = regexp.MustCompile(`^(initial-)?[a-f0-9-]{16,64}$`)

// browserHistoryReasons is the only Go list of why the feed shows or hides
// "Load earlier messages". OpenAPI and the web client declare the same values.
var browserHistoryReasons = []string{"no_older", "away_from_top", "retry", "stalled", "batch_limit", "auto_load"}

// browserObservationEvents is the only Go allowlist of browser events.
var browserObservationEvents = []string{"history_settled", "auth_transition", "workspace_received", "workspace_applied", "workspace_state", "workspace_disconnect", "workspace_resync", "integration_applied", "integration_ignored", "connection_effective", "connection_expired", "connection_check", "action_request", "action_result", "creation_accepted", "action_blocked", "diagnostics_dropped", "browser_traffic_stats"}

func enum(value string, allowed ...string) string {
	for _, item := range allowed {
		if value == item {
			return value
		}
	}
	return "unrecognized"
}
func safeDiagnosticID(value string) string {
	if diagnosticHex.MatchString(value) {
		return value
	}
	return ""
}
func safeResourceID(value string) string {
	if diagnosticResource.MatchString(value) {
		return value
	}
	return ""
}
func registerBrowserDiagnostics(mux routes, a authAPI) {
	limiter := newAttemptLimiter()
	limiter.limit = 120
	limiter.window = time.Minute
	handler := a.mutation(a.requireOwner(func(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if a.publicOrigin == "" && r.Header.Get("Origin") != scheme+"://"+r.Host {
			writeAPIError(w, http.StatusForbidden, "origin_forbidden", "Diagnostic observations require a same-origin browser")
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			writeAPIError(w, http.StatusForbidden, "origin_forbidden", "Diagnostic observations require a same-origin browser")
			return
		}
		if !limiter.Allow(r, owner.ID, "connection_diagnostics") {
			w.Header().Set("Retry-After", "60")
			writeAPIError(w, http.StatusTooManyRequests, "diagnostics_rate_limited", "Diagnostic observation rate exceeded")
			return
		}
		media, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaErr != nil || media != "application/json" {
			writeAPIError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Diagnostic observations require application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var batch struct {
			Events []browserConnectionObservation `json:"events"`
		}
		if err := decoder.Decode(&batch); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeAPIError(w, http.StatusRequestEntityTooLarge, "diagnostic_too_large", "Diagnostic observation exceeds 16384 bytes")
				return
			}
			writeAPIError(w, http.StatusBadRequest, "invalid_diagnostic", "Diagnostic observation is malformed")
			return
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			writeAPIError(w, http.StatusBadRequest, "invalid_diagnostic", "Diagnostic observation is malformed")
			return
		}
		if len(batch.Events) == 0 || len(batch.Events) > 20 {
			writeAPIError(w, http.StatusBadRequest, "invalid_diagnostic", "Expected 1 to 20 observations")
			return
		}
		for _, input := range batch.Events {
			if !validBrowserObservation(input) {
				writeAPIError(w, http.StatusBadRequest, "invalid_diagnostic", "Invalid observation")
				return
			}
		}
		for _, input := range batch.Events {
			event := input.Event // The whole batch passed validBrowserObservation above.
			eventName := "codex_browser_observation"
			if event == "browser_traffic_stats" {
				eventName = event
			}
			attrs := []slog.Attr{slog.String("runtime_incarnation", safeDiagnosticID(input.RuntimeIncarnation)), slog.String("recovery_reason", enum(input.RecoveryReason, "owner_identity_unconfirmed", "private_home_adoption_failed", "private_home_unavailable", "private_home_identity_mismatch", "predecessor_stop_unconfirmed", "candidate_preparation_failed", "private_credentials_missing")), slog.Int64("last_received_runtime_revision", input.LastReceivedRuntimeRevision), slog.Int64("last_received_connection_revision", input.LastReceivedConnectionRevision), slog.Int64("last_received_credential_revision", input.LastReceivedCredentialRevision), slog.Int64("last_received_fresh_for_ms", input.LastReceivedFreshForMS), slog.Int64("last_received_age_ms", input.LastReceivedAgeMS), slog.String("last_received_generation", safeDiagnosticID(input.LastReceivedGeneration)), slog.String("last_received_source", enum(input.LastReceivedSource, "rest", "workspace")), slog.Int64("dropped_count", input.DroppedCount), slog.String("client_previous_state", diagnostics.ConnectionState(input.PreviousState)), slog.String("client_previous_reason_code", diagnostics.ConnectionReason(input.PreviousReason)), slog.String("source_health", enum(input.SourceHealth, "healthy", "degraded")), slog.String("blocked_reason", enum(input.BlockedReason, "codex_unavailable", "profile_not_ready", "repository_invalid", "profile_missing", "tool_missing", "submitting", "form_invalid", "profile_name_missing", "component_version_missing", "none", "stale_transport", "sequence_gap", "epoch_mismatch", "resync_requested", "confirmation_ignored_workspace")), slog.String("event", eventName), slog.String("client_event", event), slog.String("observation_origin", "untrusted_browser"), slog.String("owner_id", diagnostics.ID(owner.ID)), slog.String("browser_id", safeDiagnosticID(input.BrowserID)), slog.String("stream_id", safeDiagnosticID(input.StreamID)), slog.String("http_request_id", safeDiagnosticID(input.HTTPRequestID)), slog.String("client_state", diagnostics.ConnectionState(input.State)), slog.String("client_server_state", diagnostics.ConnectionState(input.ServerState)), slog.String("client_reason_code", diagnostics.ConnectionReason(input.Reason)), slog.String("connection_generation", safeDiagnosticID(input.Generation)), slog.Int64("runtime_auth_revision", input.RuntimeRevision), slog.Int64("persisted_connection_revision", input.PersistedRevision), slog.Int64("credential_revision", input.CredentialRevision), slog.Int64("workspace_sequence", input.Sequence), slog.Int64("fresh_for_ms", input.FreshForMS), slog.Int64("elapsed_ms", input.ElapsedMS), slog.Int("http_status", input.HTTPStatus), slog.String("profile_id", safeResourceID(input.ProfileID)), slog.String("sandbox_id", safeResourceID(input.SandboxID)), slog.String("endpoint_category", enum(input.Endpoint, "integration_status", "profile_save", "profile_preparation", "sandbox_creation", "codex_launch", "terminal_launch")), slog.String("outcome", enum(input.Outcome, "clicked", "completed", "failed", "sent", "blocked", "disabled", "enabled", "applied", "ignored", "same_confirmation", "new_confirmation", "transport_error", "timeout", "canceled", "accepted", "stopped", "dropped")), slog.String("workspace_state", enum(input.WorkspaceState, "connecting", "live", "backing_off", "resynchronizing", "offline", "auth_required")), slog.String("visibility", enum(input.Visibility, "visible", "hidden")), slog.String("frame_type", enum(input.FrameType, "snapshot.begin", "snapshot.chunk", "snapshot.end", "resource.upsert", "source.health", "resync_required", "heartbeat"))}
			attrs = append(attrs, historySettledDiagnosticAttrs(input)...)
			attrs = append(attrs, authTransitionDiagnosticAttrs(input)...)
			if input.Traffic != nil {
				attrs = append(attrs, input.Traffic.attrs()...)
			}
			if diagnosticCursor.MatchString(input.Cursor) {
				attrs = append(attrs, slog.String("cursor", input.Cursor))
			}
			if diagnosticOperation.MatchString(input.OperationID) {
				attrs = append(attrs, slog.String("operation_id", input.OperationID))
			}
			attrs = append(attrs, slog.String("cancellation_reason", enum(input.CancellationReason, "workspace_accepted", "submission_disposed", "request_timeout", "request_aborted", "abort_unconfirmed")), slog.String("acceptance_source", enum(input.AcceptanceSource, "http", "workspace")))
			for key, value := range map[string]string{"last_observed_at": input.LastObservedAt, "checked_at": input.CheckedAt, "last_success_at": input.LastSuccessAt, "fresh_until": input.FreshUntil, "access_expires_at": input.AccessExpiresAt} {
				if timestamp, err := time.Parse(time.RFC3339Nano, value); err == nil {
					attrs = append(attrs, slog.Time(key, timestamp))
				}
			}
			// Only known backend codes are retained; arbitrary client strings are discarded.
			attrs = append(attrs, slog.String("client_error_code", enum(input.ErrorCode, "codex_connection_required", "codex_connection_unavailable", "profile_revision_conflict", "environment_preparing", "environment_failed", "dependency_unavailable", "unauthorized", "origin_forbidden", "login_in_progress", "profile_not_found", "invalid_profile", "temporarily_unavailable", "not_found")))
			logger, _ := r.Context().Value(loggerContextKey{}).(*slog.Logger)
			if logger != nil {
				logger.LogAttrs(r.Context(), slog.LevelInfo, "Browser connection observation", attrs...)
			}
			if a.feedOpens != nil && event == "browser_traffic_stats" {
				a.feedOpens.Record(feedopen.Batch{Browser: feedopen.DecodeBrowser(input.Performance), BrowserDropped: feedopen.Count(input.PerformanceDropped),
					Completed: feedopen.Count(input.FeedOpensCompleted),
					Dropped:   feedopen.Count(input.FeedOpensDropped), Samples: feedopen.Decode(input.FeedOpens)})
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	var failures diagnostics.Window
	mux.HandleFunc("POST /api/v1/diagnostics/codex-connection", func(w http.ResponseWriter, r *http.Request) {
		response := &connectionResponse{ResponseWriter: w}
		handler(response, r)
		if response.status < 400 {
			return
		}
		emit, suppressed, _ := failures.Allow(strconv.Itoa(response.status), "rejected")
		if !emit {
			return
		}
		logger, _ := r.Context().Value(loggerContextKey{}).(*slog.Logger)
		if logger == nil {
			return
		}
		attrs := append(response.attrs, slog.String("event", "codex_browser_ingestion"), slog.String("outcome", "rejected"), slog.Int("http_status", response.status), slog.Uint64("dropped_count", suppressed+1))
		logger.LogAttrs(r.Context(), slog.LevelWarn, "Browser diagnostic ingestion rejected", attrs...)
	})
}
