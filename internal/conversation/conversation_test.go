package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/session"
)

// The engine of the pair runs a conversation of one participant.

// newSoloHarness runs a one-participant conversation of the given agent.
func newSoloHarness(t *testing.T, kind string) *harness {
	t.Helper()
	h := newBareHarness(t)
	request := h.createRequest(kind, kind)
	request.Peer = nil
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	h.startParticipants()
	h.eventually("primary ready", func() bool { return h.snapshot().View(Primary).State == AgentReady })
	h.attached(Primary)
	return h
}

func TestOneParticipantConversationRunsWithoutAPeer(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			c := h.snapshot()
			if len(c.Participants) != 1 || c.Paired() || c.Participant(Peer) != nil || c.View(Peer).Role != "" {
				t.Fatalf("participants = %+v", c.Participants)
			}
			if created := h.sandboxes.created[0]; created.LaunchMode != session.LaunchHeadless || !slices.Equal(created.Capabilities, []string{kind}) {
				t.Fatalf("sandbox request = %+v", created)
			}
			process := h.executions.process(h.executionOf(Primary))
			if !process.record.LiveInput || process.record.PeerKey != "" {
				t.Fatalf("a participant without a partner has no peer tool: %+v", process.record)
			}
			// No pair rules and no send_to_peer server, on either provider.
			if kind == "claude" {
				if argValue(process.record.Argv, "--mcp-config") != "" || argValue(process.record.Argv, "--append-system-prompt") != "" {
					t.Fatalf("Claude argv = %v", process.record.Argv)
				}
			} else {
				params := inputsWithMethod(t, process, "thread/start")[0]["params"].(map[string]any)
				config, _ := params["config"].(map[string]any)
				if _, overridden := params["sandbox"]; overridden {
					t.Fatal("the solo Codex primary must keep the sandbox's own Codex settings")
				}
				if _, ok := params["developerInstructions"]; ok || config["mcp_servers"] != nil {
					t.Fatalf("Codex thread params = %+v", params)
				}
			}

			sent, err := h.send(freshKey(), Primary, "fix the bug")
			id := sent.ID
			if err != nil {
				t.Fatal(err)
			}
			h.eventually("answer", func() bool {
				return len(h.eventsOf(EventMessageDelivered)) == 1 && len(h.eventsOf(EventAgentText)) == 1 && h.snapshot().View(Primary).State == AgentReady
			})
			if _, err := h.send(freshKey(), Peer, "nobody is there"); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("input to an absent participant = %v", err)
			}
			execution := h.executionOf(Primary)
			waited := 0
			for _, event := range h.events() {
				if event.ConversationID != h.pair.ID {
					t.Fatalf("event of another conversation: %+v", event)
				}
				if event.Role == "" {
					continue
				}
				// Lazy start: generation 0 waits idle for the first message.
				if event.Type == EventAgentStatus && event.Data["reason"] == "not_started" {
					if waited++; event.Generation != 0 || event.ExecutionID != "" || event.Data["state"] != string(AgentIdle) {
						t.Fatalf("lazy start envelope = %+v", event)
					}
					continue
				}
				// The start intent is published before its execution exists.
				starting := event.Type == EventAgentStatus && event.Data["state"] == string(AgentStarting)
				if event.Role != Primary || event.Agent != kind || event.Generation != 1 || (event.ExecutionID != execution && !(starting && event.ExecutionID == "")) {
					t.Fatalf("participant event envelope = %+v", event)
				}
			}
			if waited != 1 {
				t.Fatalf("lazy start published %d times", waited)
			}
			if delivered := h.eventsOf(EventMessageDelivered)[0]; delivered.Data["message_id"] != id {
				t.Fatalf("delivered = %+v", delivered)
			}

			snapshot := h.snapshot().Snapshot()
			if len(snapshot.Participants) != 1 || snapshot.StateSeq != h.snapshot().EventSeq || snapshot.EventSeq > snapshot.StateSeq {
				t.Fatalf("snapshot = %+v", snapshot)
			}
			encoded, _ := json.Marshal(snapshot)
			for _, field := range []string{`"active_tools":[]`, `"background_tasks":[]`, `"busy":[]`, `"generation":1`} {
				if !strings.Contains(string(encoded), field) {
					t.Fatalf("snapshot lacks %s: %s", field, encoded)
				}
			}

			// Stopped once the process has ended (terminal evidence).
			if _, err := h.service.Stop(context.Background(), "owner", h.pair.ID); err != nil {
				t.Fatal(err)
			}
			h.eventually("stopped", func() bool {
				stopped := h.stored()
				return stopped.Status == StatusStopped && stopped.View(Primary).State == AgentStopped
			})
		})
	}
}

// Housekeeping of a one-participant conversation, also across idle and a
// resume, touches only the participant it has.
func TestOneParticipantHousekeepingAcrossIdleAndResume(t *testing.T) {
	for _, kind := range []string{"claude", "codex"} {
		t.Run(kind, func(t *testing.T) {
			h := newSoloHarness(t, kind)
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.clock.Add(2 * time.Hour)
			h.onRunner(func(r *runner) { r.housekeeping() })
			h.eventually("idle", func() bool { return h.snapshot().View(Primary).State == AgentIdle })
			h.onRunner(func(r *runner) { r.housekeeping() })
			if _, err := h.send(freshKey(), Primary, "again"); err != nil {
				t.Fatal(err)
			}
			h.eventually("resumed and answered", func() bool {
				a := h.snapshot().View(Primary)
				return a.Generation == 2 && a.State == AgentReady && len(h.eventsOf(EventMessageDelivered)) == 1
			})
			h.onRunner(func(r *runner) { r.housekeeping() })
			if c := h.snapshot(); c.Status != StatusActive || len(c.Participants) != 1 {
				t.Fatalf("after housekeeping = %+v", c)
			}
		})
	}
}

// A snapshot of a conversation whose every event still waits for its insert
// serves none of them.
func TestSnapshotOfUnpublishedEvents(t *testing.T) {
	if s := (Conversation{EventSeq: 3, Unpublished: 3}).Snapshot(); s.StateSeq != 3 || s.EventSeq != 0 {
		t.Fatalf("snapshot = %+v", s)
	}
	if s := (Conversation{EventSeq: 3}).Snapshot(); s.EventSeq != 3 {
		t.Fatalf("snapshot = %+v", s)
	}
}

// V1 is cut off from the runtime while a turn runs; meanwhile the message is
// confirmed, the turn ends with its result and the process exits. Reading the
// journal again applies all of that before the process end, and the turn
// keeps the provider's result.
func TestOutputOfAFinishedProcessIsReadBeforeItsEnd(t *testing.T) {
	h := newSoloHarness(t, "claude")
	execution := h.executionOf(Primary)
	h.eventually("attached", func() bool { return len(h.eventsOf(EventAgentStream)) == 1 })
	detach := make(chan struct{})
	h.executions.mu.Lock()
	h.executions.detach = detach
	h.executions.mu.Unlock()
	h.executions.reconnect("runtime-1")
	h.eventually("reconnecting", func() bool {
		s := h.snapshot().Snapshot().Participants[0].Stream
		return s != nil && s.State == StreamReconnecting
	})
	sent, err := h.send(freshKey(), Primary, "finish it")
	id := sent.ID
	if err != nil {
		t.Fatal(err)
	}
	h.executions.end(execution, 0)
	close(detach)
	h.eventually("process ended", func() bool { return h.snapshot().View(Primary).Generation == 2 })
	var delivered, completed, exited uint64
	for _, event := range h.events() {
		switch {
		case event.Type == EventMessageDelivered && event.Data["message_id"] == id:
			delivered = event.Seq
		case event.Type == EventAgentTurn && event.Data["phase"] == "completed" && event.Generation == 1:
			completed = event.Seq
			if event.Data["status"] != "completed" || event.Data["duration_ms"] != int64(1200) || event.Data["reason"] != nil {
				t.Fatalf("turn = %+v", event)
			}
		case event.Type == EventAgentStatus && event.Data["state"] == "exited":
			exited = event.Seq
		}
	}
	if delivered == 0 || completed == 0 || exited == 0 || delivered > exited || completed > exited {
		t.Fatalf("retained output must precede the process end:\n%s", h.describeEvents())
	}
}
