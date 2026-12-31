package httpapi

import (
	"log/slog"
	"net/http"
	"strconv"

	"github.com/koltsovdev/pandbox/internal/openai"
)

// logTranscription writes one OpenAI call's metadata to the request log.
func logTranscription(r *http.Request, observation openai.Observation) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return
	}
	attrs := append([]slog.Attr{slog.String("event", "voice_transcription")}, observation.Attrs()...)
	if values := r.URL.Query()["recording_ms"]; len(values) == 1 {
		if ms, err := strconv.ParseUint(values[0], 10, 32); err == nil && ms >= 1 && ms <= 3_600_000 {
			attrs = append(attrs, slog.Int64("recording_ms", int64(ms)))
		}
	}
	logger.LogAttrs(r.Context(), observation.Level(), "Voice transcription", attrs...)
}
