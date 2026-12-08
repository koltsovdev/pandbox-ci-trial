package execution

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/koltsovdev/pandbox/internal/session"
)

type claudeWindowRepo struct {
	*executionRepo
	window  *ClaudeWindow
	err     error
	lookups [][2]string
}

func (r *claudeWindowRepo) LatestClaudeWindow(_ context.Context, owner, model string) (*ClaudeWindow, error) {
	r.lookups = append(r.lookups, [2]string{owner, model})
	return r.window, r.err
}

func TestClaudeWindowHintDispatchIsDisplayOnlyAndLookupFailureIsNonfatal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		agent    *AgentAnnotation
		fail     bool
		want     bool
		noSource bool
	}{
		{"claude", &AgentAnnotation{Kind: "claude", Model: "main"}, false, true, false},
		{"lookup failure", &AgentAnnotation{Kind: "claude", Model: "main"}, true, false, false},
		{"codex", &AgentAnnotation{Kind: "codex", Model: "main"}, false, false, false},
		{"plain execution", nil, false, false, false},
		{"repository without window source", &AgentAnnotation{Kind: "claude", Model: "main"}, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := newAgentExecutionRuntime()
			sessions, _ := session.NewService(&executionSessionRepo{record: agentSessionRecord()}, runtime, executionProvisioner{}, executionImages{})
			repo := &claudeWindowRepo{executionRepo: &executionRepo{records: map[string]Record{}, keys: map[string]string{}}, window: &ClaudeWindow{Model: "provider-main", Window: 1000000}}
			if tc.fail {
				repo.err = errors.New("lookup unavailable")
			}
			var repository Repository = repo
			if tc.noSource {
				repository = repo.executionRepo
			}
			service, _ := NewService(repository, sessions, runtime, 2, slog.New(slog.NewTextHandler(io.Discard, nil)))
			t.Cleanup(func() { _ = service.Shutdown(context.Background()) })
			request := CreateRequest{OwnerID: "owner", SessionID: "session", IdempotencyKey: "hint", Argv: []string{"/bin/true"}, Agent: tc.agent}
			first, err := service.Create(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			waitAgentState(t, service, first.ID, StateSucceeded)
			runtime.mu.Lock()
			sent := runtime.startRequests[0]
			runtime.mu.Unlock()
			hint, present := sent["claude_window"]
			if present != tc.want {
				t.Fatalf("hint = %v, want present %v", hint, tc.want)
			}
			if tc.want && !reflect.DeepEqual(hint, map[string]any{"model": "provider-main", "window": float64(1000000)}) {
				t.Fatal(hint)
			}
			if !tc.noSource && tc.agent != nil && tc.agent.Kind == "claude" {
				if !reflect.DeepEqual(repo.lookups, [][2]string{{"owner", "main"}}) {
					t.Fatal(repo.lookups)
				}
			} else if len(repo.lookups) != 0 {
				t.Fatal("unexpected window lookup", repo.lookups)
			}
			if sent["spec_fingerprint"] != first.SpecFingerprint {
				t.Fatal("hint changed execution identity")
			}
			repo.window.Window = 200000
			replay, err := service.Create(t.Context(), request)
			if err != nil || replay.ID != first.ID {
				t.Fatal(replay, err)
			}
			if runtime.starts.Load() != 1 {
				t.Fatal("hint changed idempotent replay")
			}
		})
	}
}

func TestClaudeContextAndCompactSurviveStreamReplayAndTerminalProjection(t *testing.T) {
	var c ClaudeContext
	if err := json.Unmarshal([]byte(`{"used":100000,"window":1000000,"threshold":400000,"percentage_base":"threshold","limit":400000,"percentage":25}`), &c); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString([]byte(`{"type":"compact","occurrence_id":"12345678-1234-1234-1234-123456789abc","trigger":"auto","threshold":400000}`))
	fixture := &streamFixture{page: func(int, uint64) agentSubscriptionMessage {
		page := streamPage(StateSucceeded, 1, 1, agentOutputChunk{Cursor: 1, Stream: "claude", Data: data})
		page.Execution.ClaudeContext = &c
		return page
	}}
	record := streamRecord()
	after := uint64(0)
	var kinds []string
	if err := readAgentStream(t.Context(), fixture, record, &after, func(frame StreamFrame) error {
		kinds = append(kinds, frame.Kind)
		if frame.State != nil && !reflect.DeepEqual(frame.State.ClaudeContext, &c) {
			t.Fatal("stream discarded context", frame.State)
		}
		if frame.Output != nil && (frame.Output.Stream != "claude" || frame.Output.Data != data) {
			t.Fatal(frame.Output)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(kinds, []string{"state", "output", "caught_up", "terminal"}) || after != 1 {
		t.Fatal(kinds, after)
	}
	repo := &executionRepo{records: map[string]Record{record.ID: record}}
	service := &Service{repository: repo, mutationCtx: context.Background()}
	remote := agentExecution{ID: record.ID, Status: StateSucceeded, RuntimeIncarnation: record.RuntimeIncarnation, ClaudeContext: &c, LatestCursor: 1, OutputComplete: true}
	projected, err := service.applyAgentProjection(t.Context(), record, remote)
	if err != nil || !reflect.DeepEqual(projected.ClaudeContext, &c) {
		t.Fatal(projected, err)
	}
	// Root completion may precede the final context/output checkpoint.
	projected.ClaudeContext = nil
	repo.records[record.ID] = projected
	restored, err := service.applyAgentProjection(t.Context(), projected, remote)
	if err != nil || !reflect.DeepEqual(restored.ClaudeContext, &c) {
		t.Fatal(restored, err)
	}
}
