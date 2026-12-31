package httpapi

import (
	"net/http"
	"strings"
	"time"
)

type trafficResponse struct {
	http.ResponseWriter
	bytes   int64
	status  int
	first   time.Time
	measure bool
}

func (w *trafficResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *trafficResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.begin(status)
	w.ResponseWriter.WriteHeader(status)
}
func (w *trafficResponse) Write(data []byte) (int, error) {
	w.begin(http.StatusOK)
	n, err := w.ResponseWriter.Write(data)
	w.bytes += int64(n)
	return n, err
}

func trafficCategory(r *http.Request) string {
	if value := connectionEndpoint(r.URL.Path, r.Method); value != "" {
		return value
	}
	path := r.URL.Path
	if strings.HasPrefix(path, "/v1/sessions") {
		return "sessions"
	}
	if strings.Contains(path, "/environment-profiles") || strings.Contains(path, "/preparation") {
		return "profiles"
	}
	if strings.Contains(path, "/diagnostics") {
		return "diagnostics"
	}
	if strings.Contains(path, "/auth") {
		return "auth"
	}
	return "other"
}

func (w *trafficResponse) begin(status int) {
	if w.status == 0 {
		w.status = status
		if w.measure {
			w.first = time.Now()
		}
	}
}

func (w *trafficResponse) Flush() {
	w.begin(http.StatusOK)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Match only fixed route segments. Never include the path itself in a label.
// Keep the API groups in sync with browserPerformance.ts.
func performanceGroup(path string) string {
	switch path {
	case "/health", "/ready":
		return "probes"
	case "/v1/workspace/stream":
		return "workspace"
	case "/v1/settings/sandbox-limits":
		return "limits"
	case "/v1/settings/updates":
		return "updates"
	}
	if strings.HasPrefix(path, "/api/v1/") {
		path = strings.TrimPrefix(path, "/api")
	}
	if !strings.HasPrefix(path, "/v1/") {
		if strings.HasPrefix(path, "/assets/") || strings.Contains(path, ".") {
			return "assets"
		}
		return "page"
	}
	group, rest, _ := strings.Cut(strings.TrimPrefix(path, "/v1/"), "/")
	_, action, _ := strings.Cut(rest, "/")
	section, _, _ := strings.Cut(action, "/")
	switch group {
	case "conversations":
		if action == "events" {
			return "events"
		}
		switch section {
		case "history":
			return "history"
		case "questions", "merge-requests":
			return "questions"
		}
		return "conversations"
	case "sessions":
		if action == "resources/events" {
			return "events"
		}
		if section == "conversations" {
			return "conversations"
		}
		return "sessions"
	case "terminals":
		if action == "attach" {
			return "attach"
		}
		return "terminals"
	case "executions":
		if action == "stream" {
			return "execution"
		}
	case "environment-profiles":
		return "profiles"
	case "auth", "repositories", "integrations", "tools", "questions", "settings", "voice", "diagnostics":
		return group
	}
	return "other"
}
