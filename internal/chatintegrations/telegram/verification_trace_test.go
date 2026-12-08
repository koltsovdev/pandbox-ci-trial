package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestVerificationSnapshotIgnoresLateCallbacks(t *testing.T) {
	_, trace := startVerificationTrace(t.Context())
	hooks := trace.hooks()
	hooks.ConnectStart("tcp", "192.0.2.15:443")

	start := make(chan struct{})
	var work sync.WaitGroup
	for range 8 {
		work.Go(func() {
			<-start
			for range 8 {
				hooks.ConnectStart("tcp", "[2001:db8::15]:443")
				hooks.ConnectDone("tcp", "[2001:db8::15]:443", context.Canceled)
			}
		})
	}
	close(start)
	snapshot := trace.snapshot()
	work.Wait()
	hooks.ConnectDone("tcp", "192.0.2.15:443", nil)
	if got := trace.snapshot(); got != snapshot || got.dials[familyV4].completed != 0 {
		t.Fatal("snapshot changed after verification finished")
	}
}

func TestVerificationTraceIdentifiesLatestConnectionAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, trace := startVerificationTrace(t.Context())
		hooks := trace.hooks()
		hooks.GetConn("")
		hooks.ConnectStart("tcp", "192.0.2.15:443")
		hooks.GotConn(httptrace.GotConnInfo{Reused: true})
		hooks.WroteRequest(httptrace.WroteRequestInfo{Err: context.Canceled})
		time.Sleep(time.Millisecond)
		hooks.GetConn("")
		hooks.DNSStart(httptrace.DNSStartInfo{})
		hooks.ConnectDone("tcp", "192.0.2.15:443", context.Canceled)
		snapshot := trace.snapshot()
		if phase := snapshot.failurePhase(0); phase != "dns" || snapshot.gotConn.seen || snapshot.wrote.seen {
			t.Fatalf("latest connection attempt classified as %s", phase)
		}
	})
}

func TestVerificationTransportReusesConnectionBetweenMethods(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + botToken + "/getMe":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"is_bot":true,"username":"fixture"}}`))
		case "/bot" + botToken + "/getWebhookInfo":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	service := New(Dependencies{HTTPTransport: server.Client().Transport})
	api := service.newClient(botToken)
	api.origin = server.URL
	_, err := verifyBot(t.Context(), api)
	var failure ConfigureFailure
	if !errors.As(err, &failure) || failure.Stage != getWebhookInfoStage || failure.UpstreamStatus != http.StatusBadGateway {
		t.Fatalf("wrong verification result: %v", err)
	}
	s := failure.trace
	if s == nil || !s.proxyObserved || s.proxyUsed || !s.gotConn.seen || !s.reused || !s.firstByte.seen || s.tls.start.seen {
		t.Fatal("expected the webhook check to reuse the direct connection from getMe")
	}
}

func TestVerificationTransportReusesConnectionFromDelivery(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + botToken + "/sendMessage":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"chat":{"id":7}}}`))
		case "/bot" + botToken + "/getMe":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	service := New(Dependencies{HTTPTransport: server.Client().Transport})
	delivery := service.newClient(botToken)
	delivery.origin = server.URL
	if _, err := delivery.send(t.Context(), sendMessage{ChatID: 7}); err != nil {
		t.Fatal(err)
	}

	verification := service.newClient(botToken)
	verification.origin = server.URL
	_, err := verifyBot(t.Context(), verification)
	var failure ConfigureFailure
	if !errors.As(err, &failure) || failure.Stage != getMeStage || failure.UpstreamStatus != http.StatusBadGateway {
		t.Fatalf("wrong verification result: %v", err)
	}
	trace := failure.trace
	if trace == nil || !trace.gotConn.seen || !trace.reused || trace.tls.start.seen || !trace.proxyObserved || trace.proxyUsed {
		t.Fatal("expected getMe to observe the direct connection reused from delivery")
	}
}

func TestTelegramDeliveryHasNoVerificationTrace(t *testing.T) {
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		if httptrace.ContextClientTrace(req.Context()) != nil || req.Context().Value(verificationTraceKey{}) != nil {
			t.Fatal("delivery request carried the verification trace")
		}
		return botOK(message{ID: 1, Chat: chat{ID: 7}})
	})
	api := New(Dependencies{HTTPTransport: transport}).newClient(botToken)
	if _, err := api.send(t.Context(), sendMessage{ChatID: 7}); err != nil {
		t.Fatal(err)
	}
}
