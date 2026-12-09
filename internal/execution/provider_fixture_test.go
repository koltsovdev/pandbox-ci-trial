package execution

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type capacityRuntime struct {
	messages []string
	*agentExecutionRuntime
	fixtureMu          sync.Mutex
	failures           int
	noThread, retained bool
	launches           []map[string]any
	// errorLine replaces the leading error event message only, so the final
	// turn.failed boundary differs from the earlier provider diagnostic.
	errorLine string
	// running leaves every process running after its first output line.
	running bool
	// unterminated omits the newline after the final turn.failed event.
	unterminated bool
	requests     []map[string]any
}
type capacityBridge struct {
	appRuntime.AgentBridge
	fixture *capacityRuntime
}

func newCapacityRuntime(failures int) *capacityRuntime {
	return &capacityRuntime{agentExecutionRuntime: newAgentExecutionRuntime(), failures: failures}
}
func (r *capacityRuntime) OpenAgent(ctx context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	b, e := r.agentExecutionRuntime.OpenAgent(ctx, s)
	return &capacityBridge{b, r}, e
}
func (b *capacityBridge) Send(ctx context.Context, value any) error {
	raw, _ := json.Marshal(value)
	var request map[string]any
	_ = json.Unmarshal(raw, &request)
	switch request["type"] {
	case "execution.start":
		b.fixture.prepare(request)
	case "execution.subscribe", "execution.inspect":
		b.fixture.fixtureMu.Lock()
		b.fixture.requests = append(b.fixture.requests, request)
		b.fixture.fixtureMu.Unlock()
	}
	return b.AgentBridge.Send(ctx, value)
}
func (r *capacityRuntime) requested(kind string) []map[string]any {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	var matched []map[string]any
	for _, request := range r.requests {
		if request["type"] == kind {
			matched = append(matched, request)
		}
	}
	return matched
}
func (r *capacityRuntime) prepare(request map[string]any) {
	r.fixtureMu.Lock()
	defer r.fixtureMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	id := request["execution_id"].(string)
	if _, ok := r.executions[id]; ok {
		return
	}
	r.launches = append(r.launches, request)
	r.starts.Add(1)
	lines := ""
	if !r.noThread {
		lines = `{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}` + "\n"
	}
	status, code := StateSucceeded, 0
	if len(r.launches) <= r.failures {
		status, code = StateFailed, 1
		message := capacityMessage
		if len(r.messages) >= len(r.launches) {
			message = r.messages[len(r.launches)-1]
		}
		leading := message
		if r.errorLine != "" {
			leading = r.errorLine
		}
		lines += `{"type":"error","message":"` + leading + `"}` + "\n" + `{"type":"turn.failed","error":{"message":"` + message + `"}}`
		if !r.unterminated {
			lines += "\n"
		}
	} else if !r.running {
		lines += `{"type":"turn.completed"}` + "\n"
	}
	resource := "drained"
	if r.retained {
		resource = "retained"
	}
	remote := agentExecution{ID: id, Status: status, ExitCode: &code, RuntimeIncarnation: "incarnation", EarliestCursor: 1, LatestCursor: 1, ResourceState: resource, OutputComplete: true}
	if r.running {
		remote = agentExecution{ID: id, Status: StateRunning, RuntimeIncarnation: "incarnation", EarliestCursor: 1, LatestCursor: 1, ResourceState: "running"}
	}
	r.executions[id] = completeAgentExecutionProfile(remote)
	r.output[id] = []agentOutputChunk{{Cursor: 1, Stream: "stdout", Data: base64.StdEncoding.EncodeToString([]byte(lines))}}
}
func capacityRequest(key string) CreateRequest {
	return CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: key, Agent: &AgentAnnotation{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high", ConversationID: "conversation"}, Argv: []string{"codex", "exec", "--json", "-m", "gpt-6.1-sol", "-c", "model_reasoning_effort=high", "--", "Create a payment"}, Timeout: time.Hour}
}
func providerRecord(t *testing.T, s *Service, id string, want State) Record {
	t.Helper()
	for range 3000 {
		r, e := s.Get(t.Context(), "owner", id)
		if e == nil && r.Status == want {
			return r
		}
		time.Sleep(time.Millisecond)
	}
	r, _ := s.Get(t.Context(), "owner", id)
	t.Fatalf("state=%s want=%s provider=%+v", r.Status, want, r.Provider)
	return Record{}
}
func assertResumeLaunch(t *testing.T, first, retry map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(retry["argv"])
	if strings.Contains(string(raw), "Create a payment") || !strings.Contains(string(raw), "resume") || !strings.Contains(string(raw), "11111111-1111-4111-8111-111111111111") || first["execution_id"] == retry["execution_id"] || first["deadline_at"] != retry["deadline_at"] {
		t.Fatal("unsafe continuation", string(raw))
	}
}
