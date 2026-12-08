package httpapi

import (
	"net/http"
	"strings"
)

type trafficResponse struct {
	http.ResponseWriter
	bytes  int64
	status int
}

func (w *trafficResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *trafficResponse) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *trafficResponse) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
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

func (w *trafficResponse) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }
