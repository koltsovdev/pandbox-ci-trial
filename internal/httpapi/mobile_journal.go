package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
)

// mobileJournal watches the answer to a device's request and writes one log
// line when the request changed something: which device, which route and which
// object. Names, texts and values are never in it.
type mobileJournal struct {
	http.ResponseWriter
	status  int
	created string
}

// unjournaledCommands are the POST routes open to a device that change nothing:
// dictation and the checks of an agent's connection.
var unjournaledCommands = map[string]bool{
	"POST " + voiceTranscriptPath:            true,
	"POST /api/v1/integrations/codex/check":  true,
	"POST /api/v1/integrations/claude/check": true,
}

// journaledRoute: every other route open to a device is a change unless it only
// reads.
func journaledRoute(pattern string) bool {
	return !strings.HasPrefix(pattern, http.MethodGet+" ") && !unjournaledCommands[pattern]
}

func (w *mobileJournal) WriteHeader(status int) {
	if w.status == 0 && status >= http.StatusOK {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mobileJournal) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(data)
}

func (w *mobileJournal) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// observeJSON notes the id of a created object: its request has none.
func (w *mobileJournal) observeJSON(value any) {
	if outer, ok := w.ResponseWriter.(interface{ observeJSON(any) }); ok {
		outer.observeJSON(value)
	}
	answer, _ := value.(map[string]any)
	for _, name := range []string{"profile", "conversation"} {
		if object, ok := answer[name]; ok {
			var created struct {
				ID string `json:"id"`
			}
			encoded, _ := json.Marshal(object)
			_ = json.Unmarshal(encoded, &created)
			w.created = created.ID
			return
		}
	}
}

func (w *mobileJournal) record(r *http.Request, pattern string, device *auth.MobileDevice) {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok || status < 200 || status > 299 {
		return
	}
	kind, id := journaledObject(pattern, r.URL.Path)
	if id == "" {
		id = w.created
	}
	logger.LogAttrs(r.Context(), slog.LevelInfo, "Change from a mobile device", slog.String("event", "mobile_change"),
		slog.String("device_id", device.ID), slog.String("action", pattern),
		slog.String("resource_type", kind), slog.String("resource_id", diagnostics.ID(id)))
}

// journaledObject names the object of a route: the collection after the
// version, and the path values up to {id}. Later values, such as a file
// name, are not the object's identity.
func journaledObject(pattern, path string) (kind, id string) {
	_, route, _ := strings.Cut(pattern, " ")
	names := strings.Split(strings.TrimPrefix(route, "/api"), "/")
	values := strings.Split(strings.TrimPrefix(path, "/api"), "/")
	if len(names) < 3 || len(names) != len(values) {
		return "", ""
	}
	var found []string
	for i, name := range names {
		if strings.HasPrefix(name, "{") {
			found = append(found, values[i])
		}
		if name == "{id}" {
			return names[2], strings.Join(found, "/")
		}
	}
	return names[2], ""
}
