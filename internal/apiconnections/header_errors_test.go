package apiconnections

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// rejectingHTTP returns a client whose upstream must never be called and
// whose diagnostic log is captured.
func rejectingHTTP(t *testing.T) (HTTP, Connection, *bytes.Buffer) {
	t.Helper()
	client, connection := privateAPIHTTP(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a rejected request reached the upstream")
	})
	logs := &bytes.Buffer{}
	client.Logger = slog.New(slog.NewJSONHandler(logs, nil))
	return client, connection, logs
}

func assertNoSecret(t *testing.T, response Response, logs *bytes.Buffer, secrets ...string) {
	t.Helper()
	encoded, _ := json.Marshal(response)
	for _, secret := range append(secrets, apiTestCredentialPrefix) {
		if bytes.Contains(encoded, []byte(secret)) || bytes.Contains(response.Body, []byte(secret)) || bytes.Contains(logs.Bytes(), []byte(secret)) {
			t.Fatalf("%q was echoed in the response or the log", secret)
		}
	}
}

const apiTestCredentialPrefix = "secret-" + "canary-1235"

func TestUnencodedBasicAuthorizationGetsItsOwnReasonAndHint(t *testing.T) {
	client, connection, logs := rejectingHTTP(t)
	// The Sandbox socket trims "Basic " to "Basic", so the bare scheme arrives here.
	for _, value := range []string{"Basic {{TOKEN}}", "basic {{TOKEN}}:token", "Basic " + base64.StdEncoding.EncodeToString([]byte("{{TOKEN}}")), "Basic", "bAsIc", "Basic ", " Basic "} {
		response := client.Do(t.Context(), RequestIdentity{RequestID: "basic"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "GET", Target: "/search", Headers: http.Header{"Authorization": {value}}})
		if response.Status != http.StatusBadRequest || response.Reason != ReasonInvalidBasicAuth || response.Outcome != "not_dispatched" || response.Headers.Get("X-Pandbox-Error") != ReasonInvalidBasicAuth {
			t.Fatalf("%q: %d %s %s", value, response.Status, response.Reason, response.Outcome)
		}
		body := string(response.Body)
		if !strings.HasPrefix(body, ReasonInvalidBasicAuth+"\n") || !strings.Contains(body, "base64(user:password)") || !strings.Contains(body, "curl -u '{{TOKEN}}:password'") {
			t.Fatalf("%q: hint missing: %q", value, body)
		}
		assertNoSecret(t, response, logs)
	}
	if !strings.Contains(logs.String(), `"reason_code":"invalid_basic_auth"`) {
		t.Fatal("the reason code is not logged")
	}
}

func TestInvalidHeadersNameTheHeaderWithoutItsValue(t *testing.T) {
	client, connection, logs := rejectingHTTP(t)
	const value = "header-value-canary"
	for _, entry := range []struct {
		headers http.Header
		name    string
	}{
		{http.Header{"x-api-key": {value + "\r\nInjected: 1"}}, "X-Api-Key"},
		{http.Header{"Authorization": {"Bearer {{TOKEN}}", "Bearer " + value}}, "Authorization"},
		{http.Header{"Host": {"{{TOKEN}}." + value}}, "Host"},
		{http.Header{"X-Key": {"{{TOKEN}" + value}}, "X-Key"},
		{http.Header{"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte("{{TOKEN:"+value))}}, "Authorization"},
		{http.Header{"Bad Name " + value: {"x"}}, "A header name is not a valid HTTP field name."},
	} {
		response := client.Do(t.Context(), RequestIdentity{RequestID: "headers"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "GET", Target: "/search", Headers: entry.headers})
		if response.Status != http.StatusBadRequest || response.Reason != ReasonInvalidHeaders || response.Outcome != "not_dispatched" {
			t.Fatalf("%v: %d %s", entry.headers, response.Status, response.Reason)
		}
		body := string(response.Body)
		if !strings.HasPrefix(body, ReasonInvalidHeaders+"\n") || !strings.Contains(body, entry.name) {
			t.Fatalf("%v: header not named: %q", entry.headers, body)
		}
		assertNoSecret(t, response, logs, value)
	}
}

func TestTokenMarkerOutsideHeadersHintsAtTheHeaderForms(t *testing.T) {
	client, connection, logs := rejectingHTTP(t)
	response := client.Do(t.Context(), RequestIdentity{RequestID: "marker"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "GET", Target: "/search?token={{TOKEN}}"})
	body := string(response.Body)
	if response.Reason != ReasonTokenMarkerOutsideHeaders || !strings.HasPrefix(body, ReasonTokenMarkerOutsideHeaders+"\n") ||
		!strings.Contains(body, "only in request headers") || !strings.Contains(body, "Authorization: Bearer {{TOKEN}}") || !strings.Contains(body, "-u '{{TOKEN}}:password'") {
		t.Fatalf("hint missing: %s %q", response.Reason, body)
	}
	assertNoSecret(t, response, logs)
}

func TestBasicSchemeInAnyCaseStillSubstitutesTheMarker(t *testing.T) {
	calls := 0
	client, connection := privateAPIHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if user, password, ok := r.BasicAuth(); !ok || user != apiTestCredentialPrefix+"-$()-{{TOKEN}}" || password != "token" {
			t.Error("Basic credentials were not substituted")
		}
	})
	credentials := base64.StdEncoding.EncodeToString([]byte("{{TOKEN}}:token"))
	for _, value := range []string{"bAsIc " + credentials, " Basic " + credentials + " "} {
		response := client.Do(t.Context(), RequestIdentity{RequestID: "basic-case"}, []string{connection.ID}, Request{ConnectionID: connection.ID, Method: "GET", Target: "/search", Headers: http.Header{"Authorization": {value}}})
		if response.Status != http.StatusOK {
			t.Fatalf("%d %s", response.Status, response.Reason)
		}
	}
	if calls != 2 {
		t.Fatal("valid Basic requests were not dispatched", calls)
	}
}
