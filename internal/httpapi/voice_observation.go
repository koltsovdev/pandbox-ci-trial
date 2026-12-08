package httpapi

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/openai"
)

// transcriptionObservation is the log record of one OpenAI call: metadata
// only, never the key, audio or text.
type transcriptionObservation struct {
	bytes     int
	audioType string
	started   time.Time
	duration  time.Duration
	outcome   string
	status    int
	requestID string
}

func startTranscriptionObservation(audio openai.Audio) transcriptionObservation {
	return transcriptionObservation{bytes: len(audio.Data), audioType: audio.ContentType, started: time.Now()}
}

func (o transcriptionObservation) finish(transcript openai.Transcript, err error) transcriptionObservation {
	o.duration = time.Since(o.started)
	o.outcome, o.status, o.requestID = "success", transcript.Status, transcript.RequestID
	var failure *openai.Error
	if errors.As(err, &failure) {
		o.outcome, o.status, o.requestID = string(failure.Outcome), failure.Status, failure.RequestID
	} else if err != nil {
		o.outcome = string(openai.OutcomeFailed)
	}
	return o
}

func (o transcriptionObservation) log(r *http.Request) {
	logger, ok := r.Context().Value(loggerContextKey{}).(*slog.Logger)
	if !ok {
		return
	}
	level := slog.LevelInfo
	if o.outcome != "success" {
		level = slog.LevelWarn
	}
	logger.LogAttrs(r.Context(), level, "Voice transcription",
		slog.String("event", "voice_transcription"), slog.Int("audio_bytes", o.bytes), slog.String("audio_type", o.audioType),
		slog.Float64("duration_ms", milliseconds(o.duration)), slog.String("outcome", o.outcome),
		slog.Int("upstream_status", o.status), slog.String("openai_request_id", o.requestID))
}

// voiceSlots admits one transcription per owner and a small global number
// without queueing: a caller over either limit is refused at once.
type voiceSlots struct {
	mu     sync.Mutex
	limit  int
	active map[string]bool
}

func newVoiceSlots(limit int) *voiceSlots {
	return &voiceSlots{limit: limit, active: map[string]bool{}}
}

func (s *voiceSlots) acquire(ownerID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[ownerID] || len(s.active) >= s.limit {
		return false
	}
	s.active[ownerID] = true
	return true
}

func (s *voiceSlots) release(ownerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, ownerID)
}
