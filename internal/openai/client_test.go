package openai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckKeyOutcomes(t *testing.T) {
	for _, test := range []struct {
		status int
		check  KeyCheck
		err    error
	}{
		{status: 200, check: KeyVerified},
		{status: 401, err: ErrKeyRejected},
		{status: 403, check: KeyRestricted},
		{status: 429, err: ErrCheckUnavailable},
		{status: 500, err: ErrCheckUnavailable},
		{status: 503, err: ErrCheckUnavailable},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-owner" {
				t.Errorf("check request = %s %s auth=%q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			}
			w.WriteHeader(test.status)
			_, _ = io.WriteString(w, `{"error":{"message":"upstream detail sk-owner"}}`)
		}))
		check, err := NewClient(server.URL).CheckKey(context.Background(), "sk-owner")
		server.Close()
		if check != test.check || (test.err == nil) != (err == nil) || (test.err != nil && !errors.Is(err, test.err)) {
			t.Errorf("HTTP %d: check=%q err=%v", test.status, check, err)
		}
		if err != nil && strings.Contains(err.Error(), "sk-owner") {
			t.Errorf("HTTP %d: error exposes the key or upstream body: %v", test.status, err)
		}
	}
}

func TestCheckKeyNetworkFailureIsNotARejection(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	_, err := NewClient(url).CheckKey(context.Background(), "sk-owner")
	if !errors.Is(err, ErrCheckUnavailable) || errors.Is(err, ErrKeyRejected) {
		t.Fatalf("network failure = %v", err)
	}
	if _, err := NewClient(url).CheckKey(context.Background(), "sk with space"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("malformed key = %v", err)
	}
}
