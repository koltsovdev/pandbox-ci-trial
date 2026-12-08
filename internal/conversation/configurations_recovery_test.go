package conversation

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// What is no success, and a success across failed writes and
// Manager restarts.

// Scenario 3: a create that failed, timed out or was stopped before its
// sandbox was ready is no success.
func TestRecentConfigurationsSkipConversationsThatNeverBecameActive(t *testing.T) {
	t.Run("sandbox_failed", func(t *testing.T) {
		h := newRecentHarness(t)
		h.sandboxes.status = session.StateFailed
		c := h.create(soloRequest("k1", "failed"))
		h.eventually("failed", func() bool { return h.storedConversation(c.ID).Status == StatusFailed })
		h.wantRecent()
	})
	t.Run("gitlab_retry_deadline", func(t *testing.T) {
		h := newRecentHarness(t)
		h.sandboxes.existing = map[string]session.Record{
			"sandbox-1": {ID: "sandbox-1", OwnerID: "owner", Status: session.StateFailed,
				Provisioning: &session.ProvisioningProjection{ReasonCode: appRuntime.GitLabRateLimitExhaustedReason}},
		}
		c := h.create(soloRequest("gitlab-cooldown", "failed"))
		h.eventually("GitLab deadline failure", func() bool {
			stored := h.storedConversation(c.ID)
			return stored.Status == StatusFailed && stored.StatusReason == appRuntime.GitLabRateLimitExhaustedReason
		})
		h.wantRecent()
	})
	t.Run("sandbox_timeout", func(t *testing.T) {
		h := newRecentHarness(t)
		h.sandboxes.ready = false
		c := h.create(soloRequest("k1", "late"))
		h.clock.Add(provisioningTimeout + time.Second)
		h.eventually("timed out", func() bool { return h.storedConversation(c.ID).StatusReason == "sandbox_timeout" })
		h.sandboxes.mu.Lock()
		h.sandboxes.ready = true
		h.sandboxes.mu.Unlock()
		h.wantRecent()
	})
	t.Run("stopped before ready", func(t *testing.T) {
		h := newRecentHarness(t)
		h.sandboxes.ready = false
		c := h.create(soloRequest("k1", "stopped"))
		if _, err := h.service.Stop(context.Background(), "owner", c.ID); err != nil {
			t.Fatal(err)
		}
		h.sandboxes.mu.Lock()
		h.sandboxes.ready = true
		h.sandboxes.mu.Unlock()
		h.eventually("stopped", func() bool { return h.storedConversation(c.ID).Status == StatusStopped })
		if p := h.storedConversation(c.ID); p.SucceededAt != nil {
			t.Fatalf("a stopped create succeeded at %v", p.SucceededAt)
		}
		h.wantRecent()
	})
	t.Run("adopted sandbox", func(t *testing.T) {
		// An adoption creates no sandbox: it has nothing to repeat.
		if (CreateRequest{SessionID: "existing", Primary: AgentSpec{Kind: agents.Claude}}).configuration() != nil {
			t.Fatal("an adoption has a configuration")
		}
	})
}

// Scenario 4: a crash between the save that made the conversation active
// and its history write: the next Manager writes it, exactly once, also
// when the conversation stopped meanwhile.
func TestRecentConfigurationSurvivesACrashBeforeItsWrite(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%t", stop), func(t *testing.T) {
			h := newRecentHarness(t)
			h.repo.mu.Lock()
			h.repo.failConfigurations = 1 << 30
			h.repo.mu.Unlock()
			c := h.create(soloRequest("k1", "crash"))
			h.eventually("active", func() bool { return h.storedConversation(c.ID).Status == StatusActive })
			if stop {
				if _, err := h.service.Stop(context.Background(), "owner", c.ID); err != nil {
					t.Fatal(err)
				}
				h.eventually("stopped", func() bool { return h.storedConversation(c.ID).Status == StatusStopped })
				if h.service.runner(c.ID) == nil {
					t.Fatal("the runner of a conversation that owes its success ended")
				}
			}
			stored := h.storedConversation(c.ID)
			if stored.SucceededAt == nil || stored.ConfigurationRecorded || len(h.recent()) != 0 {
				t.Fatalf("before the crash: %+v %v", stored, h.recent())
			}
			h.service.Close() // the crash: this Manager writes nothing more

			if open, _ := h.repo.ListOpenConversations(context.Background()); len(open) != 1 {
				t.Fatalf("the conversation that owes its success is not recovered: %d", len(open))
			}
			h.repo.mu.Lock()
			h.repo.failConfigurations, h.repo.lostConfigurationAcks = 0, 1
			h.repo.mu.Unlock()
			h.clock.Add(time.Hour)
			h.service = h.newService()
			t.Cleanup(h.service.Close)
			if err := h.service.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			h.onRunnerOf(c.ID, func(r *runner) { r.housekeeping(); r.housekeeping() })
			h.eventually("recorded", func() bool { return h.storedConversation(c.ID).ConfigurationRecorded })
			entries := h.recent()
			if len(entries) != 1 || entries[0].ConversationID != c.ID || !entries[0].SucceededAt.Equal(*stored.SucceededAt) {
				t.Fatalf("after recovery = %+v, want one entry at %v", entries, stored.SucceededAt)
			}
			if stop {
				h.eventually("settled", func() bool { return h.service.runner(c.ID) == nil })
			}
		})
	}
}

// Scenario 4, the reverse order: a success whose save failed is never
// written to the list; once the save is stored, it is.
func TestRecentConfigurationWaitsForTheSavedSuccess(t *testing.T) {
	h := newRecentHarness(t)
	h.repo.mu.Lock()
	h.repo.failReplace = func(c Conversation) bool { return c.Status == StatusActive }
	h.repo.mu.Unlock()
	c := h.create(soloRequest("k1", "p"))
	h.onRunnerOf(c.ID, func(r *runner) {
		if r.conv.Status != StatusActive || r.conv.SucceededAt == nil || !r.dirty {
			t.Fatalf("the ready transition did not run unsaved: %s %v dirty=%t", r.conv.Status, r.conv.SucceededAt, r.dirty)
		}
		r.housekeeping()
		r.recordConfiguration()
	})
	if p := h.storedConversation(c.ID); p.Status != StatusProvisioning || p.SucceededAt != nil || len(h.recent()) != 0 || h.repo.configurationWrites != 0 {
		t.Fatalf("an unsaved success was recorded: %+v, %v", p, h.recent())
	}
	h.fault(func(m *memoryRepository, _ *fakeExecutions) { m.failReplace = nil })
	h.onRunnerOf(c.ID, func(r *runner) { r.housekeeping() })
	h.eventually("recorded", func() bool { return h.storedConversation(c.ID).ConfigurationRecorded })
	h.wantRecent("p")
}
