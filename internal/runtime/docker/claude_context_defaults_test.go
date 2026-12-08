package docker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeLauncherDefaultsForGenerationPublishedBeforeContextSettings(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	projection := filepath.Join(root, "projection")
	generation := filepath.Join(projection, "generation-7")
	if err := os.MkdirAll(generation, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// This is the on-disk format of a generation published before context.json.
	write(filepath.Join(projection, ".lock"), "")
	write(filepath.Join(generation, "token"), "fixture-token")
	write(filepath.Join(generation, "revision"), "7")
	if err := os.Symlink(generation, filepath.Join(projection, "current")); err != nil {
		t.Fatal(err)
	}
	launcherPath := os.Getenv("PANDBOX_TEST_CLAUDE_LAUNCHER")
	if launcherPath == "" {
		launcherPath = "../../../images/sandbox-base/pandbox-claude-launch"
	}
	launcher, err := os.ReadFile(launcherPath)
	if err != nil {
		t.Fatal(err)
	}
	runtime := os.Getenv("PANDBOX_TEST_CLAUDE_RUNTIME")
	if runtime == "" {
		runtime = "../../../runtime-agent/src"
	}
	runtime, err = filepath.Abs(runtime)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ReplaceAll(string(launcher), "/var/lib/pandbox-claude-auth", projection)
	body = strings.ReplaceAll(body, "/usr/local/bin/node", node)
	body = strings.ReplaceAll(body, "/opt/pandbox/runtime/claude-headless.mjs", filepath.Join(runtime, "claude-headless.mjs"))
	body = strings.ReplaceAll(body, "/opt/pandbox/runtime/claude-context-terminal.mjs", filepath.Join(runtime, "claude-context-terminal.mjs"))
	body = strings.ReplaceAll(body, "/opt/pandbox/runtime/claude-liveness.mjs", filepath.Join(root, "identity.mjs"))
	write(filepath.Join(root, "launch"), body)
	write(filepath.Join(root, "identity.mjs"), `process.stdout.write('fixture-identity')`)
	write(filepath.Join(root, "claude"), "#!/usr/bin/env node\nprocess.stdout.write(JSON.stringify(process.argv.slice(2)));\n")
	for _, headless := range []bool{true, false} {
		t.Run(map[bool]string{true: "headless", false: "terminal"}[headless], func(t *testing.T) {
			home := t.TempDir()
			args := []string{filepath.Join(root, "launch")}
			if headless {
				args = append(args, "-p")
			}
			cmd := exec.CommandContext(t.Context(), "sh", args...)
			cmd.Env = append(os.Environ(), "HOME="+home, "CLAUDE_CONFIG_DIR="+filepath.Join(home, ".claude"), "PATH="+root+":"+os.Getenv("PATH"), "PANDBOX_CLAUDE_CONTEXT_SOCKET=")
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatal(err, string(output))
			}
			settingsPath := filepath.Join(home, ".claude", "settings.json")
			if headless {
				if string(output) != `["-p","--autocompact","400000"]` {
					t.Fatal(string(output))
				}
				if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
					t.Fatal("headless touched user settings", err)
				}
			} else {
				if string(output) != `[]` {
					t.Fatal(string(output))
				}
				data, err := os.ReadFile(settingsPath)
				if err != nil {
					t.Fatal(err)
				}
				var settings map[string]any
				if err := json.Unmarshal(data, &settings); err != nil || settings["autoCompactWindow"] != float64(400000) {
					t.Fatal(string(data), err)
				}
			}
		})
	}
}
