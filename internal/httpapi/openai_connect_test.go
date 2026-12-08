package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/credentials"
)

func TestOpenAIConnectCheckOutcomes(t *testing.T) {
	for _, test := range []struct {
		upstream    int
		status      int
		code, check string
		saved       bool
	}{
		{upstream: 200, status: 200, check: "verified", saved: true},
		{upstream: 403, status: 200, check: "restricted", saved: true},
		{upstream: 401, status: 400, code: "openai_key_rejected"},
		{upstream: 500, status: 503, code: "openai_check_unavailable"},
		{upstream: 0, status: 503, code: "openai_check_unavailable"},
	} {
		f := newVoiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer "+voiceKey {
				t.Errorf("check request %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
			}
			w.WriteHeader(test.upstream)
		})
		if test.upstream == 0 {
			f.upstream.Close()
		}
		response := f.connect(voiceOrigin, `{"key":"`+voiceKey+`"}`)
		var body struct {
			Connected bool   `json:"connected"`
			Check     string `json:"check"`
		}
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		_, err := f.keys.Get(context.Background(), auth.OwnerID, "openai", "default")
		if response.Code != test.status || errorCode(t, response) != test.code || body.Check != test.check || (err == nil) != test.saved {
			t.Errorf("OpenAI %d: %d %s saved=%v", test.upstream, response.Code, response.Body, err == nil)
		}
		if strings.Contains(response.Body.String(), voiceKey) || strings.Contains(f.logs.String(), voiceKey) {
			t.Errorf("OpenAI %d: key leaked into response or logs", test.upstream)
		}
	}
}

func TestOpenAIConnectRejectsMalformedKeysAndForeignOrigins(t *testing.T) {
	f := newVoiceFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("malformed key reached OpenAI") })
	for _, key := range []string{"", "sk key", "sk-key\\n", strings.Repeat("k", 5000)} {
		response := f.connect(voiceOrigin, `{"key":"`+key+`"}`)
		if response.Code != http.StatusBadRequest || errorCode(t, response) != "invalid_openai_key" {
			t.Errorf("key %q: %d %s", key, response.Code, response.Body)
		}
	}
	if response := f.connect("https://evil.example", `{"key":"`+voiceKey+`"}`); response.Code != http.StatusForbidden {
		t.Errorf("foreign origin: %d", response.Code)
	}
	if _, err := f.keys.Get(context.Background(), auth.OwnerID, "openai", "default"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatal("rejected request saved a key")
	}
}
