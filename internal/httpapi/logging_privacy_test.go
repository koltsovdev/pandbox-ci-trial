package httpapi

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
)

func readHTTPDiagnosticGELF(t *testing.T, receiver *net.UDPConn) map[string]any {
	t.Helper()
	_ = receiver.SetReadDeadline(time.Now().Add(3 * time.Second))
	packet := make([]byte, 65536)
	n, _, err := receiver.ReadFromUDP(packet)
	if err != nil {
		t.Fatal(err)
	}
	raw := packet[:n]
	if bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		r, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		raw, err = io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, canary := range []string{"PRIVATE_PATH_CANARY", "person@example.invalid", "PRIVATE_CREDENTIAL"} {
		if bytes.Contains(raw, []byte(canary)) {
			t.Fatal("private path reached GELF", canary)
		}
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestRequestContextNeverExportsRawPathThroughProductionGELF(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	var local bytes.Buffer
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Address: receiver.LocalAddr().String(), Component: "manager"}, &local)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	cfg := readyHandlerConfig(NewReadiness(), "")
	cfg.Logger = logger
	production, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"POST", "DELETE"} {
		request := httptest.NewRequest(method, "/v1/environment-profiles/PRIVATE_PATH_CANARY-person@example.invalid/retry", nil)
		request.Header.Set("Authorization", "Bearer PRIVATE_CREDENTIAL")
		response := httptest.NewRecorder()
		production.ServeHTTP(response, request)
		event := readHTTPDiagnosticGELF(t, receiver)
		if event["_event"] != "codex_connection_http" || event["_route_outcome"] != "unmatched_or_rejected" || event["_request_id"] != response.Header().Get("X-Request-ID") {
			t.Fatalf("rejected route correlation lost: %#v", event)
		}
	}
	// A matched route that accepts a dynamic path must inherit the same safe
	// context. Exercise the production middleware and structured handler directly.
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/environment-profiles/{id}", func(w http.ResponseWriter, r *http.Request) {
		requestLogger := r.Context().Value(loggerContextKey{}).(*slog.Logger)
		requestLogger.InfoContext(r.Context(), "Accepted technical observation", "event", "accepted_path_fixture")
		w.WriteHeader(200)
	})
	response := httptest.NewRecorder()
	requestLogging(logger, mux).ServeHTTP(response, httptest.NewRequest("POST", "/v1/environment-profiles/PRIVATE_PATH_CANARY-person@example.invalid", nil))
	for range 2 {
		event := readHTTPDiagnosticGELF(t, receiver)
		if event["_route_category"] == "" || event["_request_id"] != response.Header().Get("X-Request-ID") {
			t.Fatalf("accepted context lost: %#v", event)
		}
		if _, raw := event["_path"]; raw {
			t.Fatal("raw path still in inherited context")
		}
	}
	for _, canary := range []string{"PRIVATE_PATH_CANARY", "person@example.invalid", "PRIVATE_CREDENTIAL"} {
		if strings.Contains(local.String(), canary) {
			t.Fatal("private path reached local production logger", canary)
		}
	}
}
