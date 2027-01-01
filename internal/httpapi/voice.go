package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/openai"
)

const (
	openAICredentialKind  = openai.CredentialKind
	openAICredentialName  = openai.CredentialName
	voiceTranscriptPath   = "/api/v1/voice/transcriptions"
	openAICheckTimeout    = 15 * time.Second
	openAIResponseTimeout = openai.ResponseTimeout
)

type openAITranscriber interface {
	CheckKey(context.Context, string) (openai.KeyCheck, error)
	Transcribe(context.Context, string, openai.Audio) (openai.Transcript, error)
}

type openAICredentials interface {
	Put(context.Context, string, string, string, []byte) (credentials.Record, error)
	Get(context.Context, string, string, string) ([]byte, error)
}

// voiceAPI owns the per-user OpenAI key and the transcription endpoint of
// the browser and the mobile app; the key is connected only from the
// browser. The key never reaches a Sandbox; audio and text are never stored
// or logged.
type voiceAPI struct {
	auth        authAPI
	credentials openAICredentials
	openai      openAITranscriber
	slots       *openai.Admission
}

func (api voiceAPI) register(mux routes) {
	mux.HandleFunc("PUT /api/v1/integrations/openai", api.auth.mutation(api.auth.requireOwner(api.connect)))
	// A device shares the owner's slot and the global limit with the
	// browser: one body per owner is in memory at a time.
	mux.HandleFunc("POST "+voiceTranscriptPath, api.auth.ownerBrowserMutationOrMobile(api.transcribe))
}

func (api voiceAPI) connect(w http.ResponseWriter, r *http.Request, owner auth.Owner) {
	var input struct {
		Key string `json:"key"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	check, failure := api.checkAndSave(r, owner.ID, input.Key)
	if failure != nil {
		failure.write(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connected": true, "check": check})
}

// checkAndSave saves a key only after OpenAI recognized it (200 or 403).
func (api voiceAPI) checkAndSave(r *http.Request, ownerID, key string) (openai.KeyCheck, *apiFailure) {
	if !openai.ValidKey(key) {
		return "", errInvalidOpenAIKey
	}
	ctx, cancel := context.WithTimeout(r.Context(), openAICheckTimeout)
	defer cancel()
	check, err := api.openai.CheckKey(ctx, key)
	if err != nil {
		return "", keyCheckFailure(r, err)
	}
	if _, err := api.credentials.Put(r.Context(), ownerID, openAICredentialKind, openAICredentialName, []byte(key)); err != nil {
		logRequestError(r, "save OpenAI key", err)
		return "", errOpenAIKeyUnconfirmed
	}
	return check, nil
}

func (api voiceAPI) transcribe(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	text, failure := api.transcription(w, r, principal)
	if failure != nil {
		if r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
		failure.write(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"text": text})
}

// transcription admits the owner without queueing, then reads the upload and
// forwards it once.
func (api voiceAPI) transcription(w http.ResponseWriter, r *http.Request, principal auth.Principal) (string, requestFailure) {
	ownerID := principal.Owner.ID
	if !api.slots.TryAcquire(ownerID) {
		return "", errTranscriptionBusy
	}
	defer api.slots.Release(ownerID)
	key, failure := api.ownerKey(r, ownerID)
	if failure != nil {
		return "", failure
	}
	_, call := mobileCaller(r)
	device := call == mobileCallVerified
	audio, failure := readVoiceUpload(w, r)
	if failure != nil {
		// A device whose token expired while it was sending is told so; a
		// client that only went away is not an expired device.
		if device && api.auth.service.MobileDeviceExpired(principal) {
			return "", deviceSignedOut(auth.MobileExpired)
		}
		return "", failure
	}
	if device {
		if refusal := api.auth.recheckDevice(r, principal); refusal != nil {
			return "", refusal
		}
	}
	text, failure := api.recognize(r, key, audio)
	if failure != nil {
		return "", failure
	}
	return text, nil
}

func (api voiceAPI) ownerKey(r *http.Request, ownerID string) ([]byte, *apiFailure) {
	key, err := api.credentials.Get(r.Context(), ownerID, openAICredentialKind, openAICredentialName)
	if errors.Is(err, credentials.ErrNotFound) {
		return nil, errOpenAINotConnected
	}
	if err != nil {
		logRequestError(r, "load OpenAI key", err)
		return nil, errVoiceUnavailable
	}
	return key, nil
}

// recognize has its own OpenAI deadline; the request context also ends on a
// client disconnect or Manager shutdown. There is no retry.
func (api voiceAPI) recognize(r *http.Request, key []byte, audio openai.Audio) (string, *apiFailure) {
	ctx, cancel := context.WithTimeout(r.Context(), openAIResponseTimeout)
	defer cancel()
	observation := openai.StartObservation(audio)
	transcript, err := api.openai.Transcribe(ctx, string(key), audio)
	logTranscription(r, observation.Finish(transcript, err))
	if err != nil {
		return "", transcriptionFailure(err)
	}
	if !openai.HasSpeech(transcript.Text) {
		return "", errTranscriptionEmpty
	}
	return transcript.Text, nil
}
