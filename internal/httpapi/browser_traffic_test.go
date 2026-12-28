package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/auth"
)

func TestBrowserTrafficStatsAcceptTheBoundedDetailAllowlist(t *testing.T) {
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
	send := func(traffic string) int {
		body := `{"events":[{"event":"browser_traffic_stats","browser_id":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","traffic":` + traffic + `}]}`
		r := httptest.NewRequest("POST", "http://example.com/api/v1/diagnostics/codex-connection", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://example.com")
		r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "cookie"})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	detail := map[string]int64{"bytes_resource_upsert": 300, "bytes_heartbeat": 40, "bytes_snapshot": 900, "frames_kind_terminal": 2, "bytes_kind_terminal": 250, "bytes_kind_pid_sample": 50, "diagnostics_sent": 4, "diagnostics_dropped": 1}
	detail["frames_statistics_snapshot"] = 3
	detail["bytes_statistics_snapshot"] = 8192
	detail["frames_statistics_error"] = 1
	detail["bytes_statistics_error"] = 112
	encoded, _ := json.Marshal(detail)
	if code := send(string(encoded)); code != http.StatusNoContent {
		t.Fatalf("allowlisted detail status=%d", code)
	}
	// A resource kind outside the allowlist cannot become a log field.
	if code := send(`{"bytes_kind_PRIVATE_KIND":1}`); code != http.StatusBadRequest {
		t.Fatalf("unknown kind status=%d", code)
	}
	var exported map[string]any
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		var event map[string]any
		if json.Unmarshal(line, &event) == nil && event["event"] == "browser_traffic_stats" {
			exported = event
		}
	}
	for name, value := range detail {
		if exported[name] != float64(value) {
			t.Fatalf("%s=%v, want %d in %v", name, exported[name], value, exported)
		}
	}
	if strings.Contains(logs.String(), "PRIVATE_KIND") {
		t.Fatal("unknown traffic field reached the log")
	}
}
