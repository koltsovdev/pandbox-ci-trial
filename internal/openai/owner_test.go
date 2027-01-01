package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type ownerKeys struct {
	key   []byte
	err   error
	reads []string
}

func (k *ownerKeys) Get(_ context.Context, ownerID, kind, name string) ([]byte, error) {
	k.reads = append(k.reads, ownerID+"/"+kind+"/"+name)
	return k.key, k.err
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOwnerTranscriberReadsTheOwnersOpenAIConnection(t *testing.T) {
	for name, test := range map[string]struct {
		err       error
		connected bool
		failure   error
	}{
		"connected":   {connected: true},
		"not saved":   {err: credentials.ErrNotFound},
		"unavailable": {err: errors.New("vault sealed"), failure: ErrKeyUnavailable},
	} {
		keys := &ownerKeys{key: []byte("sk-owner"), err: test.err}
		connected, err := OwnerTranscriber{Keys: keys}.Connected(context.Background(), "owner")
		if connected != test.connected || !errors.Is(err, test.failure) || (test.failure == nil) != (err == nil) ||
			len(keys.reads) != 1 || keys.reads[0] != "owner/openai/default" {
			t.Fatalf("%s: connected=%v err=%v reads=%v", name, connected, err, keys.reads)
		}
	}
}

func TestOwnerTranscriberSendsTheOwnersKeyUnderTheSharedSlot(t *testing.T) {
	admission := NewAdmission(MaxConcurrentTranscriptions)
	var auth string
	start := time.Now()
	client := &Client{baseURL: "https://openai.test", http: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		auth = r.Header.Get("Authorization")
		deadline, ok := r.Context().Deadline()
		if !ok || deadline.Before(start.Add(180*time.Second)) || deadline.After(time.Now().Add(180*time.Second)) {
			t.Errorf("unexpected OpenAI deadline: %v", deadline)
		}
		if admission.TryAcquire("owner") {
			t.Error("the owner's slot was free during the call")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"text":"hello"}`)), Header: http.Header{}}, nil
	})}}
	transcriber := OwnerTranscriber{Client: client, Keys: &ownerKeys{key: []byte("sk-owner")}, Admission: admission}
	transcript, err := transcriber.Transcribe(context.Background(), "owner", Audio{Data: []byte("a"), ContentType: "audio/ogg", FileName: "voice.ogg"})
	if err != nil || transcript.Text != "hello" || auth != "Bearer sk-owner" || !admission.TryAcquire("owner") {
		t.Fatalf("transcript=%+v err=%v auth=%q, or the slot was not released", transcript, err, auth)
	}
}

func TestOwnerTranscriberWaitsForTheOwnersSlotThenReportsBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		admission := NewAdmission(MaxConcurrentTranscriptions)
		admission.TryAcquire("owner")
		keys := &ownerKeys{key: []byte("sk-owner")}
		started := time.Now()
		_, err := OwnerTranscriber{Keys: keys, Admission: admission}.Transcribe(context.Background(), "owner", Audio{})
		if !errors.Is(err, ErrBusy) || time.Since(started) != AdmissionWait || len(keys.reads) != 0 {
			t.Fatalf("err=%v waited=%v reads=%v", err, time.Since(started), keys.reads)
		}
	})
}

func TestOwnerTranscriberDoesNotCallOpenAIWithoutAKey(t *testing.T) {
	admission := NewAdmission(MaxConcurrentTranscriptions)
	client := &Client{baseURL: "https://openai.test", http: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("OpenAI was called without a key")
		return nil, errors.New("unexpected")
	})}}
	_, err := OwnerTranscriber{Client: client, Keys: &ownerKeys{err: credentials.ErrNotFound}, Admission: admission}.
		Transcribe(context.Background(), "owner", Audio{})
	if !errors.Is(err, ErrNotConnected) || !admission.TryAcquire("owner") {
		t.Fatalf("err=%v, or the slot was not released", err)
	}
}
