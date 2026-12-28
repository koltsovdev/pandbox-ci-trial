package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/observability"
	"github.com/koltsovdev/pandbox/internal/observability/feedopen"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type browserDiagnosticRepository struct{ auth.Repository }

func (browserDiagnosticRepository) WebSessionByTokenHash(context.Context, string, time.Time) (auth.WebSession, error) {
	return auth.WebSession{OwnerID: "owner", SessionVersion: 1, FullLoginAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (browserDiagnosticRepository) OwnerByID(context.Context, string) (auth.Owner, error) {
	return auth.Owner{ID: "owner", Username: "PRIVATE_ACCOUNT", SetupState: auth.SetupActive, SessionVersion: 1}, nil
}
func TestBrowserDiagnosticsProductionHandlerToGELF(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var logs bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager", DeploymentID: "fixture"}, &logs)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	service, _ := auth.NewService(browserDiagnosticRepository{})
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = service
	cfg.Logger = logger
	cfg.PublicOrigin = "http://example.com"
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	send := func(body string, cookie bool, origin, authorization string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://example.com/api/v1/diagnostics/codex-connection", strings.NewReader(`{"events":[`+body+`]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		if cookie {
			r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "PRIVATE_COOKIE"})
		}
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	valid := `{"runtime_incarnation":"dddddddd-dddd-dddd-dddd-dddddddddddd","recovery_reason":"predecessor_stop_unconfirmed","event":"connection_expired","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","stream_id":"bbbbbbbbbbbbbbbbbbbbbbbb","state":"unavailable","server_state":"connected","reason_code":"verification_stale","runtime_auth_revision":12836,"persisted_connection_revision":501,"credential_revision":1,"workspace_sequence":42,"sandbox_id":"cccccccccccccccccccccccc","fresh_for_ms":120000,"elapsed_ms":120001}`
	first := send(valid, true, "http://example.com", "")
	if first.Code != 204 {
		t.Fatalf("status=%d %s", first.Code, first.Body.String())
	}
	_ = receiver.SetReadDeadline(time.Now().Add(3 * time.Second))
	packet := make([]byte, 65536)
	n, _, err := receiver.ReadFromUDP(packet)
	if err != nil {
		t.Fatal(err)
	}
	raw := packet[:n]
	if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		raw, err = io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	var event map[string]any
	if json.Unmarshal(raw, &event) != nil {
		t.Fatal("invalid GELF")
	}
	for key, want := range map[string]any{"_runtime_incarnation": "dddddddd-dddd-dddd-dddd-dddddddddddd", "_recovery_reason": "predecessor_stop_unconfirmed", "_event": "codex_browser_observation", "_observation_origin": "untrusted_browser", "_owner_id": "owner", "_stream_id": "bbbbbbbbbbbbbbbbbbbbbbbb", "_runtime_auth_revision": float64(12836), "_persisted_connection_revision": float64(501), "_workspace_sequence": float64(42), "_sandbox_id": "cccccccccccccccccccccccc", "_request_id": first.Header().Get("X-Request-ID")} {
		if event[key] != want {
			t.Fatalf("lost %s: %v", key, event[key])
		}
	}
	var exported bytes.Buffer
	for _, fields := range []map[string]any{
		{"event": "auth_transition", "auth_transition_id": float64(7), "auth_generation": float64(3), "auth_challenge_id": float64(2), "auth_decision": "deferred"},
		{"event": "history_settled", "sandbox_id": "cccccccccccccccccccccccc", "conversation_id": "bbbbbbbbbbbbbbbbbbbbbbbb",
			"history_posts": float64(3), "history_pages": float64(1), "history_older": false, "history_fills": false,
			"history_before": float64(12), "history_floor": float64(11), "history_button": false,
			"history_first_continuation": true, "history_reason": "no_older"},
		{"event": "action_request", "outcome": "sent"},
		{"event": "creation_accepted", "outcome": "accepted", "acceptance_source": "workspace", "sandbox_id": "cccccccccccccccccccccccc"},
		{"event": "action_result", "outcome": "canceled", "cancellation_reason": "workspace_accepted"},
		{"event": "action_result", "outcome": "accepted", "http_status": float64(202), "acceptance_source": "http", "http_request_id": "eeeeeeeeeeeeeeeeeeeeeeee"},
		{"event": "action_result", "outcome": "timeout", "cancellation_reason": "request_timeout"},
		{"event": "action_result", "outcome": "transport_error"},
	} {
		fields["browser_id"] = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		fields["operation_id"] = "initial-aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		fields["endpoint_category"] = "sandbox_creation"
		fields["elapsed_ms"] = float64(12)
		body, _ := json.Marshal(fields)
		if response := send(string(body), true, "http://example.com", ""); response.Code != 204 {
			t.Fatalf("creation diagnostic status=%d", response.Code)
		}
		_ = receiver.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			n, _, err := receiver.ReadFromUDP(packet)
			if err != nil {
				t.Fatal(err)
			}
			serialized := packet[:n]
			if len(serialized) > 2 && serialized[0] == 0x1f && serialized[1] == 0x8b {
				reader, err := gzip.NewReader(bytes.NewReader(serialized))
				if err != nil {
					t.Fatal(err)
				}
				serialized, err = io.ReadAll(reader)
				_ = reader.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			exported.Write(serialized)
			var output map[string]any
			if err := json.Unmarshal(serialized, &output); err != nil {
				t.Fatal(err)
			}
			if output["_event"] != "codex_browser_observation" {
				continue
			}
			for key, want := range fields {
				if key == "event" {
					key = "client_event"
				}
				if output["_"+key] != want {
					t.Fatalf("lost %s: got %v want %v", key, output["_"+key], want)
				}
			}
			break
		}
	}
	// An unavailable/closed exporter must not alter the authenticated endpoint.
	exporter.Close()
	start := time.Now()
	if send(valid, true, "http://example.com", "").Code != 204 || time.Since(start) > time.Second {
		t.Fatal("diagnostic exporter delayed or changed HTTP outcome")
	}
	for _, test := range []struct {
		body                  string
		cookie                bool
		origin, authorization string
		status                int
	}{
		{valid, false, "http://example.com", "", 401}, {valid, true, "http://evil.invalid", "", 403}, {valid, true, "http://example.com", "Bearer PRIVATE_TOKEN", 400},
		{`{"event":"connection_expired","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","owner_id":"PRIVATE_OWNER"}`, true, "http://example.com", "", 400},
		{`{"event":"creation_accepted","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","prompt":"PRIVATE_PROMPT"}`, true, "http://example.com", "", 400},
		{`{"event":"action_result","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","error_message":"PRIVATE_EXCEPTION"}`, true, "http://example.com", "", 400},
		{strings.Repeat(" ", 16385) + valid, true, "http://example.com", "", 413}, {valid + " broken", true, "http://example.com", "", 400},
	} {
		if got := send(test.body, test.cookie, test.origin, test.authorization).Code; got != test.status {
			t.Fatalf("negative status=%d want=%d", got, test.status)
		}
	}
	untrusted := `{"event":"connection_expired","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","state":"PRIVATE_STATE","reason_code":"PRIVATE_REASON","error_code":"PRIVATE_ERROR","sandbox_id":"PRIVATE_SANDBOX","operation_id":"initial-PRIVATE_OPERATION","acceptance_source":"PRIVATE_SOURCE","cancellation_reason":"PRIVATE_CANCEL"}`
	if send(untrusted, true, "http://example.com", "").Code != 204 {
		t.Fatal("safe metadata could not be normalized")
	}
	limited := false
	for range 125 {
		if send(valid, true, "http://example.com", "").Code == 429 {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("ingestion rate unbounded")
	}
	for _, secret := range []string{"PRIVATE_ACCOUNT", "PRIVATE_COOKIE", "PRIVATE_TOKEN", "PRIVATE_OWNER", "PRIVATE_STATE", "PRIVATE_REASON", "PRIVATE_ERROR", "PRIVATE_SANDBOX", "PRIVATE_OPERATION", "PRIVATE_SOURCE", "PRIVATE_CANCEL", "PRIVATE_PROMPT", "PRIVATE_EXCEPTION"} {
		if strings.Contains(logs.String(), secret) || strings.Contains(string(raw), secret) || strings.Contains(exported.String(), secret) {
			t.Fatalf("leaked %s", secret)
		}
	}
}

// A feed history counter outside 0 through 2^53-1 is logged as 0 and never
// rejects its batch: the connection event sent with it is still logged.
func TestBrowserHistoryCountersOutOfRangeKeepTheBatch(t *testing.T) {
	var logs bytes.Buffer
	service, _ := auth.NewService(browserDiagnosticRepository{})
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = service
	cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	cfg.PublicOrigin = "http://example.com"
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"events":[{"event":"connection_expired","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","history_pages":5},` +
		`{"event":"history_settled","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","history_pages":-1,` +
		`"history_posts":9007199254740992,"history_before":9007199254740991,"history_floor":0}]}`
	request := httptest.NewRequest("POST", "http://example.com/api/v1/diagnostics/codex-connection", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://example.com")
	request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "cookie"})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("status=%d %s", response.Code, response.Body.String())
	}
	records := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["event"] == "codex_browser_observation" {
			event, _ := record["client_event"].(string)
			records[event] = record
		}
	}
	connection, history := records["connection_expired"], records["history_settled"]
	if connection == nil || history == nil {
		t.Fatalf("lost an event of the batch: %v", records)
	}
	if _, ok := connection["history_pages"]; ok {
		t.Errorf("a connection event logged feed history: %v", connection)
	}
	for key, want := range map[string]float64{"history_pages": 0, "history_posts": 0, "history_before": 1<<53 - 1, "history_floor": 0} {
		if history[key] != want {
			t.Errorf("%s=%v, want %v", key, history[key], want)
		}
	}
}

type recordedFeedOpens struct {
	batches []feedopen.Batch
	groups  []string
}

func (r *recordedFeedOpens) RecordHTTP(group string, _ int, _, _ time.Duration, _ int64) {
	r.groups = append(r.groups, group)
}

func (r *recordedFeedOpens) Record(batch feedopen.Batch) { r.batches = append(r.batches, batch) }

// Feed opening timing is off without a sink: auth/me does not offer it and
// every sample is discarded. With a sink only the checked samples of the
// traffic record reach it. Neither way logs them or costs the batch its
// connection events.
func TestBrowserFeedOpensReachOnlyAConfiguredSink(t *testing.T) {
	for _, sink := range []*recordedFeedOpens{nil, {}} {
		var logs bytes.Buffer
		service, _ := auth.NewService(browserDiagnosticRepository{})
		cfg := readyHandlerConfig(NewReadiness(), "")
		cfg.Auth = service
		cfg.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
		cfg.PublicOrigin = "http://example.com"
		if sink != nil {
			cfg.FeedOpens = sink
		}
		handler, err := NewHandler(cfg)
		if err != nil {
			t.Fatal(err)
		}
		send := func(method, path, body string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(method, "http://example.com"+path, strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Origin", "http://example.com")
			request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "cookie"})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		me := send("GET", "/api/v1/auth/me", "")
		var reply map[string]any
		_ = json.Unmarshal(me.Body.Bytes(), &reply)
		if _, offered := reply["diagnostics"]; me.Code != http.StatusOK || offered != (sink != nil) ||
			(sink != nil && !reflect.DeepEqual(reply["diagnostics"], map[string]any{"feed_open_timing": true})) {
			t.Fatalf("sink=%v auth/me=%d %s", sink != nil, me.Code, me.Body.String())
		}
		body := `{"events":[{"event":"connection_expired","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",` +
			`"feed_opens":[{"entry":"sidebar","outcome":"shown","elapsed_ms":5}]},` +
			`{"event":"browser_traffic_stats","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","traffic":{"visible_ms":1},` +
			`"performance":[{"group":"limits","outcome":"2xx","total_ms":2990},{"group":"PRIVATE","outcome":"2xx","total_ms":1}],` +
			`"feed_opens_completed":3,"feed_opens_dropped":1.5,"feed_opens":[` +
			`{"entry":"sidebar","outcome":"shown","elapsed_ms":900,"history_ms":600},` +
			`{"entry":"sidebar","outcome":"shown","elapsed_ms":-5},"PRIVATE_SAMPLE"]}]}`
		if response := send("POST", "/api/v1/diagnostics/codex-connection", body); response.Code != http.StatusNoContent {
			t.Fatalf("sink=%v status=%d %s", sink != nil, response.Code, response.Body.String())
		}
		if !strings.Contains(logs.String(), `"client_event":"connection_expired"`) ||
			strings.Contains(logs.String(), "feed_") || strings.Contains(logs.String(), "PRIVATE") {
			t.Fatalf("sink=%v logs=%s", sink != nil, logs.String())
		}
		if sink == nil {
			continue
		}
		if !reflect.DeepEqual(sink.groups, []string{"auth", "diagnostics"}) {
			t.Fatal(sink.groups)
		}
		total := int64(2990)
		want := []feedopen.Batch{{Browser: []feedopen.BrowserSample{{Group: "limits", Outcome: "2xx", Total: &total}}, Completed: 3, Samples: []feedopen.Sample{
			{Entry: "sidebar", Outcome: "shown", ElapsedMS: 900, ConversationMS: -1, HistoryRequestMS: -1, HistoryMS: 600}}}}
		if !reflect.DeepEqual(sink.batches, want) {
			t.Fatalf("batches=%+v", sink.batches)
		}
	}
}

func TestWorkspaceDiagnosticMetadataPreservesPayload(t *testing.T) {
	payload := []byte(`{"type":"resource.upsert","kind":"integrations","sequence":7,"cursor":"cursor","data":{"codex_connection":{"state":"unavailable","revision":99,"runtime_revision":88,"credential_revision":1}}}`)
	out := observeWorkspaceFrame(httptest.NewRequest("GET", "/v1/workspace/stream", nil), payload, "aaaaaaaaaaaaaaaaaaaaaaaa", "owner")
	var before, after map[string]json.RawMessage
	_ = json.Unmarshal(payload, &before)
	_ = json.Unmarshal(out, &after)
	if _, ok := after["diagnostic_stream_id"]; !ok {
		t.Fatal("missing stream correlation")
	}
	delete(after, "diagnostic_stream_id")
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if !bytes.Equal(a, b) {
		t.Fatal("business frame changed")
	}
}

func TestBrowserDiagnosticFallbackRequiresSameScheme(t *testing.T) {
	service, _ := auth.NewService(browserDiagnosticRepository{})
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Auth = service
	handler, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{"https://example.com", "http://evil.invalid", ""} {
		request := httptest.NewRequest("POST", "http://example.com/api/v1/diagnostics/codex-connection", strings.NewReader("{}"))
		request.Header.Set("Origin", origin)
		request.Header.Set("Content-Type", "application/json")
		request.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "cookie"})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != 403 {
			t.Fatalf("accepted cross-origin diagnostics: %s", origin)
		}
	}
}
