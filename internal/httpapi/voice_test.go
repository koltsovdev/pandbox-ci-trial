package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/openai"
)

func TestVoiceTranscriptionIsBrowserOwnerOnly(t *testing.T) {
	calls := 0
	f := newVoiceFixture(t, func(http.ResponseWriter, *http.Request) { calls++ })
	f.connectKey()
	body, contentType := multipartBody(webmPart(voiceAudio))
	for _, test := range []struct {
		name, origin, credential string
		status                   int
	}{
		{"no session", voiceOrigin, "", http.StatusUnauthorized},
		{"bearer token", voiceOrigin, "Bearer pbx_service_token", http.StatusForbidden},
		{"foreign origin", "https://evil.example", "cookie", http.StatusForbidden},
		{"missing origin", "", "cookie", http.StatusForbidden},
	} {
		if response := f.upload(test.origin, test.credential, bytes.NewReader(body.Bytes()), contentType); response.Code != test.status {
			t.Errorf("%s: status %d, want %d", test.name, response.Code, test.status)
		}
	}
	if calls != 0 {
		t.Fatalf("rejected requests reached OpenAI %d times", calls)
	}
}

func TestVoiceTranscriptionRequiresConnectedKey(t *testing.T) {
	f := newVoiceFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("OpenAI called without a key") })
	response := f.send(webmPart(voiceAudio))
	if response.Code != http.StatusConflict || errorCode(t, response) != "openai_not_connected" {
		t.Fatalf("no key: %d %s", response.Code, response.Body)
	}
}

func TestVoiceTranscriptionReturnsOnlyText(t *testing.T) {
	f := newVoiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+voiceKey {
			t.Errorf("OpenAI key = %q", r.Header.Get("Authorization"))
		}
		_ = r.ParseMultipartForm(1 << 20)
		if r.FormValue("model") != openai.TranscriptionModel || r.FormValue("response_format") != "json" {
			t.Errorf("model=%q format=%q", r.FormValue("model"), r.FormValue("response_format"))
		}
		w.Header().Set("X-Request-Id", "req_voice")
		_, _ = io.WriteString(w, `{"text":"`+voiceTranscript+`","usage":{"seconds":3},"logprobs":[]}`)
	})
	f.connectKey()
	response := f.send(webmPart(voiceAudio))
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != `{"text":"`+voiceTranscript+`"}` {
		t.Fatalf("response = %d %s", response.Code, response.Body)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("transcript response is cacheable")
	}
	logs := f.logs.String()
	for _, secret := range []string{voiceKey, voiceAudio, voiceTranscript} {
		if strings.Contains(logs, secret) {
			t.Fatalf("logs contain %q: %s", secret, logs)
		}
	}
	for _, metadata := range []string{`"event":"voice_transcription"`, `"audio_bytes":18`, `"audio_type":"audio/webm"`, `"upstream_status":200`, `"openai_request_id":"req_voice"`} {
		if !strings.Contains(logs, metadata) {
			t.Fatalf("logs miss %s: %s", metadata, logs)
		}
	}
}

func TestVoiceTranscriptionMapsOpenAIFailuresToOwnCodes(t *testing.T) {
	for _, test := range []struct {
		status              int
		body, code, message string
		responseCode        int
	}{
		{401, `{"error":{"message":"Incorrect API key sk-owner-canary","code":"invalid_api_key"}}`, "openai_key_rejected", "OpenAI rejected your API key. Reconnect OpenAI in Settings", http.StatusBadGateway},
		{403, `{"error":{"message":"denied"}}`, "openai_permission_denied", "Your OpenAI key is not allowed to transcribe audio", http.StatusBadGateway},
		{429, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`, "openai_rate_limited", "OpenAI rate limit reached; wait and try again", http.StatusBadGateway},
		{429, `{"error":{"code":"insufficient_quota","type":"insufficient_quota","message":"upstream detail"}}`, "openai_quota_exceeded", "Your OpenAI quota or billing limit is exhausted", http.StatusBadGateway},
		{413, `{"error":{"message":"upstream detail"}}`, "audio_too_large", "The recording is too large for OpenAI", http.StatusRequestEntityTooLarge},
		{500, `{"error":{"message":"internal upstream detail"}}`, "transcription_timeout", "OpenAI did not answer in time; try again", http.StatusBadGateway},
		{400, `{"error":{"message":"upstream detail"}}`, "transcription_failed", "Transcription failed; try again", http.StatusBadGateway},
		{200, `{"text":""}`, "transcription_empty", "No speech was recognized", http.StatusUnprocessableEntity},
		{200, `{"text":" \n\t "}`, "transcription_empty", "No speech was recognized", http.StatusUnprocessableEntity},
	} {
		f := newVoiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body)
		})
		f.connectKey()
		response := f.send(webmPart(voiceAudio))
		if code, message := apiError(response); response.Code != test.responseCode || code != test.code || message != test.message {
			t.Errorf("OpenAI %d %s: got %d %s", test.status, test.body, response.Code, response.Body)
		}
		if response.Code == http.StatusUnauthorized || strings.Contains(response.Body.String(), `"unauthorized"`) || strings.Contains(response.Body.String(), "mfa_required") {
			t.Errorf("OpenAI %d ends the Pandbox session: %d %s", test.status, response.Code, response.Body)
		}
		if strings.Contains(response.Body.String(), "upstream detail") || strings.Contains(response.Body.String(), voiceKey) {
			t.Errorf("raw OpenAI body exposed: %s", response.Body)
		}
	}
}

type voiceDeadlineProbe struct {
	openAITranscriber
	remaining time.Duration
}

func (p *voiceDeadlineProbe) Transcribe(ctx context.Context, _ string, _ openai.Audio) (openai.Transcript, error) {
	deadline, _ := ctx.Deadline()
	p.remaining = time.Until(deadline)
	return openai.Transcript{Text: voiceTranscript}, nil
}

func TestVoiceTranscriptionDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probe := &voiceDeadlineProbe{}
		api := voiceAPI{openai: probe}
		_, failure := api.recognize(voiceRequest(), []byte(voiceKey), openai.Audio{})
		if failure != nil || probe.remaining != 180*time.Second {
			t.Fatalf("OpenAI time left = %v, failure = %v", probe.remaining, failure)
		}
	})
}

func TestVoiceRecordingDurationIsOptionalMetadata(t *testing.T) {
	const text = "Hello 🌍"
	v := newMobileVoice(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"text":"`+text+`"}`)
	})
	v.connectKey()
	token := v.f.signIn()
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"recording_ms=1", 1}, {"recording_ms=3600000", 3600000},
		{"", 0}, {"recording_ms=", 0}, {"recording_ms=-1", 0}, {"recording_ms=0", 0},
		{"recording_ms=3600001", 0}, {"recording_ms=1.5", 0}, {"recording_ms=invalid", 0},
		{"recording_ms=1&recording_ms=2", 0},
	} {
		v.logs.Reset()
		req := withBearer(voiceRequest(appAudio(voiceAudio)), token)
		req.URL.RawQuery = tc.query
		response := serveVoiceWith(v.handler, req)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), text) {
			t.Fatalf("%q: transcription failed: %d %s", tc.query, response.Code, response.Body)
		}
		if strings.Contains(v.logs.String(), text) {
			t.Fatal("the log contains transcript text")
		}
		var found bool
		for _, line := range strings.Split(v.logs.String(), "\n") {
			var record map[string]any
			if json.Unmarshal([]byte(line), &record) != nil || record["event"] != "voice_transcription" {
				continue
			}
			found = true
			ms, present := record["recording_ms"]
			if record["transcript_chars"] != float64(7) || present != (tc.want > 0) || present && ms != float64(tc.want) {
				t.Errorf("%q: unexpected metadata: %v", tc.query, record)
			}
		}
		if !found {
			t.Fatalf("%q: missing transcription log", tc.query)
		}
	}
}
