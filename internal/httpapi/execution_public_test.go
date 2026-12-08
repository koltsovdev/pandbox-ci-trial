package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/session"
)

const pairProcessKey = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type publicExecutionRepo struct {
	execution.Repository
	record execution.Record
}

func pairExecutionRecord() execution.Record {
	mcp := `{"mcpServers":{"pandbox-peer":{"env":{"PANDBOX_PEER_KEY":"` + pairProcessKey + `","PANDBOX_PEER_ROLE":"primary"}}}}`
	return execution.Record{ID: "job", OwnerID: "owner", SessionID: "session", Status: execution.StateRunning, LiveInput: true, PeerKey: pairProcessKey,
		Agent: &execution.AgentAnnotation{Launcher: execution.PairLauncher, Kind: "claude"}, CreatedAt: time.Now().UTC(),
		Argv: []string{"/opt/pandbox/runtime/bin/pandbox-claude-launch", "-p", "--mcp-config", mcp}}
}

func (r publicExecutionRepo) ExecutionByID(context.Context, string) (execution.Record, error) {
	return r.record, nil
}

func (r publicExecutionRepo) ListSessionExecutions(context.Context, string, string, time.Time, string, int) ([]execution.Record, error) {
	return []execution.Record{r.record}, nil
}

func newPublicExecutionAPI(t *testing.T, record execution.Record) executionAPI {
	t.Helper()
	runtime := &streamRuntime{}
	sessions, err := session.NewService(streamSessionRepo{}, runtime, streamProvisioner{}, streamImages{})
	if err != nil {
		t.Fatal(err)
	}
	service, err := execution.NewService(publicExecutionRepo{record: record}, sessions, runtime, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return executionAPI{service: service}
}

func TestPublicExecutionViewsRedactThePairProcessKey(t *testing.T) {
	api := newPublicExecutionAPI(t, pairExecutionRecord())
	for _, c := range []struct {
		name  string
		serve func(*httptest.ResponseRecorder)
	}{
		{"get", func(w *httptest.ResponseRecorder) {
			r := httptest.NewRequest("GET", "/v1/executions/job", nil)
			r.SetPathValue("id", "job")
			api.get(w, r, "owner")
		}},
		{"list", func(w *httptest.ResponseRecorder) {
			r := httptest.NewRequest("GET", "/v1/sessions/session/executions", nil)
			r.SetPathValue("id", "session")
			api.list(w, r, "owner")
		}},
	} {
		w := httptest.NewRecorder()
		c.serve(w)
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, pairProcessKey) || !strings.Contains(body, `\"PANDBOX_PEER_KEY\":\"`+execution.RedactedPeerKey+`\"`) || !strings.Contains(body, "pandbox-claude-launch") {
			t.Fatalf("%s = %d %s", c.name, w.Code, body)
		}
	}
}

func TestHistoricalLauncherIsReadableAndCannotBeCreated(t *testing.T) {
	record := execution.Record{
		ID: "historic-command", OwnerID: "owner", SessionID: "session",
		Argv: []string{"codex", "exec"}, WorkingDir: "/workspace/repo",
		Status: execution.StateSucceeded, OutputComplete: true, ResourceState: "drained",
		CreatedAt: time.Now().UTC(),
		Agent:     &execution.AgentAnnotation{Launcher: "old_provider", Kind: "codex", Model: "gpt-6-sol", Effort: "high"},
	}
	api := newPublicExecutionAPI(t, record)
	tokens, err := auth.NewService(archiveTokenStore{scopes: []string{"executions:read", "executions:write"}})
	if err != nil {
		t.Fatal(err)
	}
	api.sessions.auth.service = tokens
	mux := http.NewServeMux()
	api.register(mux)

	assertHistorical := func(view *execution.Record) {
		t.Helper()
		if view == nil || view.ID != record.ID || view.Agent == nil || view.Agent.Launcher != record.Agent.Launcher {
			t.Fatal("public response lost the historical launcher")
		}
	}

	const sessionExecutions = "/v1/sessions/session/executions"
	get := func(path string, body any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer fixture-token")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), body) != nil {
			t.Fatalf("GET %s = %d %s", path, w.Code, w.Body.String())
		}
	}

	var single struct {
		Execution *execution.Record
	}
	get("/v1/executions/"+record.ID, &single)
	assertHistorical(single.Execution)
	var list execution.Page
	get(sessionExecutions, &list)
	if len(list.Executions) != 1 {
		t.Fatalf("LIST returned %d records, want 1", len(list.Executions))
	}
	assertHistorical(&list.Executions[0])

	req := httptest.NewRequest(http.MethodPost, sessionExecutions, strings.NewReader(
		`{"argv":["codex","exec"],"agent":{"launcher":"old_provider","kind":"codex","model":"gpt-6-sol","effort":"high"}}`))
	req.Header.Set("Authorization", "Bearer fixture-token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "new-unsupported-execution")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("POST with historical launcher = %d %s", w.Code, w.Body.String())
	}
}
