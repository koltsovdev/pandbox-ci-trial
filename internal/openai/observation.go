package openai

import (
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"
)

// failureMessages are the owner-facing sentences for a failed transcription.
// The web API and the chat bots show the same words.
var failureMessages = map[Outcome]string{
	OutcomeKeyRejected:      "OpenAI rejected your API key. Reconnect OpenAI in Settings",
	OutcomePermissionDenied: "Your OpenAI key is not allowed to transcribe audio",
	OutcomeRateLimited:      "OpenAI rate limit reached; wait and try again",
	OutcomeQuotaExceeded:    "Your OpenAI quota or billing limit is exhausted",
	OutcomeAudioTooLarge:    "The recording is too large for OpenAI",
	OutcomeTimeout:          "OpenAI did not answer in time; try again",
	OutcomeUnavailable:      "OpenAI did not answer in time; try again",
}

// FailedMessage is the sentence for a failure without a known outcome.
const FailedMessage = "Transcription failed; try again"

// FailureMessage returns the owner-facing sentence for err. It never includes
// OpenAI's response body.
func FailureMessage(err error) string {
	var failure *Error
	if errors.As(err, &failure) {
		if message, ok := failureMessages[failure.Outcome]; ok {
			return message
		}
	}
	return FailedMessage
}

// HasSpeech reports whether a transcript has a visible character. Spaces,
// controls and format characters alone are no speech.
func HasSpeech(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool {
		return !unicode.IsSpace(r) && !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r)
	})
}

// Observation is the log record of one transcription: metadata only, never
// the key, the audio or the text.
type Observation struct {
	bytes     int
	audioType string
	started   time.Time
	duration  time.Duration
	outcome   string
	status    int
	requestID string
}

func StartObservation(audio Audio) Observation {
	return Observation{bytes: len(audio.Data), audioType: audio.ContentType, started: time.Now()}
}

func (o Observation) Finish(transcript Transcript, err error) Observation {
	o.duration = time.Since(o.started)
	o.outcome, o.status, o.requestID = "success", transcript.Status, transcript.RequestID
	var failure *Error
	switch {
	case errors.As(err, &failure):
		o.outcome, o.status, o.requestID = string(failure.Outcome), failure.Status, failure.RequestID
	case errors.Is(err, ErrBusy):
		o.outcome = "busy"
	case errors.Is(err, ErrNotConnected):
		o.outcome = "not_connected"
	case errors.Is(err, ErrKeyUnavailable):
		o.outcome = "key_unavailable"
	case err != nil:
		o.outcome = string(OutcomeFailed)
	}
	return o
}

func (o Observation) Level() slog.Level {
	if o.outcome != "success" {
		return slog.LevelWarn
	}
	return slog.LevelInfo
}

func (o Observation) Attrs() []slog.Attr {
	return []slog.Attr{
		slog.Int("audio_bytes", o.bytes), slog.String("audio_type", o.audioType),
		slog.Float64("duration_ms", float64(o.duration.Microseconds())/1000), slog.String("outcome", o.outcome),
		slog.Int("upstream_status", o.status), slog.String("openai_request_id", o.requestID),
	}
}
