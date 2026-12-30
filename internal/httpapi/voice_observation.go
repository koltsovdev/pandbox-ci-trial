package httpapi

import (
	"log/slog"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/openai"
)

// logTranscription writes one OpenAI call's metadata to the request log.
func logTranscription(r *http.Request, observation openai.Observation) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return
	}
	attrs := append([]slog.Attr{slog.String("event", "voice_transcription")}, observation.Attrs()...)
	logger.LogAttrs(r.Context(), observation.Level(), "Voice transcription", attrs...)
}
