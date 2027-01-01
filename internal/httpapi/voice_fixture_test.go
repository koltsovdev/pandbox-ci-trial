package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/openai"
)

const (
	voiceOrigin     = "https://pandbox.example"
	voiceCookie     = "browser-secret"
	voiceKey        = "sk-owner-canary"
	voiceAudio      = "AUDIO-CANARY-BYTES"
	voiceTranscript = "Transcript canary"
)

type voiceKeys struct {
	mu     sync.Mutex
	values map[string][]byte
}

func (k *voiceKeys) Put(_ context.Context, ownerID, kind, name string, value []byte) (credentials.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.values[ownerID+"/"+kind+":"+name] = append([]byte(nil), value...)
	return credentials.Record{ID: kind + ":" + name, OwnerID: ownerID, Kind: kind, Name: name}, nil
}

func (k *voiceKeys) Get(_ context.Context, ownerID, kind, name string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	value, ok := k.values[ownerID+"/"+kind+":"+name]
	if !ok {
		return nil, credentials.ErrNotFound
	}
	return value, nil
}

type voiceFixture struct {
	t        *testing.T
	handler  http.Handler
	keys     *voiceKeys
	logs     *bytes.Buffer
	upstream *httptest.Server
	slots    *openai.Admission
}

func newVoiceFixture(t *testing.T, upstream http.HandlerFunc) *voiceFixture {
	t.Helper()
	now := time.Now().UTC()
	factor := now.Add(-time.Minute)
	store := &tokenActionStore{owner: auth.Owner{ID: auth.OwnerID, Username: "owner", SetupState: auth.SetupActive, SessionVersion: 1, Revision: 1, MFA: &auth.ActiveMFA{Generation: 1}}, session: auth.WebSession{ID: "browser", OwnerID: auth.OwnerID, TokenHash: tokenTestHash("web-session", voiceCookie), SessionVersion: 1, FactorGeneration: 1, FullLoginAt: factor, PasswordVerifiedAt: factor, MFAVerifiedAt: &factor, ExpiresAt: now.Add(time.Hour)}}
	ownerAuth, err := auth.NewService(store)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	keys := &voiceKeys{values: map[string][]byte{}}
	logs := &bytes.Buffer{}
	mux := http.NewServeMux()
	slots := openai.NewAdmission(openai.MaxConcurrentTranscriptions)
	voiceAPI{auth: authAPI{service: ownerAuth, publicOrigin: voiceOrigin}, credentials: keys, openai: openai.NewClient(server.URL), slots: slots}.register(mux)
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{w: logs}, nil))
	return &voiceFixture{t: t, handler: requestLogging(logger, mux), keys: keys, logs: logs, upstream: server, slots: slots}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (f *voiceFixture) connectKey() {
	_, _ = f.keys.Put(context.Background(), auth.OwnerID, "openai", "default", []byte(voiceKey))
}

type audioPart struct{ name, fileName, contentType, data string }

func multipartBody(parts ...audioPart) (*bytes.Buffer, string) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	for _, part := range parts {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", `form-data; name="`+part.name+`"; filename="`+part.fileName+`"`)
		header.Set("Content-Type", part.contentType)
		w, _ := writer.CreatePart(header)
		_, _ = io.WriteString(w, part.data)
	}
	_ = writer.Close()
	return body, writer.FormDataContentType()
}

type voiceResponseRecorder struct{ *httptest.ResponseRecorder }

func (voiceResponseRecorder) SetReadDeadline(time.Time) error { return nil }

func (f *voiceFixture) upload(origin, credential string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodPost, voiceTranscriptPath, body)
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Origin", origin)
	switch {
	case credential == "cookie":
		request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: voiceCookie})
	case credential != "":
		request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: voiceCookie})
		request.Header.Set("Authorization", credential)
	}
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(voiceResponseRecorder{response}, request)
	return response
}

func (f *voiceFixture) send(parts ...audioPart) *httptest.ResponseRecorder {
	body, contentType := multipartBody(parts...)
	return f.upload(voiceOrigin, "cookie", body, contentType)
}

func webmPart(data string) audioPart {
	return audioPart{name: "audio", fileName: "voice.webm", contentType: "audio/webm;codecs=opus", data: data}
}

func errorCode(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	code, _ := apiError(response)
	return code
}

func apiError(response *httptest.ResponseRecorder) (code, message string) {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(response.Body.Bytes(), &body)
	return body.Error.Code, body.Error.Message
}

func postVoice(ctx context.Context, url string) (*http.Response, error) {
	body, contentType := multipartBody(webmPart(voiceAudio))
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url+voiceTranscriptPath, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("Origin", voiceOrigin)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: voiceCookie})
	return http.DefaultClient.Do(request)
}

func (f *voiceFixture) connect(origin, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPut, "/api/v1/integrations/openai", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", origin)
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: voiceCookie})
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(voiceResponseRecorder{response}, request)
	return response
}
