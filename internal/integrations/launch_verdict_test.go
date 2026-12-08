package integrations

import (
	"encoding/json"
	"testing"
	"time"
)

func TestClaudeConnectionLaunchVerdictAcrossCheckStates(t *testing.T) {
	for _, tc := range []struct {
		state     string
		published bool
		want      bool
	}{
		{"saved", true, true}, {"verified", true, true}, {"check_failed", true, true},
		{"not_connected", true, false}, {"reconnect_required", true, false}, {"verified", false, false},
	} {
		t.Run(tc.state+map[bool]string{true: "/published", false: "/unpublished"}[tc.published], func(t *testing.T) {
			service := lifecycleRegressionService(t, &fakeRuntime{}, fixedOwnerVersions(1))
			c := claudeConnection{Revision: 1, Token: "fixture", Health: ClaudeConnectionStatus{State: tc.state, Reason: "provider_unavailable"}}
			if tc.published {
				c.PublishedRevision = 1
			}
			if tc.state == "not_connected" {
				c.Token = ""
			}
			if tc.state == "reconnect_required" {
				c.RejectedRevision = 1
			}
			raw, _ := json.Marshal(c)
			if _, err := service.credentials.Put(t.Context(), "owner", "claude", "default", raw); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(t.Context(), "owner")
			if err != nil || status.Claude.CanLaunch != tc.want {
				t.Fatal(status.Claude, err)
			}
			if tc.state != "not_connected" && tc.published && status.Claude.State != tc.state {
				t.Fatal("fixture lost the actual check state", status.Claude)
			}
		})
	}
}

func TestCodexConnectionLaunchVerdictUsesConnectionStatus(t *testing.T) {
	for _, state := range []string{"connected", "not_connected", "checking", "unavailable", "reconnect_required"} {
		t.Run(state, func(t *testing.T) {
			service := lifecycleRegressionService(t, &fakeRuntime{}, fixedOwnerVersions(1))
			future, expires := time.Now().Add(time.Minute), time.Now().Add(time.Hour)
			metadata := lifecycleRegressionMetadata(connectionActive, stepVerifyAndAccept)
			metadata.Acceptance = codexAcceptanceAccepted
			metadata.Health = &codexConnectionHealth{Status: CodexConnectionStatus{State: state, FreshUntil: &future, AccessExpiresAt: &expires}}
			raw, _ := json.Marshal(metadata)
			if _, err := service.credentials.Put(t.Context(), "owner", "codex", "connection", raw); err != nil {
				t.Fatal(err)
			}
			status, err := service.Status(t.Context(), "owner")
			if err != nil || status.Codex.CanLaunch != (state == "connected") {
				t.Fatal(status.Codex, err)
			}
		})
	}
}
