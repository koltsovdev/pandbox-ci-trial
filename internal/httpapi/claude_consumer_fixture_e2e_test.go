//go:build e2e

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/moby/moby/client"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func prepareClaudeConsumer(ctx context.Context, runtime *dockerRuntime.Runtime, boundary *e2eCodexLoginBoundary, record session.Record) error {
	sandbox := record.RuntimeIdentity()
	policy, err := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{Argv: []string{"node", "-e", `process.stdout.write(require('fs').readFileSync('/home/sandbox/.codex/config.toml','utf8'))`}, WorkingDir: "/workspace/repo", Timeout: 5 * time.Second})
	if err != nil {
		return err
	}
	if policy.ExitCode != 0 || !strings.Contains(string(policy.Stdout), `approval_policy = "on-request"`) || strings.Contains(string(policy.Stdout), "danger-full-access") {
		return errors.New("Claude permission consent changed Codex generated configuration")
	}
	result, err := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{Argv: []string{"node", "-e", `process.stdout.write(require('fs').readFileSync('/home/sandbox/.claude/settings.json','utf8'))`}, WorkingDir: "/workspace/repo", Timeout: 5 * time.Second})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return errors.New("Claude settings unavailable")
	}
	var settings map[string]any
	if err = json.Unmarshal(result.Stdout, &settings); err != nil {
		return err
	}
	settings["env"] = map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:18084", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"}
	encoded, _ := json.Marshal(settings)
	if err = runtime.PutFile(ctx, sandbox, "/home/sandbox/.claude/settings.json", encoded, 0600); err != nil {
		return err
	}
	source, err := os.ReadFile(filepath.Join(filepath.Dir(os.Getenv("PANDBOX_TEST_EXTERNAL_PROVIDER_SOURCE")), "claude-provider.mjs"))
	if err != nil {
		return err
	}
	created, err := boundary.docker.ExecCreate(ctx, record.ContainerID, client.ExecCreateOptions{User: "sandbox", Cmd: []string{"node", "--input-type=module", "-e", string(source)}})
	if err != nil {
		return err
	}
	_, err = boundary.docker.ExecStart(ctx, created.ID, client.ExecStartOptions{Detach: true})
	return err
}

func controlClaudeConsumerProvider(ctx context.Context, runtime *dockerRuntime.Runtime, sandbox appRuntime.Sandbox, operation, turn string) ([]byte, error) {
	path := "/state"
	if operation == "release-claude" {
		switch turn {
		case "claude-consumer-first", "claude-consumer-next", "claude-consumer-return":
			path = "/release?turn=" + turn
		default:
			return nil, errors.New("Claude fixture turn required")
		}
	}
	result, err := appRuntime.RunManaged(ctx, runtime, sandbox, appRuntime.RunRequest{Argv: []string{"node", "-e", `fetch('http://127.0.0.1:18084'+process.argv[1]).then(async r=>{if(!r.ok)process.exit(1);process.stdout.write(await r.text())}).catch(()=>process.exit(1))`, path}, WorkingDir: "/tmp", Timeout: 5 * time.Second})
	if err != nil || result.ExitCode != 0 || !json.Valid(result.Stdout) {
		return nil, errors.New("Claude provider control failed")
	}
	return result.Stdout, nil
}
