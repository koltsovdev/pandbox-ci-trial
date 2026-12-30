package httpapi

import (
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/integrations"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type connectionResponse struct {
	http.ResponseWriter
	status int
	attrs  []slog.Attr
}

func (w *connectionResponse) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *connectionResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.ResponseWriter.Write(p)
}
func (w *connectionResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *connectionResponse) observeJSON(value any) {
	data, ok := value.(map[string]any)
	if !ok {
		return
	}
	if status, ok := data["integrations"].(integrations.Status); ok {
		w.attrs = append(w.attrs, integrations.ConnectionLogAttrs(status.Codex)...)
	}
	switch value := data["error"].(type) {
	case map[string]string:
		w.attrs = append(w.attrs, slog.String("error_code", diagnostics.ID(value["code"])), slog.String("reason_code", diagnostics.ConnectionReason(value["reason"])))
	case map[string]any:
		code, _ := value["code"].(string)
		reason, _ := value["reason"].(string)
		w.attrs = append(w.attrs, slog.String("error_code", diagnostics.ID(code)), slog.String("reason_code", diagnostics.ConnectionReason(reason)))
	}
}

// Context is constructed before routing and must never inherit user path text.
func safeHTTPMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return method
	}
	return "unknown"
}
func safeHTTPRoute(path, method string) string {
	if category := connectionEndpoint(path, method); category != "" {
		return category
	}
	switch path {
	case "/ready", "/health", "/v1/instance", "/v1/repositories", "/v1/workspace/stream", "/api/v1/diagnostics/codex-connection", voiceTranscriptPath:
		return path
	}
	return "other_or_unmatched"
}
func connectionEndpoint(path, method string) string {
	switch path {
	case "/api/v1/integrations", "/api/v1/integrations/codex/check":
		return "integration_status"
	case "/v1/sessions":
		if method != "GET" {
			return "sandbox_creation"
		}
	case "/v1/environment-profiles":
		if method != "GET" {
			return "profile_save"
		}
	}
	parts := strings.Split(path, "/")
	if len(parts) >= 4 && parts[1] == "v1" && parts[2] == "environment-profiles" && method != "GET" {
		if safeResourceID(parts[3]) != "" {
			if len(parts) == 4 {
				return "profile_save"
			}
			if len(parts) == 5 && parts[4] == "retry" {
				return "profile_preparation"
			}
		}
		return "other_or_unmatched"
	}
	if len(parts) == 5 && parts[1] == "v1" && parts[2] == "sessions" && parts[4] == "terminals" && method != "GET" {
		if safeResourceID(parts[3]) != "" {
			return "terminal_launch"
		}
		return "other_or_unmatched"
	}
	return ""
}
func observeConnectionHTTP(logger *slog.Logger, w http.ResponseWriter, r *http.Request, next http.Handler, metrics feedopen.Sink) {
	category := connectionEndpoint(r.URL.Path, r.Method)
	if metrics != nil || r.URL.Path != "/v1/workspace/stream" {
		counted := &trafficResponse{ResponseWriter: w, measure: metrics != nil}
		w = counted
		started := time.Now()
		defer func() {
			end := time.Now()
			status := counted.status
			if status == 0 {
				status = http.StatusOK
			}
			group := performanceGroup(r.URL.Path)
			if metrics != nil {
				first := counted.first
				if first.IsZero() {
					first = end
				}
				metrics.RecordHTTP(group, status, first.Sub(started), end.Sub(started), counted.bytes)
			}
			if group == "workspace" {
				return
			}
			category := trafficCategory(r)
			diagnostics.CountTraffic("http_traffic_stats", category+"_requests", 1)
			diagnostics.CountTraffic("http_traffic_stats", category+"_bytes", counted.bytes)
			class := "2xx"
			if status >= 500 {
				class = "5xx"
			} else if status >= 400 {
				class = "4xx"
			}
			diagnostics.CountTraffic("http_traffic_stats", category+"_"+class, 1)
			if group != "events" && group != "execution" && group != "attach" {
				diagnostics.MaximumTraffic("http_traffic_stats", category+"_max_ms", end.Sub(started).Milliseconds())
			}
		}()
	}
	if category == "" {
		next.ServeHTTP(w, r)
		return
	}
	started := time.Now()
	response := &connectionResponse{ResponseWriter: w}
	if strings.HasPrefix(r.URL.Path, "/v1/sessions/") {
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) > 3 {
			response.attrs = append(response.attrs, slog.String("requested_sandbox_id", safeResourceID(parts[3])))
		}
	}
	if strings.HasPrefix(r.URL.Path, "/v1/environment-profiles/") {
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) > 3 {
			response.attrs = append(response.attrs, slog.String("requested_profile_id", safeResourceID(parts[3])))
		}
	}
	defer func() {
		status := response.status
		if status == 0 {
			status = 200
		}
		attrs := append(response.attrs, slog.String("event", "codex_connection_http"), slog.String("endpoint_category", category), slog.Int("http_status", status), slog.String("route_outcome", connectionRouteOutcome(status)), slog.Time("started_at", started), slog.Time("completed_at", time.Now()), slog.Duration("duration_ms", time.Since(started)))
		logger.LogAttrs(r.Context(), slog.LevelInfo, "Connection flow HTTP result", attrs...)
	}()
	next.ServeHTTP(response, r)
}

func connectionRouteOutcome(status int) string {
	if status == 404 || status == 405 {
		return "unmatched_or_rejected"
	}
	if status >= 400 {
		return "rejected"
	}
	return "completed"
}
