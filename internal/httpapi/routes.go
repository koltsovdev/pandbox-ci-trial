package httpapi

import "net/http"

// routes is the surface every API registers its handlers on. *http.ServeMux
// satisfies it.
type routes interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	Handle(pattern string, handler http.Handler)
}

// routeRegistry registers on a ServeMux and remembers every pattern.
type routeRegistry struct {
	mux      *http.ServeMux
	patterns []string
}

func (r *routeRegistry) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	r.patterns = append(r.patterns, pattern)
	if compressibleJSONRoute(pattern) {
		r.mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
			handler(&jsonResponse{ResponseWriter: w, request: req}, req)
		})
		return
	}
	r.mux.HandleFunc(pattern, handler)
}

func (r *routeRegistry) Handle(pattern string, handler http.Handler) {
	r.patterns = append(r.patterns, pattern)
	r.mux.Handle(pattern, handler)
}

// Only opt in complete JSON reads. New endpoints, credentials, file transfers,
// and the mobile feed with its per-chunk deadlines stay out by default.
func compressibleJSONRoute(pattern string) bool {
	switch pattern {
	case "GET /v1/questions", "GET /v1/conversations/{id}/merge-requests/{number}/pipeline",
		"GET /v1/conversations/{id}", "GET /v1/conversations/{id}/history",
		"GET /v1/conversations/{id}/messages/{message_id}", "GET /v1/conversations/recent-configurations",
		"GET /v1/sessions", "GET /v1/sessions/{id}", "GET /v1/sessions/{id}/close-check",
		"GET /v1/sessions/{id}/conversations", "GET /v1/sessions/{id}/metrics/pids",
		"GET /v1/sessions/{id}/executions",
		"GET /v1/environment-profiles", "GET /v1/environment-profiles/{id}",
		"GET /v1/agents", "GET /v1/tools", "GET /v1/tools/search", "GET /v1/tools/{name}/versions",
		"GET /v1/components/search", "GET /v1/components/{kind}/{id}/versions",
		"GET /v1/repositories", "GET /v1/repositories/recent", "GET /v1/repositories/{id}",
		"GET /v1/resources/current", "GET /v1/resources/history", "GET /v1/settings/statistics":
		return true
	}
	return false
}

// Only writeJSON negotiates compression. Ordinary writes and flushes go
// straight to the underlying response, including its traffic counter.
type jsonResponse struct {
	http.ResponseWriter
	request *http.Request
}

func (w *jsonResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *jsonResponse) Flush() {
	w.request = nil
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
