package docker

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeLauncherPinsCredentialGenerationDuringReplacement(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	projection := filepath.Join(root, "projection")
	if err = os.Mkdir(projection, 0755); err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(projection)
	script := strings.Replace(claudePublishScript, "'/projection'", string(quoted), 1)
	script = strings.Replace(script, "fs.chownSync(dir+'/token',1000,1000)", "fs.chownSync(dir+'/token',process.getuid(),process.getgid())", 1)
	publish := func(revision int, token string) *exec.Cmd {
		input, _ := json.Marshal(map[string]any{"revision": revision, "token": token, "settings": map[string]any{"auto_compact": true, "threshold": 300000 + revision*100000, "percentage_base": "threshold"}})
		cmd := exec.CommandContext(t.Context(), flock, "-x", filepath.Join(projection, ".lock"), node, "-e", script)
		cmd.Stdin = bytes.NewReader(input)
		return cmd
	}
	if out, err := publish(1, "first").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	launcherPath := os.Getenv("PANDBOX_TEST_CLAUDE_LAUNCHER")
	if launcherPath == "" {
		launcherPath = "../../../images/sandbox-base/pandbox-claude-launch"
	}
	launcher, err := os.ReadFile(launcherPath)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ReplaceAll(string(launcher), "/var/lib/pandbox-claude-auth", projection)
	body = strings.ReplaceAll(body, "/usr/local/bin/node", node)
	body = strings.ReplaceAll(body, "/opt/pandbox/runtime/claude-headless.mjs", filepath.Join(root, "capture.mjs"))
	// Pause the real launcher after resolving the pointer, before reading the token.
	// The writer must be unable to remove that selected generation until released.
	body = strings.Replace(body, "CLAUDE_CODE_OAUTH_TOKEN=$(cat", `touch "$BARRIER/reading"
while [ ! -f "$BARRIER/release" ]; do sleep 0.01; done
CLAUDE_CODE_OAUTH_TOKEN=$(cat`, 1)
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("launch", body)
	write("capture.mjs", `process.stdout.write(JSON.stringify([process.env.CLAUDE_CODE_OAUTH_TOKEN,process.env.PANDBOX_CLAUDE_AUTH_REVISION,JSON.parse(process.env.PANDBOX_CLAUDE_CONTEXT_SETTINGS)]));`)
	reader := exec.CommandContext(t.Context(), "sh", filepath.Join(root, "launch"), "-p")
	reader.Env = append(os.Environ(), "BARRIER="+root)
	var output bytes.Buffer
	reader.Stdout = &output
	reader.Stderr = &output
	if err = reader.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Process.Kill() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "reading")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("launcher did not reach token read")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = exec.Command(flock, "-n", "-x", filepath.Join(projection, ".lock"), "true").Run(); err == nil {
		t.Fatal("reader did not pin generation")
	}
	writer := publish(2, "second")
	if err = writer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Process.Kill() }()
	write("release", "")
	if err = reader.Wait(); err != nil || output.String() != `["first","1",{"auto_compact":true,"percentage_base":"threshold","threshold":400000}]` {
		t.Fatal(err, output.String())
	}
	if err = writer.Wait(); err != nil {
		t.Fatal(err)
	}
	fresh := exec.CommandContext(t.Context(), "sh", filepath.Join(root, "launch"), "-p")
	fresh.Env = reader.Env
	if out, err := fresh.CombinedOutput(); err != nil || string(out) != `["second","2",{"auto_compact":true,"percentage_base":"threshold","threshold":500000}]` {
		t.Fatal(err, string(out))
	}
}
