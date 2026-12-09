package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	traceV4 = "192.0.2.15:443"
	traceV6 = "[2001:db8::15]:443"
)

func TestTelegramConfigureTimeoutTrace(t *testing.T) {
	for _, tc := range []struct {
		name, method, phase string
		fire                func(*httptrace.ClientTrace)
		fields              map[string]any
		absent              []string
	}{
		{
			name: "slow DNS", method: "getMe", phase: "dns",
			fire: func(trace *httptrace.ClientTrace) {
				time.Sleep(5 * time.Millisecond)
				trace.DNSStart(httptrace.DNSStartInfo{Host: telegramTestData})
			},
			fields: map[string]any{"dns_start_ms": 5.0},
			absent: []string{"dns_done_ms", "connect_v4_started", "connect_v6_started"},
		},
		{
			name: "IPv4 connect blackhole", method: "getMe", phase: "connect",
			fire: func(trace *httptrace.ClientTrace) {
				completeTelegramDNS(trace)
				trace.ConnectStart("tcp", traceV4)
			},
			fields: map[string]any{"dns_done_ms": 20.0, "dns_v4_count": 1.0, "dns_v6_count": 1.0,
				"dns_result": "ok", "connect_v4_first_start_ms": 20.0, "connect_v4_started": 1.0, "connect_v4_completed": 0.0},
			absent: []string{"connect_v4_last_done_ms", "connect_v6_started", "tls_start_ms"},
		},
		{
			name: "IPv6 connect blackhole after IPv4 fallback", method: "getMe", phase: "connect",
			fire: func(trace *httptrace.ClientTrace) {
				completeTelegramDNS(trace)
				trace.ConnectStart("tcp", traceV4)
				time.Sleep(20 * time.Millisecond)
				trace.ConnectStart("tcp", traceV6)
				time.Sleep(20 * time.Millisecond)
				trace.ConnectDone("tcp", traceV4, fmt.Errorf("%s: %w", telegramTestData, context.DeadlineExceeded))
			},
			fields: map[string]any{"connect_v4_completed": 1.0, "connect_v4_timeout": 1.0, "connect_v4_last_done_ms": 60.0,
				"connect_v6_first_start_ms": 40.0, "connect_v6_started": 1.0, "connect_v6_completed": 0.0},
			absent: []string{"connect_v6_last_done_ms", "tls_start_ms"},
		},
		{
			name: "TLS stall", method: "getMe", phase: "tls",
			fire: func(trace *httptrace.ClientTrace) {
				trace.ConnectStart("tcp", traceV4)
				time.Sleep(20 * time.Millisecond)
				trace.ConnectDone("tcp", traceV4, nil)
				trace.TLSHandshakeStart()
			},
			fields: map[string]any{"connect_v4_ok": 1.0, "tls_start_ms": 20.0},
			absent: []string{"tls_done_ms", "wrote_request_ms"},
		},
		{
			name: "header stall after connection reuse", method: "getWebhookInfo", phase: "wait_headers",
			fire: func(trace *httptrace.ClientTrace) {
				trace.GotConn(httptrace.GotConnInfo{Reused: true})
				time.Sleep(5 * time.Millisecond)
				trace.WroteRequest(httptrace.WroteRequestInfo{})
			},
			fields: map[string]any{"got_conn_ms": 0.0, "conn_reused": true, "wrote_request_ms": 5.0, "wrote_request_result": "ok"},
			absent: []string{"first_response_byte_ms", "dns_start_ms", "tls_start_ms"},
		},
		{
			name: "incomplete headers after first byte", method: "getMe", phase: "read_headers",
			fire: func(trace *httptrace.ClientTrace) {
				trace.TLSHandshakeStart()
				time.Sleep(4 * time.Millisecond)
				trace.TLSHandshakeDone(tls.ConnectionState{ServerName: telegramTestData}, nil)
				trace.GotConn(httptrace.GotConnInfo{})
				trace.WroteRequest(httptrace.WroteRequestInfo{})
				time.Sleep(3 * time.Millisecond)
				trace.GotFirstResponseByte()
			},
			fields: map[string]any{"tls_done_ms": 4.0, "tls_result": "ok", "conn_reused": false, "first_response_byte_ms": 7.0},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := runTelegramTraceTimeout(t, tc.method, tc.fire)
				tc.fields["failure_phase"] = tc.phase
				tc.fields["proxy_selection_observed"] = false
				requireTraceFields(t, log, tc.fields)
				for _, absent := range tc.absent {
					if _, ok := log[absent]; ok {
						t.Errorf("unexpected field %q: %v", absent, log[absent])
					}
				}
			})
		})
	}
}

func completeTelegramDNS(trace *httptrace.ClientTrace) {
	trace.DNSStart(httptrace.DNSStartInfo{Host: telegramTestData})
	time.Sleep(20 * time.Millisecond)
	trace.DNSDone(httptrace.DNSDoneInfo{Addrs: []net.IPAddr{
		{IP: net.ParseIP("192.0.2.15")}, {IP: net.ParseIP("2001:db8::15")},
	}})
}

func runTelegramTraceTimeout(t *testing.T, failedMethod string, fire func(*httptrace.ClientTrace)) map[string]any {
	t.Helper()
	var log bytes.Buffer
	var methods []string
	transport := telegramSettingsTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		method := strings.TrimPrefix(req.URL.String(), telegramTestBotURL+"/")
		methods = append(methods, method)
		trace := httptrace.ContextClientTrace(req.Context())
		if trace == nil {
			t.Fatal("verification request did not install a client trace")
		}
		trace.GetConn(telegramTestData)
		if method != failedMethod {
			trace.DNSStart(httptrace.DNSStartInfo{Host: telegramTestData})
			trace.DNSDone(httptrace.DNSDoneInfo{})
			return telegramSuccessResponse(method), nil
		}
		fire(trace)
		<-req.Context().Done()
		return nil, &url.Error{Op: telegramTestData, URL: req.URL.String(), Err: req.Context().Err()}
	})
	handler := telegramSettingsHandler(t, &telegramSettingsStore{}, transport, &log)
	result := chatRequest(t, handler, http.MethodPut, telegramRoute, telegramOrigin, chatOwnerCookie, "", map[string]string{"bot_token": telegramTestToken})
	requireTelegramError(t, result, 503, "telegram_unavailable", "Pandbox could not reach Telegram. Try again shortly.")
	expected := "getMe"
	stage := "get_me"
	if failedMethod == "getWebhookInfo" {
		expected += ",getWebhookInfo"
		stage = "get_webhook_info"
	}
	if strings.Join(methods, ",") != expected {
		t.Fatal("unexpected verification methods")
	}
	raw := bytes.Clone(log.Bytes())
	requireTelegramDiagnostics(t, &log, result, stage, "timeout", 0)
	return decodeTelegramTraceEvent(t, raw)
}

func decodeTelegramTraceEvent(t *testing.T, data []byte) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	for decoder.More() {
		var event map[string]any
		if err := decoder.Decode(&event); err != nil {
			t.Fatal(err)
		}
		if event["event"] == "telegram_configure_failed" {
			return event
		}
	}
	t.Fatal("no Telegram diagnostic")
	return nil
}

func requireTraceFields(t *testing.T, got, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if got[field] != value {
			t.Errorf("%s = %v, want %v", field, got[field], value)
		}
	}
}

func TestTelegramConfigureReportsActualProxySelection(t *testing.T) {
	proxy := &url.URL{Scheme: "http", Host: "proxy.fixture.example:3128", User: url.UserPassword("test", telegramTestData)}
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprintf("selected=%t", selected), func(t *testing.T) {
			var log bytes.Buffer
			dialed := make(chan string, 1)
			calls := 0
			base := &http.Transport{
				Proxy: func(*http.Request) (*url.URL, error) {
					calls++
					if selected {
						return proxy, nil
					}
					return nil, nil
				},
				DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
					dialed <- addr
					return nil, &net.OpError{Op: "dial", Err: fmt.Errorf("%s %s", telegramTestData, telegramTestBotURL)}
				},
			}
			handler := telegramSettingsHandler(t, &telegramSettingsStore{}, base, &log)
			result := chatRequest(t, handler, http.MethodPut, telegramRoute, telegramOrigin, chatOwnerCookie, "", map[string]string{"bot_token": telegramTestToken})
			wantAddr := "api.telegram.org:443"
			class := "connect"
			if selected {
				wantAddr = proxy.Host
				class = "transport"
			}
			var addr string
			select {
			case addr = <-dialed:
			default:
			}
			if calls != 1 || addr != wantAddr {
				t.Fatal("verification transport did not use the configured proxy selection")
			}
			raw := bytes.Clone(log.Bytes())
			if bytes.Contains(raw, []byte(proxy.Host)) {
				t.Fatal("Telegram diagnostic exposed the proxy address")
			}
			requireTelegramDiagnostics(t, &log, result, "get_me", class, 0)
			requireTraceFields(t, decodeTelegramTraceEvent(t, raw), map[string]any{
				"proxy_selected": selected, "proxy_selection_observed": true,
			})
		})
	}
}
