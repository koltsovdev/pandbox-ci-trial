package sessionrecap

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/recap"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type recapHomeRuntime struct {
	appRuntime.AgentRuntime
	home string
	t    *testing.T
}

func (r recapHomeRuntime) RunReadOnly(ctx context.Context, _ appRuntime.Sandbox, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	// Docker exec inherits supervisor HOME=/root despite User=sandbox. Only
	// the explicit payload-home override makes the same production script work.
	home := "/root"
	for _, entry := range request.Environment {
		if entry == "HOME=/home/sandbox" {
			home = r.home
		}
	}
	args := request.Argv[slices.Index(request.Argv, "--input-type=module"):]
	cmd := exec.CommandContext(ctx, "node", args...)
	cmd.Env = append(os.Environ(), "HOME="+home, "CODEX_HOME="+filepath.Join(home, ".codex"))
	out, err := cmd.Output()
	return appRuntime.RunResult{Stdout: out}, err
}
func TestClaudeFirstAnswerRecapReadsPayloadHomeUnderRootSupervisor(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-workspace-repo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, message := range []struct{ role, text string }{{"user", "Fix login"}, {"assistant", "Login fixed"}} {
		response := map[string]any{"role": message.role, "content": message.text}
		if message.role == "assistant" {
			response["stop_reason"] = "end_turn"
		}
		row, _ := json.Marshal(map[string]any{"sessionId": fixtureThread, "type": message.role, "uuid": message.role, "timestamp": "2026-10-28T12:00:00Z", "message": response})
		rows = append(rows, string(row))
	}
	if err := os.WriteFile(filepath.Join(dir, fixtureThread+".jsonl"), []byte(strings.Join(rows, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	repo := &recapRepo{sandbox: session.Record{ID: "claude-headless", OwnerID: "owner", LaunchMode: session.LaunchHeadless, AgentSelection: &session.AgentSelection{Kind: "claude"}}, executions: []execution.Record{{ID: "first-answer", Agent: &execution.AgentAnnotation{Kind: "claude", ConversationID: fixtureThread}}}}
	generated := 0
	w := &Worker{Repository: repo, Runtime: recapHomeRuntime{home: home, t: t}, generateSummary: func(_ context.Context, _ session.Record, source recap.Source, _ *recap.Record) (string, error) {
		generated++
		if source.Completed != 1 || source.Busy || source.History != "User: Fix login\n\nAssistant: Login fixed" {
			t.Fatal(source)
		}
		return "Login fixed.", nil
	}}
	for range 2 {
		if err := w.scanSession(t.Context(), repo.sandbox); err != nil {
			t.Fatal(err)
		}
	}
	if generated != 1 || repo.saves != 1 || repo.sandbox.Recap == nil || repo.sandbox.Recap.Summary != "Login fixed." {
		t.Fatal(generated, repo.saves, repo.sandbox.Recap)
	}
}
