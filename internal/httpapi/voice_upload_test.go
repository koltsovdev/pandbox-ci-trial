package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/openai"
)

func TestVoiceTranscriptionValidatesTheBody(t *testing.T) {
	calls := 0
	f := newVoiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"text":"ok"}`)
	})
	f.connectKey()
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	tooLarge := strings.Repeat("a", openai.MaxAudioBytes+1)
	for _, test := range []struct {
		name   string
		parts  []audioPart
		status int
		code   string
	}{
		{"file over 25 MB", []audioPart{webmPart(tooLarge)}, http.StatusRequestEntityTooLarge, "audio_too_large"},
		{"two parts", []audioPart{webmPart("one"), webmPart("two")}, http.StatusBadRequest, "invalid_request"},
		{"wrong field", []audioPart{{name: "file", fileName: "a.webm", contentType: "audio/webm", data: "x"}}, http.StatusBadRequest, "invalid_request"},
		{"unknown type", []audioPart{{name: "audio", fileName: "a.ogg", contentType: "audio/ogg", data: "x"}}, http.StatusUnsupportedMediaType, "audio_unsupported"},
		{"text type", []audioPart{{name: "audio", fileName: "a.txt", contentType: "text/plain", data: "x"}}, http.StatusUnsupportedMediaType, "audio_unsupported"},
		{"empty audio", []audioPart{webmPart("")}, http.StatusUnprocessableEntity, "recording_empty"},
		{"no parts", nil, http.StatusBadRequest, "invalid_request"},
	} {
		response := f.send(test.parts...)
		if response.Code != test.status || errorCode(t, response) != test.code {
			t.Errorf("%s: %d %s", test.name, response.Code, response.Body)
		}
	}
	// A huge multipart preamble is rejected by the body limit before any part.
	framing := "--x\r\n" + strings.Repeat("X-Padding: "+strings.Repeat("p", 1000)+"\r\n", maxVoiceRequestBytes/1000+10)
	response := f.upload(voiceOrigin, "cookie", strings.NewReader(framing), "multipart/form-data; boundary=x")
	if response.Code != http.StatusRequestEntityTooLarge && response.Code != http.StatusBadRequest {
		t.Errorf("oversized framing: %d %s", response.Code, response.Body)
	}
	if response := f.upload(voiceOrigin, "cookie", strings.NewReader("{}"), "application/json"); response.Code != http.StatusBadRequest {
		t.Errorf("non-multipart body: %d", response.Code)
	}
	// Each allowlisted type is accepted.
	for _, contentType := range []string{"audio/webm", "audio/webm;codecs=opus", "audio/mp4", "audio/mpeg", "audio/wav"} {
		if response := f.send(audioPart{name: "audio", fileName: "a", contentType: contentType, data: "x"}); response.Code != http.StatusOK {
			t.Errorf("%s rejected: %d %s", contentType, response.Code, response.Body)
		}
	}
	if calls != 5 {
		t.Fatalf("OpenAI calls = %d, want only the five valid uploads", calls)
	}
	entries, _ := os.ReadDir(temp)
	if len(entries) != 0 {
		t.Fatalf("upload created temporary files: %v", entries)
	}
}

// Scale the voice deadline so the test exceeds the old two-minute budget
// without waiting minutes on the test runner.
type scaledVoiceDeadline struct{ http.ResponseWriter }

func (w scaledVoiceDeadline) SetReadDeadline(deadline time.Time) error {
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Now().Add(time.Until(deadline) / 120))
}

func TestVoiceUploadOutlivesTheServerReadTimeout(t *testing.T) {
	f := newVoiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"text":"slow upload"}`)
	})
	f.connectKey()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(scaledVoiceDeadline{w}, r)
	}))
	server.Config.ReadTimeout = 200 * time.Millisecond
	server.Start()
	defer server.Close()

	body, contentType := multipartBody(webmPart(voiceAudio))
	reader, writer := io.Pipe()
	go func() {
		defer writer.Close()
		half := strings.Index(body.String(), "\r\n\r\n") + 5
		_, _ = writer.Write(body.Bytes()[:half])
		time.Sleep(1400 * time.Millisecond)
		_, _ = writer.Write(body.Bytes()[half:])
	}()
	request, err := http.NewRequest(http.MethodPost, server.URL+voiceTranscriptPath, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Origin", voiceOrigin)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: voiceCookie})
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), "slow upload") {
		t.Fatalf("response = %d %s", response.StatusCode, payload)
	}
}

func TestVoiceUploadTimeoutHasItsOwnCode(t *testing.T) {
	f := newVoiceFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("timed out upload reached OpenAI") })
	f.connectKey()
	body, contentType := multipartBody(webmPart(strings.Repeat("audio", 2000)))
	prefix := strings.NewReader(body.String()[:8192])
	response := f.upload(voiceOrigin, "cookie", io.MultiReader(prefix, iotest.ErrReader(os.ErrDeadlineExceeded)), contentType)
	if response.Code != http.StatusRequestTimeout || errorCode(t, response) != "audio_upload_timeout" {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body)
	}
}
