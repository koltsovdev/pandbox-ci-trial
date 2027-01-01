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
	errAuthenticationUnavailable = &apiFailure{http.StatusServiceUnavailable, "dependency_unavailable", "Authentication service is unavailable"}
	errInvalidOpenAIKey          = &apiFailure{http.StatusBadRequest, "invalid_openai_key", "Enter an OpenAI API key without spaces"}
	errOpenAIKeyRejected         = &apiFailure{http.StatusBadRequest, "openai_key_rejected", "OpenAI rejected this API key"}
	errOpenAICheckFailed         = &apiFailure{http.StatusServiceUnavailable, "openai_check_unavailable", "OpenAI could not check the key. The key was not saved; try again"}
	errOpenAIKeyUnconfirmed      = &apiFailure{http.StatusServiceUnavailable, "dependency_unavailable", "Could not confirm that the OpenAI key was saved; read the connection again"}
	errTranscriptionBusy         = &apiFailure{http.StatusTooManyRequests, "transcription_busy", "Another transcription is running; try again when it finishes"}
	errOpenAINotConnected        = &apiFailure{http.StatusConflict, "openai_not_connected", "Connect OpenAI in Settings to use voice input"}
	errVoiceUnavailable          = &apiFailure{http.StatusServiceUnavailable, "dependency_unavailable", "Voice input is temporarily unavailable"}
	errTranscriptionEmpty        = &apiFailure{http.StatusUnprocessableEntity, "transcription_empty", "No speech was recognized"}
	errRecordingEmpty            = &apiFailure{http.StatusUnprocessableEntity, "recording_empty", "The recording is empty"}
	errAudioTooLarge             = &apiFailure{http.StatusRequestEntityTooLarge, "audio_too_large", "The recording exceeds 25 MB"}
	errAudioUnsupported          = &apiFailure{http.StatusUnsupportedMediaType, "audio_unsupported", "This audio format is not supported"}
	errOneAudioPart              = &apiFailure{http.StatusBadRequest, "invalid_request", "Send exactly one multipart audio part"}
	errVoiceUploadTimeout        = &apiFailure{http.StatusRequestTimeout, "audio_upload_timeout", "The audio upload timed out. Try again."}
	errUploadInterrupted         = &apiFailure{http.StatusBadRequest, "invalid_request", "The audio upload was interrupted"}
	errTranscriptionFailed       = &apiFailure{http.StatusBadGateway, "transcription_failed", "Transcription failed; try again"}
)

// The browser treats 401 unauthorized and mfa_required as a lost Pandbox
// session, so no OpenAI outcome maps to either. The message is the fact from
// openai.FailureFact, shared with the chat bots, and the web's own remedy.
var openAIFailureCodes = map[openai.Outcome]struct {
	status       int
	code, remedy string
}{
	openai.OutcomeKeyRejected:      {http.StatusBadGateway, "openai_key_rejected", ". Reconnect OpenAI in Settings"},
	openai.OutcomePermissionDenied: {http.StatusBadGateway, "openai_permission_denied", ""},
	openai.OutcomeRateLimited:      {http.StatusBadGateway, "openai_rate_limited", "; wait and try again"},
	openai.OutcomeQuotaExceeded:    {http.StatusBadGateway, "openai_quota_exceeded", ""},
	openai.OutcomeAudioTooLarge:    {http.StatusRequestEntityTooLarge, "audio_too_large", ""},
	openai.OutcomeTimeout:          {http.StatusBadGateway, "transcription_timeout", "; try again"},
	openai.OutcomeUnavailable:      {http.StatusBadGateway, "transcription_timeout", "; try again"},
}

func transcriptionFailure(err error) *apiFailure {
	outcome, fact := openai.FailureFact(err)
	if mapped, ok := openAIFailureCodes[outcome]; ok && fact != "" {
		return &apiFailure{mapped.status, mapped.code, fact + mapped.remedy}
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
