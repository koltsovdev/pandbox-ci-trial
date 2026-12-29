package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTranscribeSendsFixedModelAndOwnerKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer sk-owner" {
			t.Errorf("request = %s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatal(err)
		}
		if got := r.MultipartForm.Value["model"]; len(got) != 1 || got[0] != "gpt-transcribe" {
			t.Errorf("model = %v", got)
		}
		if got := r.MultipartForm.Value["response_format"]; len(got) != 1 || got[0] != "json" {
			t.Errorf("response_format = %v", got)
		}
		if _, ok := r.MultipartForm.Value["language"]; ok {
			t.Error("language must be detected automatically")
		}
		files := r.MultipartForm.File["file"]
		if len(files) != 1 || files[0].Filename != "audio.webm" || files[0].Header.Get("Content-Type") != "audio/webm" {
			t.Fatalf("file = %+v", files)
		}
		file, _ := files[0].Open()
		data, _ := io.ReadAll(file)
		if string(data) != "opus-bytes" {
			t.Errorf("audio = %q", data)
		}
		w.Header().Set("X-Request-Id", "req_123")
		_, _ = io.WriteString(w, `{"text":"Hello ø, world","usage":{"type":"duration"}}`)
	}))
	defer server.Close()
	transcript, err := NewClient(server.URL).Transcribe(context.Background(), "sk-owner", Audio{Data: []byte("opus-bytes"), ContentType: "audio/webm", FileName: "audio.webm"})
	if err != nil || transcript.Text != "Hello ø, world" || transcript.RequestID != "req_123" || transcript.Status != 200 {
		t.Fatalf("transcript = %+v, %v", transcript, err)
	}
}

func TestTranscribeClassifiesFailuresWithoutUpstreamBody(t *testing.T) {
	for _, test := range []struct {
		status  int
		body    string
		outcome Outcome
	}{
		{401, `{"error":{"code":"invalid_api_key"}}`, OutcomeKeyRejected},
		{403, `{"error":{"code":"unsupported_country_region_territory"}}`, OutcomePermissionDenied},
		{429, `{"error":{"code":"rate_limit_exceeded","type":"requests"}}`, OutcomeRateLimited},
		{429, `{"error":{"code":"insufficient_quota","type":"insufficient_quota"}}`, OutcomeQuotaExceeded},
		{413, `{}`, OutcomeAudioTooLarge},
		{500, `upstream secret detail`, OutcomeUnavailable},
		{400, `{"error":{"message":"secret detail"}}`, OutcomeFailed},
		{200, `not json`, OutcomeFailed},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, test.body)
		}))
		_, err := NewClient(server.URL).Transcribe(context.Background(), "sk-owner", Audio{Data: []byte("a"), ContentType: "audio/mp4", FileName: "audio.mp4"})
		server.Close()
		var failure *Error
		if !errors.As(err, &failure) || failure.Outcome != test.outcome || failure.Status != test.status {
			t.Errorf("HTTP %d %s: %v", test.status, test.body, err)
			continue
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "sk-owner") {
			t.Errorf("error exposes upstream body or key: %v", err)
		}
	}
}

func TestTranscribeTimeoutIsNotRetried(t *testing.T) {
	var requests atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := NewClient(server.URL).Transcribe(ctx, "sk-owner", Audio{Data: []byte("a"), ContentType: "audio/webm", FileName: "audio.webm"})
	var failure *Error
	if !errors.As(err, &failure) || failure.Outcome != OutcomeTimeout {
		t.Fatalf("timeout = %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := requests.Load(); got != 1 {
		t.Fatalf("OpenAI received %d requests, want exactly one", got)
	}
}

func TestTranscribeCancellationAbortsTheUpstreamRequest(t *testing.T) {
	started, aborted := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server notices a disconnect only after the body is consumed.
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		close(aborted)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := NewClient(server.URL).Transcribe(ctx, "sk-owner", Audio{Data: []byte("a"), ContentType: "audio/webm", FileName: "audio.webm"})
		result <- err
	}()
	<-started
	cancel()
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not abort the OpenAI request")
	}
	var failure *Error
	if err := <-result; !errors.As(err, &failure) || failure.Outcome != OutcomeCanceled {
		t.Fatalf("canceled = %v", err)
	}
}

func TestTranscribeNeverFollowsRedirectsWithTheKey(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
	}))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	_, err := NewClient(server.URL).Transcribe(context.Background(), "sk-owner", Audio{Data: []byte("a"), ContentType: "audio/webm", FileName: "audio.webm"})
	if err == nil || leaked.Load() {
		t.Fatalf("redirect followed: err=%v leaked=%v", err, leaked.Load())
	}
}
