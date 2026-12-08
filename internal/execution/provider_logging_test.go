package execution

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/observability"
)

func TestProviderFailureActualGELFFieldsAndPrivacy(t *testing.T) {
	received := make(chan map[string]any, 16)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		if json.NewDecoder(r.Body).Decode(&m) != nil {
			t.Error("invalid GELF")
		}
		received <- m
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()
	logger, exporter, err := observability.NewLogging(observability.LoggingConfig{Transport: "http", Endpoint: receiver.URL, OutboxDir: t.TempDir() + "/outbox", Component: "manager"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer exporter.Close()
	r := checkpointJob("gelf-capacity", StateRunning)
	r.RuntimeIncarnation = "incarnation"
	r.Agent = &AgentAnnotation{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high", ConversationID: "conversation"}
	r.Provider = initialProvider(r)
	r.Environment = []string{"API_TOKEN=test-only"}
	service, _ := checkpointService(t, newCapacityRuntime(1), checkpointRecords(r), 1)
	service.logger = logger
	if err = service.observeProviderDiagnostic(t.Context(), r, "same-thread", &providerDiagnostic{message: capacityMessage}); err != nil {
		t.Fatal(err)
	}
	remote := agentExecution{ID: r.ID, Status: StateFailed, RuntimeIncarnation: "incarnation", ResourceState: "drained", OutputComplete: true}
	if err = service.projectProviderProgress(t.Context(), r, remote, true); err != nil {
		t.Fatal(err)
	}
	expected := map[string]bool{"provider_failure_observed": false, "provider_failure_classified": false, "provider_retry_scheduled": false}
	for remaining := 3; remaining > 0; {
		select {
		case m := <-received:
			raw, _ := json.Marshal(m)
			event, _ := m["_event"].(string)
			seen, ok := expected[event]
			if !ok {
				t.Fatal("unexpected provider event", event)
			}
			if !seen {
				expected[event] = true
				remaining--
			}
			if m["_event"] != event || m["_service"] != "pandbox-v1" || m["_execution_id"] != r.ID || m["_sandbox_id"] != r.SessionID || m["_conversation_id"] != "conversation" || m["_thread_id"] != "same-thread" || m["_model"] != "gpt-6.1-sol" || m["_effort"] != "high" || m["_reason_code"] != "provider_capacity" || m["_remaining_budget"] != float64(4) {
				t.Fatal(m)
			}
			for _, field := range []string{"_attempt", "_next_attempt_at", "_diagnostic_bytes", "_diagnostic_truncated"} {
				if _, ok := m[field]; !ok {
					t.Fatal("missing field", field, m)
				}
			}
			if event == "provider_retry_scheduled" && m["_next_attempt_at"] == "" {
				t.Fatal("retry timestamp was dropped")
			}
			if strings.Contains(string(raw), "test-only") || strings.Contains(string(raw), "API_TOKEN") {
				t.Fatal("secret reached GELF")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("GELF receiver did not accept provider events", expected)
		}
	}
	// Arbitrary provider diagnostics use the same sanitizer before persistence/logging.
	other := checkpointJob("gelf-other", StateRunning)
	other.Agent = r.Agent
	other.Provider = initialProvider(other)
	other.Environment = r.Environment
	repo := service.repository.(*executionRepo)
	_, _ = repo.InsertExecution(context.Background(), other)
	if err = service.observeProviderDiagnostic(t.Context(), other, "", &providerDiagnostic{message: "auth failed: test-only"}); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-received:
		raw, _ := json.Marshal(m)
		if strings.Contains(string(raw), "test-only") {
			t.Fatal("secret reached GELF")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing sanitized provider failure")
	}
}
