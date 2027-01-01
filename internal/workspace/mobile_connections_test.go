package workspace

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/integrations"
)

func TestMobileFramesConnections(t *testing.T) {
	now := mobileExampleTime(10, 0)
	until := now.Add(time.Minute)
	status := IntegrationStatus{GitLab: true, Login: &LoginFlow{ID: "secret"},
		Codex:  CodexConnectionStatus{State: "connected", CanLaunch: true, Generation: "secret", FreshUntil: &until, AccessExpiresAt: &until},
		Claude: ClaudeConnectionStatus{State: "check_failed", Reason: "check_timeout", CanLaunch: true, CheckPhase: "cleanup", Diagnostic: "secret"}}
	snapshot := Snapshot{Integrations: &status}
	const id = "m9Qx2kVt"
	frame, err := encodeMobileChunk(id, repositoriesResource(status))
	mobileFrameGolden(t, "workspace_snapshot_chunk_repository_sources.json", frame, err)
	frame, err = encodeMobileChunk(id, codexResource(snapshot, now))
	mobileFrameGolden(t, "workspace_snapshot_chunk_agent_connection.json", frame, err)
	frame, err = encodeMobileUpsert(17, codexResource(snapshot, until))
	mobileFrameGolden(t, "workspace_upsert_agent_connection_stale.json", frame, err)
	status.Codex = CodexConnectionStatus{State: "reconnect_required", Reason: "migration_required"}
	frame, err = encodeMobileUpsert(18, codexResource(snapshot, now))
	mobileFrameGolden(t, "workspace_upsert_agent_connection_reconnect.json", frame, err)
	frame, err = encodeMobileUpsert(19, claudeResource(status.Claude))
	mobileFrameGolden(t, "workspace_upsert_agent_connection_check_failed.json", frame, err)
}

// A failed read takes the launch from a connected Codex alone: every other
// state keeps the last known answer. A reason that is not a code is unknown.
func TestMobileCodexConnectionStates(t *testing.T) {
	now := standTime(0)
	past, until := now.Add(-time.Second), now.Add(time.Minute)
	connected := CodexConnectionStatus{State: "connected", CanLaunch: true, FreshUntil: &until, AccessExpiresAt: &until}
	change := func(edit func(*CodexConnectionStatus)) CodexConnectionStatus {
		status := connected
		edit(&status)
		return status
	}
	const stale = `{"state":"unavailable","reason_code":"verification_stale","can_launch":false,"check_running":false}`
	for name, test := range map[string]struct {
		status CodexConnectionStatus
		health string
		want   string
	}{
		"connected":            {connected, "healthy", `{"state":"connected","can_launch":true,"check_running":false}`},
		"check expired":        {change(func(s *CodexConnectionStatus) { s.FreshUntil = &now }), "healthy", stale},
		"access expired":       {change(func(s *CodexConnectionStatus) { s.AccessExpiresAt = &past }), "healthy", stale},
		"no check":             {change(func(s *CodexConnectionStatus) { s.FreshUntil = nil }), "healthy", stale},
		"no access":            {change(func(s *CodexConnectionStatus) { s.AccessExpiresAt = nil }), "healthy", stale},
		"connected, unread":    {connected, "degraded", stale},
		"recovering, unread":   {CodexConnectionStatus{State: "unavailable", Reason: "owner_recovering"}, "degraded", `{"state":"unavailable","reason_code":"owner_recovering","can_launch":false,"check_running":false}`},
		"disconnected, unread": {CodexConnectionStatus{State: "not_connected"}, "degraded", `{"state":"not_connected","can_launch":false,"check_running":false}`},
		"not codes":            {CodexConnectionStatus{Reason: "Login of a@example.com failed"}, "healthy", `{"state":"unknown","reason_code":"unknown","can_launch":false,"check_running":false}`},
	} {
		resource := codexResource(Snapshot{Integrations: &IntegrationStatus{Codex: test.status}, SourceHealth: map[string]string{"integrations": test.health}}, now)
		if got, _ := json.Marshal(resource.data); string(got) != test.want || resource.id != "codex" {
			t.Errorf("%s: %s %s, want %s", name, resource.id, got, test.want)
		}
	}
}

func TestMobileConnectionUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := standWorkspace()
		// Reads happen only when the test asks for one.
		s := newStand(t, source, func(cfg *Config) { cfg.RefreshEvery = time.Hour })
		reader := &claudeStatusReader{status: integrations.Status{GitLab: true}}
		read := func(edit func(*integrations.Status)) {
			edit(&reader.status)
			status, err := (ServiceSource{Integrations: reader}).IntegrationStatus(t.Context(), "owner")
			if err != nil {
				t.Fatal(err)
			}
			source.change(func(src *standSource) { src.integration, src.integrationErr = status, nil })
			s.manager.InvalidateIntegrations("owner")
			s.flush()
		}
		connect := func(status *integrations.Status) {
			until, access := time.Now().Add(90*time.Second), time.Now().Add(time.Hour)
			status.Codex = integrations.CodexConnectionStatus{State: "connected", CanLaunch: true, FreshUntil: &until, AccessExpiresAt: &access}
		}
		phone := s.mustSubscribe("device")
		browser := s.mustSubscribe("")
		connections := func(subscription *Subscription, frameType string) []string {
			var result []string
			for _, f := range decodeMobile(t, available(t, subscription)) {
				if f.Type == frameType && (f.Kind == mobileKindRepositories || f.Kind == mobileKindAgent) {
					result = append(result, f.ID+" "+string(f.Data))
				}
			}
			return result
		}
		want := func(step string, got []string, expected ...string) {
			t.Helper()
			if !slices.Equal(got, expected) {
				t.Fatalf("%s: %q, want %q", step, got, expected)
			}
		}
		const upsert, chunk = "resource.upsert", "snapshot.chunk"
		const (
			repositories = `owner {"sources":[{"kind":"gitlab","connected":true},{"kind":"github","connected":false}]}`
			disconnected = `codex {"state":"not_connected","can_launch":false,"check_running":false}`
			noClaude     = `claude {"state":"not_connected","can_launch":false,"check_running":false}`
			ready        = `codex {"state":"connected","can_launch":true,"check_running":false}`
			stale        = `codex {"state":"unavailable","reason_code":"verification_stale","can_launch":false,"check_running":false}`
			failed       = `claude {"state":"check_failed","reason_code":"check_timeout","can_launch":true,"check_running":false}`
		)
		available(t, phone)
		read(connect)
		want("codex connected", connections(phone, upsert), ready, `claude {"state":"unknown","can_launch":false,"check_running":false}`)

		// The same connection read again, with a later deadline, is no event.
		read(connect)
		want("same state", connections(phone, upsert))

		// The heartbeat takes the launch away once, and nothing was read.
		reads := source.readCount("integrations")
		available(t, browser)
		s.advance(80 * time.Second)
		want("before the deadline", connections(phone, upsert))
		s.advance(15 * time.Second)
		want("past the deadline", connections(phone, upsert), stale)
		s.advance(20 * time.Second)
		want("still past it", connections(phone, upsert))
		for _, frame := range available(t, browser) {
			if frame.Kind == "integrations" {
				t.Fatalf("a device's deadline reached the web: %s", frame.Payload)
			}
		}
		if got := source.readCount("integrations"); got != reads {
			t.Fatalf("%d reads to expire a connection", got-reads)
		}
		read(connect)
		want("checked again", connections(phone, upsert), ready)

		// A device that joins between two heartbeats sees the present state,
		// and the other one is told in the same moment.
		s.advance(89 * time.Second)
		available(t, phone)
		s.advance(900 * time.Millisecond)
		joined := connections(s.mustSubscribe("another"), chunk)
		want("joined past the deadline", joined, repositories, stale, `claude {"state":"unknown","can_launch":false,"check_running":false}`)
		want("told with the snapshot", connections(phone, upsert), stale)

		read(connect)
		want("checked once more", connections(phone, upsert), ready)
		source.change(func(src *standSource) { src.integrationErr = errStand })
		s.manager.InvalidateIntegrations("owner")
		s.flush()
		want("unread", connections(phone, upsert), stale)

		read(func(status *integrations.Status) {
			connect(status)
			status.GitHub = true
			status.Claude = integrations.ClaudeConnectionStatus{State: "check_failed", Reason: "check_timeout", CanLaunch: true, Diagnostic: "SENTINEL"}
		})
		want("claude check failed", connections(phone, upsert), strings.Replace(repositories, `"github","connected":false`, `"github","connected":true`, 1), ready, failed)
		read(func(status *integrations.Status) {
			status.GitHub = false
			status.Codex = integrations.CodexConnectionStatus{State: "not_connected"}
			status.Claude = integrations.ClaudeConnectionStatus{State: "not_connected"}
		})
		want("disconnected", connections(phone, upsert), repositories, disconnected, noClaude)
	})
}
