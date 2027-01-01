package openai

import (
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// failureFacts say what went wrong in a failed transcription, in the owner's
// words. The web API and the chat bots share them; each adds its own remedy,
// because the place to fix it and the way to retry differ.
var failureFacts = map[Outcome]string{
	OutcomeKeyRejected:      "OpenAI rejected your API key",
	OutcomePermissionDenied: "Your OpenAI key is not allowed to transcribe audio",
	OutcomeRateLimited:      "OpenAI rate limit reached",
	OutcomeQuotaExceeded:    "Your OpenAI quota or billing limit is exhausted",
	OutcomeAudioTooLarge:    "The recording is too large for OpenAI",
	OutcomeTimeout:          "OpenAI did not answer in time",
	OutcomeUnavailable:      "OpenAI did not answer in time",
}

// FailureFact returns the outcome of err and what went wrong. A failure
// without a known outcome has neither. It never includes OpenAI's response
// body.
func FailureFact(err error) (Outcome, string) {
	var failure *Error
	if errors.As(err, &failure) {
		if fact, ok := failureFacts[failure.Outcome]; ok {
			return failure.Outcome, fact
		}
	}
	return "", ""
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
	bytes           int
	transcriptChars int
	audioType       string
	started         time.Time
	duration        time.Duration
	outcome         string
	status          int
	requestID       string
}

func StartObservation(audio Audio) Observation {
	return Observation{bytes: len(audio.Data), audioType: audio.ContentType, started: time.Now()}
}

func (o Observation) Finish(transcript Transcript, err error) Observation {
	o.duration = time.Since(o.started)
	o.transcriptChars = utf8.RuneCountInString(transcript.Text)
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
	attrs := []slog.Attr{
		slog.Int("audio_bytes", o.bytes), slog.String("audio_type", o.audioType),
		slog.Float64("duration_ms", float64(o.duration.Microseconds())/1000), slog.String("outcome", o.outcome),
		slog.Int("upstream_status", o.status), slog.String("openai_request_id", o.requestID),
	}
	if o.outcome == "success" {
		attrs = append(attrs, slog.Int("transcript_chars", o.transcriptChars))
	}
	return attrs
}
