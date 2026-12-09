package workspace

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/integrations"
)

type claudeStatusReader struct{ status integrations.Status }

func (r *claudeStatusReader) Status(context.Context, string) (integrations.Status, error) {
	return r.status, nil
}

func TestClaudeConnectionFlowsThroughWorkspace(t *testing.T) {
	now := time.Now().UTC()
	reader := &claudeStatusReader{status: integrations.Status{Codex: integrations.CodexConnectionStatus{State: "not_connected"}}}
	source := ServiceSource{Integrations: reader}
	for _, state := range []string{"publishing", "publication_failed", "saved", "verified", "check_failed", "reconnect_required", "not_connected"} {
		reader.status.Claude = integrations.ClaudeConnectionStatus{State: state, Revision: 3, CheckedAt: &now, Reason: "observed", AuthMethod: "oauth_token", Published: true, CheckRunning: true, CheckStage: "request", Diagnostic: "failure_scan_failed"}
		projection, err := source.IntegrationStatus(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		delivered := integrationMessageForDelivery(Message{Kind: "integrations", Data: &projection}, now)
		raw, err := json.Marshal(delivered.Data)
		if err != nil {
			t.Fatal(err)
		}
		var received integrations.Status
		if err := json.Unmarshal(raw, &received); err != nil {
			t.Fatal(err)
		}
		if received.Claude.State != state || received.Claude.Revision != 3 || received.Claude.CheckedAt == nil || !received.Claude.CheckedAt.Equal(now) || received.Claude.AuthMethod != "oauth_token" || !received.Claude.Published || !received.Claude.CheckRunning || received.Claude.CheckStage != "request" || received.Claude.Diagnostic != "failure_scan_failed" {
			t.Fatalf("Claude status lost in workspace: %s", raw)
		}
	}
	empty, err := (ServiceSource{}).IntegrationStatus(t.Context(), "owner")
	if err != nil || empty.Claude.State != "not_connected" {
		t.Fatalf("missing service: %+v %v", empty, err)
	}
}
