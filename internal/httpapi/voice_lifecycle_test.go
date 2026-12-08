package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestVoiceTranscriptionAdmitsOnePerOwnerWithoutQueue(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f := newVoiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(started) })
		<-release
		_, _ = io.WriteString(w, `{"text":"first"}`)
	})
	f.connectKey()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- f.send(webmPart(voiceAudio)) }()
	<-started
	second := f.send(webmPart(voiceAudio))
	close(release)
	if second.Code != http.StatusTooManyRequests || errorCode(t, second) != "transcription_busy" {
		t.Fatalf("second concurrent transcription: %d %s", second.Code, second.Body)
	}
	if response := <-first; response.Code != http.StatusOK {
		t.Fatalf("first transcription: %d %s", response.Code, response.Body)
	}
	if response := f.send(webmPart(voiceAudio)); response.Code != http.StatusOK {
		t.Fatalf("slot was not released: %d %s", response.Code, response.Body)
	}
}

func TestVoiceSlotsEnforceTheGlobalLimit(t *testing.T) {
	slots := newVoiceSlots(2)
	if !slots.acquire("a") || slots.acquire("a") || !slots.acquire("b") || slots.acquire("c") {
		t.Fatal("per-owner or global limit not enforced")
	}
	slots.release("a")
	if !slots.acquire("c") {
		t.Fatal("released slot not reusable")
	}
}

func TestVoiceTranscriptionCancelsOpenAIOnClientAbortAndShutdown(t *testing.T) {
	for _, mode := range []string{"client_abort", "manager_shutdown"} {
		started, aborted := make(chan struct{}), make(chan struct{})
		f := newVoiceFixture(t, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			<-r.Context().Done()
			close(aborted)
		})
		f.connectKey()
		lifecycle, stop := context.WithCancel(context.Background())
		server := httptest.NewServer(withLifecycleContext(lifecycle, f.handler))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if response, err := postVoice(ctx, server.URL); err == nil {
				response.Body.Close()
			}
		}()
		<-started
		if mode == "client_abort" {
			cancel()
		} else {
			stop()
		}
		select {
		case <-aborted:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not cancel the OpenAI request", mode)
		}
		cancel()
		stop()
		<-done
		server.Close()
	}
}
