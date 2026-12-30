package httpapi

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"time"

	"github.com/koltsovdev/pandbox/internal/openai"
)

const (
	// Multipart framing (boundaries and part headers) gets a small separate
	// allowance above the audio limit; a larger body is rejected unread.
	multipartOverheadBytes = 64 << 10
	maxVoiceRequestBytes   = openai.MaxAudioBytes + multipartOverheadBytes
	// The upload has its own read deadline instead of the Manager's 30-second
	// ReadTimeout. net/http clears it once the body is consumed, so a client
	// disconnect while OpenAI answers still cancels the request context.
	voiceUploadTimeout = 5 * time.Minute
)

// Base media types accepted from the browser and the extension OpenAI uses
// to recognize each container.
var voiceAudioTypes = map[string]string{
	"audio/webm": "audio.webm",
	"audio/mp4":  "audio.mp4",
	"audio/mpeg": "audio.mp3",
	"audio/wav":  "audio.wav",
}

// readVoiceUpload accepts exactly one "audio" part, bounded before parsing
// and read into memory without temporary files.
func readVoiceUpload(w http.ResponseWriter, r *http.Request) (openai.Audio, *apiFailure) {
	if r.ContentLength > maxVoiceRequestBytes {
		return openai.Audio{}, errAudioTooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxVoiceRequestBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		return openai.Audio{}, errOneAudioPart
	}
	// A context deadline alone does not interrupt a blocked body read.
	var expiry time.Time
	if _, call := mobileCaller(r); call == mobileCallVerified {
		expiry, _ = r.Context().Deadline()
		if !expiry.IsZero() && time.Until(expiry) < 30*time.Second {
			if err := http.NewResponseController(w).SetReadDeadline(expiry); err != nil {
				return openai.Audio{}, errVoiceUnavailable
			}
		}
	}
	audio, failure := readAudioPart(w, reader, expiry)
	if failure == nil {
		failure = requireNoMoreParts(reader)
	}
	if failure == nil && len(audio.Data) == 0 {
		failure = errRecordingEmpty
	}
	return audio, failure
}

func readAudioPart(w http.ResponseWriter, reader *multipart.Reader, expiry time.Time) (openai.Audio, *apiFailure) {
	part, err := reader.NextPart()
	if err != nil {
		return openai.Audio{}, uploadFailure(err, errOneAudioPart)
	}
	audio, failure := audioHeader(part)
	if failure != nil {
		return audio, failure
	}
	// Keep the ordinary deadline until a valid part header has been read.
	deadline := time.Now().Add(voiceUploadTimeout)
	if !expiry.IsZero() && expiry.Before(deadline) {
		deadline = expiry
	}
	if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil {
		return audio, errVoiceUnavailable
	}
	audio.Data, err = io.ReadAll(io.LimitReader(part, openai.MaxAudioBytes+1))
	if err != nil {
		return audio, uploadFailure(err, errUploadInterrupted)
	}
	if len(audio.Data) > openai.MaxAudioBytes {
		return audio, errAudioTooLarge
	}
	return audio, nil
}

// audioHeader checks the part name and its allowlisted type; the client's
// file name is not forwarded.
func audioHeader(part *multipart.Part) (openai.Audio, *apiFailure) {
	if part.FormName() != "audio" || part.FileName() == "" {
		return openai.Audio{}, errOneAudioPart
	}
	mediaType, _, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
	fileName, allowed := voiceAudioTypes[mediaType]
	if err != nil || !allowed {
		return openai.Audio{}, errAudioUnsupported
	}
	return openai.Audio{ContentType: mediaType, FileName: fileName}, nil
}

func requireNoMoreParts(reader *multipart.Reader) *apiFailure {
	_, err := reader.NextPart()
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return errOneAudioPart
	}
	return uploadFailure(err, errOneAudioPart)
}

func uploadFailure(err error, fallback *apiFailure) *apiFailure {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return errAudioTooLarge
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errVoiceUploadTimeout
	}
	return fallback
}
