package conversation

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/session"
)

var updateContractFixtures = flag.Bool("update-contract-fixtures", false, "rewrite testdata/contract-fixtures from an engine run")

// contractFixtures holds machine-valid examples of the conversation contract
// (docs/conversation-contract.md): a snapshot and an event
// stream per provider, written from a run of this engine against the fake
// provider processes of these tests.
const contractFixtures = "../../testdata/contract-fixtures"

// The contract fixtures decode into the types V1 serves, field
// for field, so they cannot drift from the API, and they are what the
// engine writes now: each run writes them anew from an engine run (one user
// turn of a one-participant conversation, then its stop) and compares.
// With -update-contract-fixtures the run replaces the checked-in ones.
func TestContractFixtures(t *testing.T) {
	for _, kind := range []string{agents.Claude, agents.Codex} {
		t.Run(kind, func(t *testing.T) {
			dir := filepath.Join(contractFixtures, kind)
			if *updateContractFixtures {
				writeContractFixtures(t, kind, dir)
			}
			checkContractFixtures(t, dir)
			fresh := t.TempDir()
			writeContractFixtures(t, kind, fresh)
			checkContractFixtures(t, fresh)
			for _, name := range []string{"snapshot.json", "events.sse"} {
				want, _ := os.ReadFile(filepath.Join(dir, name))
				got, _ := os.ReadFile(filepath.Join(fresh, name))
				if name == "events.sse" {
					want, got = timingFree(want), timingFree(got)
				}
				if !bytes.Equal(want, got) {
					t.Errorf("%s/%s differs from an engine run now; run with -update-contract-fixtures and review the diff", kind, name)
				}
			}
		})
	}
}

func writeContractFixtures(t *testing.T, kind, dir string) {
	h := newBareHarness(t)
	h.clock.mu.Lock()
	h.clock.now = time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	h.clock.mu.Unlock()
	// The provider's usage as recorded, the process's start time
	// and the sandbox's CLI versions.
	started := time.Date(2026, 11, 6, 10, 0, 1, 0, time.UTC)
	h.fault(func(_ *memoryRepository, f *fakeExecutions) {
		f.codexUsage, f.startedAt = true, &started
		// The provider confirms the model (both) and the effort (Codex);
		// the service tier is what V1 started the process with.
		model := "claude-opus-5-5"
		if kind == agents.Codex {
			model = "gpt-6.1-sol"
		}
		f.reported = map[string]any{"model": model, "reasoningEffort": "high"}
	})
	h.sandboxes.mu.Lock()
	h.sandboxes.tools = []session.Tool{{Name: agents.Claude, Version: "2.1.319"}, {Name: agents.Codex, Version: "0.167.0"}}
	h.sandboxes.mu.Unlock()
	request := h.createRequest(kind, kind)
	request.Peer = nil
	if kind == agents.Codex {
		request.Primary.ServiceTier = "fast"
	}
	c, err := h.service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	h.pair = c
	// Lazy start: the participant waits idle for its first message, which
	// starts its process.
	h.eventually("waiting for its first message", func() bool {
		p := h.snapshot()
		return p.Status == StatusActive && p.View(Primary).State == AgentIdle
	})
	h.clock.Add(1500 * time.Millisecond)
	// The output of a lazy start can be read before its stream's first
	// catch-up (the backlog comes first). Which comes first is the
	// scheduler's: the turn is read as backlog, so every run records the
	// same order, and the catch-up is waited for while the fixture clock
	// still shows the start.
	backlog := make(chan struct{})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.backlogUntil = backlog })
	if _, err := h.service.SendMessage(context.Background(), SendRequest{OwnerID: "owner", ConversationID: c.ID, IdempotencyKey: freshKey(), To: Primary, Text: "Run the tests and fix what fails."}); err != nil {
		t.Fatal(err)
	}
	h.eventually("turn completed", func() bool {
		for _, event := range h.eventsOf(EventAgentTurn) {
			if event.Data["phase"] == "completed" {
				return true
			}
		}
		return false
	})
	h.fault(func(_ *memoryRepository, f *fakeExecutions) { f.backlogUntil = nil })
	close(backlog)
	h.attached(Primary)
	h.clock.Add(2 * time.Second)
	active := h.snapshot()
	if _, err := h.service.Stop(context.Background(), "owner", c.ID); err != nil {
		t.Fatal(err)
	}
	h.eventually("stopped", func() bool { return h.stored().Status == StatusStopped && h.runner() == nil })
	stopped := h.snapshot()

	var stream strings.Builder
	stream.WriteString(": conversation events\n\n")
	events := h.events()
	for _, event := range events {
		data, _ := json.Marshal(event.Wire())
		fmt.Fprintf(&stream, "id: %d\nevent: conversation\ndata: %s\n\n", event.Seq, data)
	}
	caught, _ := json.Marshal(stopped.CaughtUp(events[len(events)-1].Seq))
	fmt.Fprintf(&stream, "event: caught_up\ndata: %s\n\n", caught)
	end, _ := json.Marshal(map[string]any{"conversation": stopped.Snapshot()})
	fmt.Fprintf(&stream, "event: end\ndata: %s\n\n", end)
	snapshot, _ := json.MarshalIndent(map[string]any{"conversation": active.Snapshot()}, "", "  ")

	// Random IDs become stable ones, in order of first appearance.
	ids := regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|\b[0-9a-f]{32}\b`)
	seen := map[string]string{}
	stable := func(text string) string {
		return ids.ReplaceAllStringFunc(text, func(id string) string {
			if replaced, ok := seen[id]; ok {
				return replaced
			}
			n := len(seen) + 1
			replaced := fmt.Sprintf("%08x-0000-4000-8000-%012x", n, n)
			if len(id) == 32 {
				replaced = fmt.Sprintf("%032x", 0xc0de0000+n)
			}
			seen[id] = replaced
			return replaced
		})
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"snapshot.json": stable(string(snapshot)) + "\n", "events.sse": stable(stream.String())} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// timingFree is an event stream without what depends on timing in the run:
// where the stream's attach (agent.stream) falls among the process's first
// output, and the sequences it shifts. Every other event, in order, stays.
func timingFree(stream []byte) []byte {
	seq := regexp.MustCompile(`"seq":\d+,`)
	var kept [][]byte
	for _, block := range bytes.Split(stream, []byte("\n\n")) {
		if bytes.Contains(block, []byte(`"type":"agent.stream"`)) {
			continue
		}
		lines := bytes.Split(block, []byte("\n"))
		if len(lines) > 0 && bytes.HasPrefix(lines[0], []byte("id: ")) {
			lines = lines[1:]
		}
		kept = append(kept, seq.ReplaceAll(bytes.Join(lines, []byte("\n")), nil))
	}
	return bytes.Join(kept, []byte("\n\n"))
}

func checkContractFixtures(t *testing.T, dir string) {
	t.Helper()
	snapshot, err := os.ReadFile(filepath.Join(dir, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Conversation Snapshot `json:"conversation"`
	}
	strictRoundTrip(t, "snapshot.json", snapshot, &envelope)
	if envelope.Conversation.Status != string(StatusActive) || len(envelope.Conversation.Participants) != 1 {
		t.Fatalf("snapshot.json: %+v", envelope.Conversation)
	}
	stream, err := os.ReadFile(filepath.Join(dir, "events.sse"))
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, block := range strings.Split(strings.TrimSpace(string(stream)), "\n\n") {
		var event, data string
		for _, line := range strings.Split(block, "\n") {
			if value, ok := strings.CutPrefix(line, "event: "); ok {
				event = value
			}
			if value, ok := strings.CutPrefix(line, "data: "); ok {
				data = value
			}
		}
		switch event {
		case "":
			continue // the opening comment
		case "conversation":
			var frame WireEvent
			strictRoundTrip(t, "events.sse", []byte(data), &frame)
			kinds[frame.Type]++
		case "caught_up":
			strictRoundTrip(t, "events.sse", []byte(data), &CaughtUpFrame{})
		case "end":
			var end struct {
				Conversation Snapshot `json:"conversation"`
			}
			strictRoundTrip(t, "events.sse", []byte(data), &end)
		default:
			t.Fatalf("events.sse: unknown frame %q", event)
		}
		kinds["frame:"+event]++
	}
	for _, want := range []string{EventConversationStatus, EventAgentStatus, EventAgentStream, EventUserInput, EventMessageDelivered, EventAgentTurn, EventAgentTool, EventAgentText, "frame:caught_up", "frame:end"} {
		if kinds[want] == 0 {
			t.Fatalf("events.sse has no %s: %v", want, kinds)
		}
	}
}

// strictRoundTrip decodes data into value refusing unknown fields, and
// checks that encoding it again gives the same JSON: nothing in the fixture
// is outside the type, and nothing is lost.
func strictRoundTrip(t *testing.T, name string, data []byte, value any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, data)
	}
	again, _ := json.Marshal(value)
	var before, after any
	_ = json.Unmarshal(data, &before)
	_ = json.Unmarshal(again, &after)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s does not round-trip:\n%s\n%s", name, data, again)
	}
}
