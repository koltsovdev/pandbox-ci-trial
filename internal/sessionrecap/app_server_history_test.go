package sessionrecap

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/recap"
	"github.com/koltsovdev/pandbox/internal/session"
)

func TestCodexAppServerFirstRecap(t *testing.T) {
	const primaryID = "01a204c5-00c7-7460-ae36-9a0772c7426d"
	const peerID = "01a204c5-97b1-7613-a481-ea7fa561efa2"
	const primaryHistory = "User: Verify the session recap fixture.\n\nAssistant: echo: Verify the session recap fixture."
	const peerHistory = "User: Check the recap from the peer thread.\n\nAssistant: echo: Check the recap from the peer thread."
	home := t.TempDir()
	sessions := filepath.Join(home, ".codex", "sessions", "2026", "11", "22")
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	// Selected rollout rows from two Codex 0.171.0 app-server turns against
	// the repository's loopback Responses fixture.
	for id, name := range map[string]string{
		primaryID: "codex-0171-app-server.jsonl",
		peerID:    "codex-0171-app-server-peer.jsonl",
	} {
		data, err := os.ReadFile(filepath.Join("fixtures", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sessions, "rollout-"+id+".jsonl"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name, history string
		peer          recap.AgentSource
	}{
		{name: "solo", history: primaryHistory},
		{name: "pair", history: "Primary:\n" + primaryHistory + "\n\nPeer:\n" + peerHistory,
			peer: recap.AgentSource{Kind: "codex", Thread: peerID, Generation: 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &conversationRecapRepo{
				recapRepo: recapRepo{sandbox: session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, RuntimeReachable: true, LaunchMode: session.LaunchHeadless}},
				source: recap.ConversationSource{ID: "room", Primary: recap.AgentSource{Kind: "codex", Thread: primaryID, Generation: 1},
					Peer: test.peer},
			}
			w := Worker{Repository: repo, Runtime: recapHomeRuntime{home: home, t: t},
				Now: func() time.Time { return time.Date(2026, 11, 22, 19, 40, 0, 0, time.UTC) },
				generateSummary: func(_ context.Context, _ session.Record, source recap.Source, previous *recap.Record) (string, error) {
					if source.ThreadID != primaryID || source.Completed != 1 || source.Busy || source.History != test.history || previous != nil {
						t.Fatalf("unexpected first recap source: %+v", source)
					}
					return "Checking the session recap.", nil
				}}
			for range 2 {
				if err := w.scanSession(t.Context(), repo.sandbox); err != nil {
					t.Fatal(err)
				}
			}
			if value := repo.sandbox.Recap; repo.saves != 1 || value == nil || value.ThreadID != primaryID || value.CadenceBucket != 0 {
				t.Fatalf("the first app-server turn did not publish one recap: saves=%d recap=%+v", repo.saves, value)
			}
		})
	}
}

func TestClaudeSplitFinalAnswerPublishesMixedPairRecap(t *testing.T) {
	const primaryID = "01a204c5-00c7-7460-ae36-9a0772c7426d"
	home := t.TempDir()
	codex := filepath.Join(home, ".codex", "sessions")
	claude := filepath.Join(home, ".claude", "projects", "workspace")
	for _, dir := range []string{codex, claude} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	fixture, err := os.ReadFile("fixtures/codex-0171-app-server.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codex, "rollout-"+primaryID+".jsonl"), fixture, 0600); err != nil {
		t.Fatal(err)
	}
	writeClaudeSplitTranscript(t, filepath.Join(claude, fixtureThread+".jsonl"))
	repo := &conversationRecapRepo{
		recapRepo: recapRepo{sandbox: session.Record{ID: "sandbox", OwnerID: "owner", Status: session.StateReady, RuntimeReachable: true, LaunchMode: session.LaunchHeadless}},
		source: recap.ConversationSource{ID: "room", Primary: recap.AgentSource{Kind: "codex", Thread: primaryID, Generation: 1},
			Peer: recap.AgentSource{Kind: "claude", Thread: fixtureThread, Generation: 1}},
	}
	w := Worker{Repository: repo, Runtime: recapHomeRuntime{home: home, t: t},
		Now: func() time.Time { return time.Date(2026, 11, 22, 19, 41, 0, 0, time.UTC) },
		generateSummary: func(_ context.Context, _ session.Record, source recap.Source, _ *recap.Record) (string, error) {
			if source.Busy || !strings.Contains(source.History, "Peer:\nUser: Check the other provider") ||
				!strings.Contains(source.History, "The other provider passed") || strings.Contains(source.History, "PRIVATE") {
				t.Fatal("missing or unsafe mixed provider evidence")
			}
			return "Checked both participant transcripts.", nil
		}}
	if err := w.scanSession(t.Context(), repo.sandbox); err != nil {
		t.Fatal(err)
	}
	result := repo.sandbox.Recap
	if repo.saves != 1 || result == nil || result.Cadence == nil || result.Cadence.Count != 1 {
		t.Fatal("mixed pair did not publish")
	}
}

func writeClaudeSplitTranscript(t *testing.T, path string) {
	t.Helper()
	var data strings.Builder
	writer := json.NewEncoder(&data)
	for i, block := range []struct{ role, message, stop, kind, text string }{
		{"user", "prompt", "", "text", "Check the other provider"},
		{"assistant", "tool", "tool_use", "thinking", "PRIVATE"},
		{"assistant", "tool", "tool_use", "tool_use", "PRIVATE"},
		{"assistant", "final", "end_turn", "thinking", "PRIVATE"},
		{"assistant", "final", "end_turn", "text", "The other provider passed"},
		{"assistant", "final", "end_turn", "text", "Deployment is pending"},
	} {
		message := map[string]any{"role": block.role, "id": block.message, "stop_reason": block.stop,
			"content": []map[string]string{{"type": block.kind, "text": block.text}}}
		row := map[string]any{"type": block.role, "sessionId": fixtureThread, "uuid": i,
			"timestamp": "2026-11-22T19:40:30Z", "message": message}
		if err := writer.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte(data.String()), 0600); err != nil {
		t.Fatal(err)
	}
}
