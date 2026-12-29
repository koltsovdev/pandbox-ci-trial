package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/openai"
)

const (
	mobileVoiceText = "Fix the failing test"
	// mobileVoiceFile is the app's own file name; it is neither forwarded
	// nor logged.
	mobileVoiceFile = "dictation-7f3a.m4a"
)

type mobileVoice struct {
	f       *mobileHTTPFixture
	handler http.Handler
	mux     *http.ServeMux
	// old is the route as it was registered before devices, behind the
	// same gate and logging.
	old   http.Handler
	keys  *voiceKeys
	slots *openai.Admission
	logs  *bytes.Buffer
	calls chan struct{}
}

// newMobileVoice serves dictation over the real gate and request logging;
// upstream answers OpenAI's calls.
func newMobileVoice(t *testing.T, upstream http.HandlerFunc) *mobileVoice {
	t.Helper()
	f := newMobileHTTPFixture(t, true, nil)
	v := &mobileVoice{f: f, keys: &voiceKeys{values: map[string][]byte{}}, slots: openai.NewAdmission(openai.MaxConcurrentTranscriptions), logs: &bytes.Buffer{}, calls: make(chan struct{}, 16)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.calls <- struct{}{}
		upstream(w, r)
	}))
	t.Cleanup(server.Close)
	api := voiceAPI{auth: f.authAPI(), credentials: v.keys, openai: openai.NewClient(server.URL), slots: v.slots}
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{w: v.logs}, nil))
	v.mux = http.NewServeMux()
	api.register(v.mux)
	v.handler = requestLogging(logger, mobileGate{service: f.service, mux: v.mux, available: true, next: v.mux})
	old := http.NewServeMux()
	old.HandleFunc("POST "+voiceTranscriptPath, api.auth.ownerBrowserMutation(api.transcribe))
	v.old = requestLogging(logger, old)
	return v
}

func (v *mobileVoice) connectKey() {
	_, _ = v.keys.Put(context.Background(), auth.OwnerID, openAICredentialKind, openAICredentialName, []byte(voiceKey))
}

func voiceRequest(parts ...audioPart) *http.Request {
	body, contentType := multipartBody(parts...)
	request := httptest.NewRequest(http.MethodPost, voiceTranscriptPath, body)
	request.Header.Set("Content-Type", contentType)
	return request
}

func appAudio(data string) audioPart {
	return audioPart{name: "audio", fileName: mobileVoiceFile, contentType: "audio/mp4", data: data}
}

func serveVoiceWith(handler http.Handler, request *http.Request) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	handler.ServeHTTP(voiceResponseRecorder{response}, request)
	return response
}

func (v *mobileVoice) device(token string, parts ...audioPart) *httptest.ResponseRecorder {
	return serveVoiceWith(v.handler, withBearer(voiceRequest(parts...), token))
}

func (v *mobileVoice) browser(parts ...audioPart) *httptest.ResponseRecorder {
	return serveVoiceWith(v.handler, withBrowser(voiceRequest(parts...), v.f.browser, true))
}

// sameVoiceAnswer: the device's answer is the browser's, byte for byte;
// the gate adds no-store, which the transcript has anyway.
func sameVoiceAnswer(t *testing.T, name string, device, browser *httptest.ResponseRecorder) {
	t.Helper()
	if device.Code != browser.Code || !bytes.Equal(device.Body.Bytes(), browser.Body.Bytes()) ||
		device.Header().Get("Retry-After") != browser.Header().Get("Retry-After") || device.Header().Get("Content-Type") != browser.Header().Get("Content-Type") {
		t.Fatalf("%s: device %d %s, browser %d %s", name, device.Code, device.Body.String(), browser.Code, browser.Body.String())
	}
}

// A device dictates with the browser's form and gets the browser's answer:
// the text alone, not cached.
func TestMobileDictationAnswersAsTheBrowser(t *testing.T) {
	v := newMobileVoice(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+voiceKey {
			t.Errorf("OpenAI key = %q", r.Header.Get("Authorization"))
		}
		_ = r.ParseMultipartForm(1 << 20)
		if _, header, err := r.FormFile("file"); err != nil || header.Filename != "audio.mp4" || header.Header.Get("Content-Type") != "audio/mp4" {
			t.Errorf("OpenAI file = %+v %v", header, err)
		}
		_, _ = io.WriteString(w, `{"text":"`+mobileVoiceText+`","usage":{"seconds":3}}`)
	})
	v.connectKey()
	token := v.f.signIn()
	device := v.device(token, appAudio(voiceAudio))
	if device.Code != http.StatusOK || strings.TrimSpace(device.Body.String()) != `{"text":"`+mobileVoiceText+`"}` || device.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("device = %d %v %s", device.Code, device.Header(), device.Body.String())
	}
	goldenMobileError(t, "voice_transcription.json", device)
	browser := v.browser(appAudio(voiceAudio))
	sameVoiceAnswer(t, "success", device, browser)
	if browser.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("the browser's transcript is cacheable")
	}
	// The record of the call is the browser's: no device, file name, audio
	// or text.
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(v.logs.String()), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["event"] == "voice_transcription" {
			delete(record, "time")
			delete(record, "request_id")
			delete(record, "duration_ms")
			records = append(records, record)
		}
	}
	if len(records) != 2 || jsonOf(t, records[0]) != jsonOf(t, records[1]) {
		t.Fatalf("device and browser records differ: %v", records)
	}
	for _, secret := range []string{deviceID(token), token, mobileVoiceFile, voiceAudio, mobileVoiceText, voiceKey} {
		if strings.Contains(v.logs.String(), secret) {
			t.Fatalf("logs contain %q: %s", secret, v.logs.String())
		}
	}
}

// Every refusal of the form and of the key reaches a device as the
// browser's bytes, and none reaches OpenAI.
func TestMobileDictationRefusalsAreTheBrowsers(t *testing.T) {
	v := newMobileVoice(t, func(http.ResponseWriter, *http.Request) { t.Error("a refused upload reached OpenAI") })
	token := v.f.signIn()
	tooLarge := strings.Repeat("a", openai.MaxAudioBytes+1)
	for _, tc := range []struct {
		name   string
		parts  []audioPart
		status int
		code   string
		golden string
	}{
		{"not connected", []audioPart{appAudio(voiceAudio)}, http.StatusConflict, "openai_not_connected", "error_openai_not_connected.json"},
		{"two parts", []audioPart{appAudio(voiceAudio), appAudio(voiceAudio)}, http.StatusBadRequest, "invalid_request", ""},
		{"no file name", []audioPart{{name: "audio", contentType: "audio/mp4", data: voiceAudio}}, http.StatusBadRequest, "invalid_request", ""},
		{"other part", []audioPart{{name: "file", fileName: mobileVoiceFile, contentType: "audio/mp4", data: voiceAudio}}, http.StatusBadRequest, "invalid_request", ""},
		{"no part", nil, http.StatusBadRequest, "invalid_request", ""},
		{"unsupported", []audioPart{{name: "audio", fileName: mobileVoiceFile, contentType: "audio/ogg", data: voiceAudio}}, http.StatusUnsupportedMediaType, "audio_unsupported", ""},
		{"empty", []audioPart{appAudio("")}, http.StatusUnprocessableEntity, "recording_empty", ""},
		{"too large", []audioPart{appAudio(tooLarge)}, http.StatusRequestEntityTooLarge, "audio_too_large", "error_audio_too_large.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name != "not connected" {
				v.connectKey()
			}
			device := v.device(token, tc.parts...)
			wantEnvelope(t, device, tc.status, tc.code)
			sameVoiceAnswer(t, tc.name, device, v.browser(tc.parts...))
			if tc.golden != "" {
				goldenMobileError(t, tc.golden, device)
			}
		})
	}
	if len(v.calls) != 0 {
		t.Fatalf("OpenAI was called %d times", len(v.calls))
	}
}

// The device and the browser share the owner's one transcription and the
// global limit: one body per owner is in memory at a time, and busy has no
// Retry-After.
func TestMobileDictationSharesTheOwnersSlot(t *testing.T) {
	release := make(chan struct{}, 1)
	v := newMobileVoice(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.WriteString(w, `{"text":"`+mobileVoiceText+`"}`)
	})
	v.connectKey()
	token := v.f.signIn()
	for _, tc := range []struct {
		name             string
		running, refused func() *httptest.ResponseRecorder
		golden           string
	}{
		{"browser running", func() *httptest.ResponseRecorder { return v.browser(appAudio(voiceAudio)) },
			func() *httptest.ResponseRecorder { return v.device(token, appAudio(voiceAudio)) }, "error_transcription_busy.json"},
		{"device running", func() *httptest.ResponseRecorder { return v.device(token, appAudio(voiceAudio)) },
			func() *httptest.ResponseRecorder { return v.browser(appAudio(voiceAudio)) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- tc.running() }()
			// A failed check still lets the running one finish.
			released := false
			defer func() {
				if !released {
					release <- struct{}{}
				}
			}()
			<-v.calls // the running one holds the slot and waits for OpenAI
			busy := tc.refused()
			wantError(t, busy, http.StatusTooManyRequests, "transcription_busy")
			if busy.Header().Get("Retry-After") != "" {
				t.Fatalf("busy has Retry-After %q", busy.Header().Get("Retry-After"))
			}
			if tc.golden != "" {
				goldenMobileError(t, tc.golden, busy)
			}
			release <- struct{}{}
			released = true
			if running := <-done; running.Code != http.StatusOK {
				t.Fatalf("running = %d %s", running.Code, running.Body.String())
			}
		})
	}
	// The global limit counts devices as owners are counted.
	for _, other := range []string{"a", "b", "c", "d"} {
		if !v.slots.TryAcquire(other) {
			t.Fatal("the stand could not fill the global limit")
		}
	}
	wantEnvelope(t, v.device(token, appAudio(voiceAudio)), http.StatusTooManyRequests, "transcription_busy")
}

// Who may dictate: a revoked device gets 401 with its reason, a device
// token past the gate is no browser, the key is connected only from the
// browser, and every request without a device is decided as before.
func TestMobileDictationCallers(t *testing.T) {
	v := newMobileVoice(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"text":"`+mobileVoiceText+`"}`)
	})
	v.connectKey()
	token, revoked := v.f.signIn(), v.f.signIn()
	if err := v.f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(revoked)); err != nil {
		t.Fatal(err)
	}
	wantMobile401(t, v.device(revoked, appAudio(voiceAudio)), "revoked")
	wantError(t, serveVoiceWith(v.mux, withBearer(voiceRequest(appAudio(voiceAudio)), token)), http.StatusForbidden, "owner_required")
	connect := withBearer(jsonRequest(http.MethodPut, "/api/v1/integrations/openai", map[string]string{"key": "sk-device"}), token)
	wantError(t, serveVoiceWith(v.handler, connect), http.StatusForbidden, "mobile_route_forbidden")
	if len(v.calls) != 0 {
		t.Fatalf("a refused caller reached OpenAI %d times", len(v.calls))
	}
	_, serviceToken, _ := v.f.service.CreateServiceToken(context.Background(), "automation", []string{"sessions:write"})
	for name, request := range map[string]func() *http.Request{
		"browser":   func() *http.Request { return withBrowser(voiceRequest(appAudio(voiceAudio)), v.f.browser, true) },
		"no origin": func() *http.Request { return withBrowser(voiceRequest(appAudio(voiceAudio)), v.f.browser, false) },
		"foreign origin": func() *http.Request {
			r := withBrowser(voiceRequest(appAudio(voiceAudio)), v.f.browser, false)
			r.Header.Set("Origin", "https://evil.example")
			return r
		},
		"no session": func() *http.Request {
			r := voiceRequest(appAudio(voiceAudio))
			r.Header.Set("Origin", mobileHTTPOrigin)
			return r
		},
		"service token": func() *http.Request { return withBearer(voiceRequest(appAudio(voiceAudio)), serviceToken) },
		"other bearer":  func() *http.Request { return withBearer(voiceRequest(appAudio(voiceAudio)), "pbx_unknown") },
	} {
		now, before := serveVoiceWith(v.handler, request()), serveVoiceWith(v.old, request())
		if now.Code != before.Code || !bytes.Equal(now.Body.Bytes(), before.Body.Bytes()) || now.Header().Get("Cache-Control") != before.Header().Get("Cache-Control") {
			t.Fatalf("%s changed: %d %s, before %d %s", name, now.Code, now.Body.String(), before.Code, before.Body.String())
		}
	}
}

// heldUpload sends a device's dictation whose body stops halfway: it
// returns once the handler is reading the body, past the gate; finish
// sends the rest and waits for the answer. A handler that answered without
// reading the body (the gate refused it) closes the pipe; finish then
// returns that answer for the case to judge, instead of the write hanging.
func (v *mobileVoice) heldUpload(t *testing.T, token string) (finish func() *httptest.ResponseRecorder) {
	t.Helper()
	body, contentType := multipartBody(appAudio(voiceAudio))
	reader, writer := io.Pipe()
	request := withBearer(httptest.NewRequest(http.MethodPost, voiceTranscriptPath, reader), token)
	request.Header.Set("Content-Type", contentType)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		defer reader.Close()
		done <- serveVoiceWith(v.handler, request)
	}()
	half := body.Len() / 2
	if _, err := writer.Write(body.Bytes()[:half]); err != nil {
		early := <-done
		t.Logf("answered before the body was read: %d %s", early.Code, early.Body.String())
		return func() *httptest.ResponseRecorder { return early }
	}
	return func() *httptest.ResponseRecorder {
		_, _ = writer.Write(body.Bytes()[half:])
		_ = writer.Close()
		return <-done
	}
}

func (v *mobileVoice) slotsHeld() int {
	if !v.slots.TryAcquire(auth.OwnerID) {
		return 1
	}
	v.slots.Release(auth.OwnerID)
	return 0
}

func (v *mobileVoice) expireIn(token string, d time.Duration) {
	v.f.store.mu.Lock()
	defer v.f.store.mu.Unlock()
	device := v.f.store.devices[deviceID(token)]
	device.ExpiresAt = time.Now().Add(d)
	v.f.store.devices[device.ID] = device
}

// Receiving the body can take minutes: the device is checked once more
// before the owner's key is spent. A device revoked or expired meanwhile
// gets 401 with its reason, a check that fails gets 503; OpenAI is not
// called and the owner's slot is free again.
func TestMobileDictationRechecksTheDeviceBeforeOpenAI(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(v *mobileVoice, token string)
		before func(v *mobileVoice, token string)
		check  func(t *testing.T, result *httptest.ResponseRecorder)
	}{
		{name: "revoked", during: func(v *mobileVoice, token string) {
			if err := v.f.service.RevokeMobileDevice(context.Background(), auth.OwnerID, deviceID(token)); err != nil {
				t.Fatal(err)
			}
		}, check: func(t *testing.T, result *httptest.ResponseRecorder) { wantMobile401(t, result, "revoked") }},
		{name: "expired", before: func(v *mobileVoice, token string) { v.expireIn(token, time.Second) },
			during: func(v *mobileVoice, _ string) {
				time.Sleep(1100 * time.Millisecond)
				// The request's context ends with the token: a real store
				// answers a read on it with the context's error.
				v.f.store.mu.Lock()
				v.f.store.deviceReadErr = context.DeadlineExceeded
				v.f.store.mu.Unlock()
			},
			check: func(t *testing.T, result *httptest.ResponseRecorder) { wantMobile401(t, result, "expired") }},
		{name: "unavailable", during: func(v *mobileVoice, _ string) {
			v.f.store.mu.Lock()
			v.f.store.deviceReadErr = errors.New("store down")
			v.f.store.mu.Unlock()
		}, check: func(t *testing.T, result *httptest.ResponseRecorder) {
			wantError(t, result, http.StatusServiceUnavailable, "dependency_unavailable")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newMobileVoice(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"text":"`+mobileVoiceText+`"}`)
			})
			v.connectKey()
			token := v.f.signIn()
			if tc.before != nil {
				tc.before(v, token)
			}
			finish := v.heldUpload(t, token)
			tc.during(v, token)
			tc.check(t, finish())
			if len(v.calls) != 0 || v.slotsHeld() != 0 {
				t.Fatalf("OpenAI calls %d, slots held %d", len(v.calls), v.slotsHeld())
			}
		})
	}
	// The browser is not rechecked: a store that cannot read devices does
	// not touch it.
	v := newMobileVoice(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"text":"`+mobileVoiceText+`"}`)
	})
	v.connectKey()
	v.f.store.deviceReadErr = errors.New("store down")
	if browser := v.browser(appAudio(voiceAudio)); browser.Code != http.StatusOK {
		t.Fatalf("browser = %d %s", browser.Code, browser.Body.String())
	}
}

// On a real server a device's stalled body is read only until its token
// expires: the owner's slot is free then, not after the five minutes of the
// upload, and the device is told it expired.
func TestMobileDictationStalledBodyEndsAtTheTokenExpiry(t *testing.T) {
	v := newMobileVoice(t, func(http.ResponseWriter, *http.Request) { t.Error("a stalled upload reached OpenAI") })
	v.connectKey()
	token := v.f.signIn()
	v.expireIn(token, time.Second)
	server := httptest.NewServer(v.handler)
	t.Cleanup(server.Close)
	body, contentType := multipartBody(appAudio(voiceAudio))
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	request, err := http.NewRequest(http.MethodPost, server.URL+voiceTranscriptPath, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Authorization", "Bearer "+token)
	answered := make(chan *http.Response, 1)
	go func() {
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			answered <- nil
			return
		}
		answered <- response
	}()
	if _, err := writer.Write(body.Bytes()[:body.Len()/2]); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	for v.slotsHeld() != 0 {
		if time.Since(started) > 5*time.Second {
			t.Fatal("the stalled body still holds the owner's slot")
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case response := <-answered:
		if response == nil {
			t.Fatal("the device got no answer")
		}
		defer response.Body.Close()
		raw, _ := io.ReadAll(response.Body)
		if response.StatusCode != http.StatusUnauthorized || !strings.Contains(string(raw), `"reason":"expired"`) {
			t.Fatalf("answer = %d %s", response.StatusCode, raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the device got no answer")
	}
}
