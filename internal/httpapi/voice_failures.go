package httpapi

import (
	"errors"
	"net/http"

	"github.com/koltsovdev/pandbox/internal/openai"
)

// apiFailure is one of the voice endpoints' own error responses. OpenAI's
// body is never forwarded.
type apiFailure struct {
	status        int
	code, message string
}

func (f *apiFailure) write(w http.ResponseWriter) { writeAPIError(w, f.status, f.code, f.message) }

var (
	errInvalidOpenAIKey     = &apiFailure{http.StatusBadRequest, "invalid_openai_key", "Enter an OpenAI API key without spaces"}
	errOpenAIKeyRejected    = &apiFailure{http.StatusBadRequest, "openai_key_rejected", "OpenAI rejected this API key"}
	errOpenAICheckFailed    = &apiFailure{http.StatusServiceUnavailable, "openai_check_unavailable", "OpenAI could not check the key. The key was not saved; try again"}
	errOpenAIKeyNotSaved    = &apiFailure{http.StatusServiceUnavailable, "dependency_unavailable", "The OpenAI key could not be saved; try again"}
	errTranscriptionBusy    = &apiFailure{http.StatusTooManyRequests, "transcription_busy", "Another transcription is running; try again when it finishes"}
	errOpenAINotConnected   = &apiFailure{http.StatusConflict, "openai_not_connected", "Connect OpenAI in Settings to use voice input"}
	errVoiceUnavailable     = &apiFailure{http.StatusServiceUnavailable, "dependency_unavailable", "Voice input is temporarily unavailable"}
	errTranscriptionEmpty   = &apiFailure{http.StatusUnprocessableEntity, "transcription_empty", "No speech was recognized"}
	errRecordingEmpty       = &apiFailure{http.StatusUnprocessableEntity, "transcription_empty", "The recording is empty"}
	errAudioTooLarge        = &apiFailure{http.StatusRequestEntityTooLarge, "audio_too_large", "The recording exceeds 25 MB"}
	errAudioUnsupported     = &apiFailure{http.StatusUnsupportedMediaType, "audio_unsupported", "This audio format is not supported"}
	errOneAudioPart         = &apiFailure{http.StatusBadRequest, "invalid_request", "Send exactly one multipart audio part"}
	errUploadInterrupted    = &apiFailure{http.StatusBadRequest, "invalid_request", "The audio upload was interrupted"}
	errTranscriptionFailed  = &apiFailure{http.StatusBadGateway, "transcription_failed", "Transcription failed; try again"}
	errTranscriptionTimeout = &apiFailure{http.StatusBadGateway, "transcription_timeout", "OpenAI did not answer in time; try again"}
)

// The browser treats 401 unauthorized and mfa_required as a lost Pandbox
// session, so no OpenAI outcome maps to either.
var openAIFailures = map[openai.Outcome]*apiFailure{
	openai.OutcomeKeyRejected:      {http.StatusBadGateway, "openai_key_rejected", "OpenAI rejected your API key. Reconnect OpenAI in Settings"},
	openai.OutcomePermissionDenied: {http.StatusBadGateway, "openai_permission_denied", "Your OpenAI key is not allowed to transcribe audio"},
	openai.OutcomeRateLimited:      {http.StatusBadGateway, "openai_rate_limited", "OpenAI rate limit reached; wait and try again"},
	openai.OutcomeQuotaExceeded:    {http.StatusBadGateway, "openai_quota_exceeded", "Your OpenAI quota or billing limit is exhausted"},
	openai.OutcomeAudioTooLarge:    {http.StatusRequestEntityTooLarge, "audio_too_large", "The recording is too large for OpenAI"},
	openai.OutcomeTimeout:          errTranscriptionTimeout,
	openai.OutcomeUnavailable:      errTranscriptionTimeout,
}

func transcriptionFailure(err error) *apiFailure {
	var failure *openai.Error
	if errors.As(err, &failure) {
		if mapped, ok := openAIFailures[failure.Outcome]; ok {
			return mapped
		}
	}
	return errTranscriptionFailed
}

// keyCheckFailure never calls a key invalid unless OpenAI said so.
func keyCheckFailure(r *http.Request, err error) *apiFailure {
	if errors.Is(err, openai.ErrKeyRejected) {
		return errOpenAIKeyRejected
	}
	logRequestError(r, "check OpenAI key", err)
	return errOpenAICheckFailed
}

func hasVisibleText(text string) bool {
	for _, r := range text {
		if r > ' ' && r != 0x7f {
			return true
		}
	}
	return false
}
