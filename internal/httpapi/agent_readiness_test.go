package httpapi

import (
	"encoding/json"
	"github.com/koltsovdev/pandbox/internal/agents"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestWriteAgentLaunchError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantRetry  string
	}{
		{
			name:       "connection required",
			err:        &appRuntime.AgentLaunchError{Kind: agents.Codex, Code: "codex_connection_required", Reason: "migration_required"},
			wantStatus: http.StatusConflict,
		},
		{
			name:       "connection temporarily unavailable",
			err:        &appRuntime.AgentLaunchError{Kind: agents.Codex, Code: "codex_connection_unavailable", Reason: "checking", RetryAfter: 1500 * time.Millisecond},
			wantStatus: http.StatusServiceUnavailable,
			wantRetry:  "2",
		},
		{name: "Claude required", err: &appRuntime.AgentLaunchError{Kind: agents.Claude}, wantStatus: http.StatusConflict},
		{name: "Claude unavailable", err: &appRuntime.AgentLaunchError{Kind: agents.Claude, Unavailable: true}, wantStatus: http.StatusServiceUnavailable, wantRetry: "5"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			if !writeAgentLaunchError(recorder, test.err) {
				t.Fatal("typed readiness error was not handled")
			}
			if recorder.Code != test.wantStatus || recorder.Header().Get("Retry-After") != test.wantRetry {
				t.Fatalf("status=%d retry=%q", recorder.Code, recorder.Header().Get("Retry-After"))
			}
			var response struct {
				Error struct {
					Code   string `json:"code"`
					Reason string `json:"reason"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			readiness := test.err.(*appRuntime.AgentLaunchError)
			if response.Error.Code != readiness.ErrorCode() || response.Error.Reason != readiness.Reason {
				t.Fatalf("response=%+v", response)
			}
		})
	}
}

func TestWriteAgentLaunchErrorIgnoresOtherErrors(t *testing.T) {
	recorder := httptest.NewRecorder()
	if writeAgentLaunchError(recorder, http.ErrServerClosed) {
		t.Fatal("unrelated error was handled as agent readiness")
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("unexpected response %q", recorder.Body.String())
	}
}
