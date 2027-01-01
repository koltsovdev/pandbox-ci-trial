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
// line when the request changed something or may have: which device, which
// route and which object. Names, texts and values are never in it, except a value
// from a short fixed list and a number (journalValue). A 5xx says
// that Pandbox failed, not that nothing was saved, so its line has the outcome
// unconfirmed, also when the failure came before the write. A refusal, 4xx,
// leaves no line, unless the handler noted a change before it.
type mobileJournal struct {
	http.ResponseWriter
	status  int
	created string
	// noted is a change the handler told of itself. saved: it is stored, so
	// any other answer than success says that only a part of the request is.
	noted, saved bool
	// value is what the change set, for a setting that takes its value from a
	// short fixed list or is a number.
	value string
}

// journalValue notes the new value of such a setting. A refused one leaves no
// line, so what is logged is from the list or within the bounds.
func journalValue(w http.ResponseWriter, value any) {
	if journal, ok := w.(*mobileJournal); ok {
		encoded, _ := json.Marshal(value)
		journal.value = string(encoded)
	}
}

// journalChange notes a change before its request is over: of the object id,
// stored or, without saved, with an unknown result. A browser has no journal.
func journalChange(w http.ResponseWriter, id string, saved bool) {
	if journal, ok := w.(*mobileJournal); ok {
		journal.created, journal.noted, journal.saved = id, true, saved
	}
}

// unjournaledCommands are the commands open to a device that change nothing
// the journal is kept for: dictation, the checks of an agent's connection, and
// how far the owner has read, which moves with every answer on the screen.
var unjournaledCommands = map[string]bool{
	"POST " + voiceTranscriptPath:            true,
	"POST /api/v1/integrations/codex/check":  true,
	"POST /api/v1/integrations/claude/check": true,
	conversationReadRoute:                    true,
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
	failed := status > 299
	if !ok || failed && status < http.StatusInternalServerError && !w.noted {
		return
	}
	kind, id := journaledObject(pattern, r.URL.Path)
	if id == "" {
		id = w.created
	}
	attrs := []slog.Attr{slog.String("event", "mobile_change"),
		slog.String("device_id", device.ID), slog.String("action", pattern),
		slog.String("resource_type", kind), slog.String("resource_id", diagnostics.ID(id))}
	if w.value != "" {
		attrs = append(attrs, slog.String("new_value", w.value))
	}
	switch {
	case failed && w.saved:
		attrs = append(attrs, slog.String("outcome", "partial"))
	case failed:
		attrs = append(attrs, slog.String("outcome", "unconfirmed"))
	}
	logger.LogAttrs(r.Context(), slog.LevelInfo, "Change from a mobile device", attrs...)
}

// journaledObject names the object of a route: the collection after the
// version, and the path values up to {id}. Later values, such as a file
// name, are not the object's identity. An integration and its icon have no
// id: a last {kind} or {service} names them, from a fixed list.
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
		if name == "{id}" || i == len(names)-1 && (name == "{kind}" || name == "{service}") {
			return names[2], strings.Join(found, "/")
		}
	}
	return names[2], ""
}
