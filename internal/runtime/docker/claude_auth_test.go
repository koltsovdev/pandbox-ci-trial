package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	volumetypes "github.com/moby/moby/api/types/volume"
	"github.com/moby/moby/client"
)

func TestClaudePublicationTombstoneFencesLateToken(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".lock"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(root)
	script := strings.Replace(claudePublishScript, "'/projection'", string(quoted), 1)
	// The fixture runs as the test user; production uses the fixed sandbox UID.
	script = strings.Replace(script, "fs.chownSync(dir+'/token',1000,1000)", "fs.chownSync(dir+'/token',process.getuid(),process.getgid())", 1)
	publish := func(revision int64, token string) {
		t.Helper()
		// Like PublishClaudeAuth, always send validated settings.
		input, _ := json.Marshal(map[string]any{"revision": revision, "token": token, "settings": appRuntime.DefaultClaudeContextSettings()})
		cmd := exec.Command(node, "-e", script)
		cmd.Stdin = bytes.NewReader(input)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("publication failed: %v %s", err, output)
		}
	}
	publish(1, "first")
	publish(3, "")
	publish(2, "late-secret")
	publish(3, "same-revision-secret")
	if _, err = os.ReadFile(filepath.Join(root, "current", "token")); !os.IsNotExist(err) {
		t.Fatal("late writer resurrected disconnected token", err)
	}
	revision, err := os.ReadFile(filepath.Join(root, "current", "revision"))
	if err != nil || string(revision) != "3" {
		t.Fatal(string(revision), err)
	}
	publish(4, "replacement")
	token, err := os.ReadFile(filepath.Join(root, "current", "token"))
	if err != nil || string(token) != "replacement" {
		t.Fatal("replacement not visible", err)
	}
	stat, err := os.Stat(filepath.Join(root, "current", "token"))
	if err != nil || stat.Mode().Perm() != 0600 {
		t.Fatal("token permissions", err)
	}
}

func TestRestoredClaudePublicationRequiresExactReadback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".lock"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(root)
	script := strings.Replace(claudePublishScript, "'/projection'", string(quoted), 1)
	script = strings.Replace(script, "fs.chownSync(dir+'/token',1000,1000)", "fs.chownSync(dir+'/token',process.getuid(),process.getgid())", 1)
	settings := appRuntime.DefaultClaudeContextSettings()
	publish := func(revision int64, token string, verify bool, policy appRuntime.ClaudeContextSettings) bool {
		t.Helper()
		input, _ := json.Marshal(map[string]any{"revision": revision, "token": token, "verify": verify, "settings": policy})
		cmd := exec.CommandContext(t.Context(), node, "-e", script)
		cmd.Stdin = bytes.NewReader(input)
		return cmd.Run() == nil
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if !publish(7, "fixture-active", true, settings) {
			t.Fatalf("the exact restored publication failed on attempt %d", attempt)
		}
	}
	changed := settings
	changed.Threshold += 100000
	if publish(6, "fixture-obsolete", true, settings) || publish(7, "", true, settings) ||
		publish(7, "fixture-obsolete", true, settings) || publish(7, "fixture-active", true, changed) {
		t.Fatal("a stale or conflicting publication was verified")
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if !publish(8, "", true, settings) {
			t.Fatalf("the exact disconnected state failed verification on attempt %d", attempt)
		}
	}
	if !publish(7, "fixture-late", false, settings) {
		t.Fatal("the ordinary stale-writer behavior changed")
	}
	if _, err := os.Stat(filepath.Join(root, "current", "token")); !os.IsNotExist(err) {
		t.Fatal("a late writer resurrected the disconnected token", err)
	}
	foreign := t.TempDir()
	if err := os.WriteFile(filepath.Join(foreign, "revision"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(root, "current")
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreign, current); err != nil {
		t.Fatal(err)
	}
	if publish(9, "", true, settings) {
		t.Fatal("a projection with a foreign current pointer was accepted")
	}
	target, err := os.Readlink(current)
	if err != nil || target != foreign {
		t.Fatal("the foreign pointer changed", err)
	}

}

type claudeRestoreOptionsEngine struct {
	*cacheEngine
	options client.ContainerCreateOptions
}

var errObservedClaudeCreate = errors.New("fixture observed the exact publisher container options")

func (e *claudeRestoreOptionsEngine) ContainerCreate(_ context.Context, options client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	e.options = options
	return client.ContainerCreateResult{}, errObservedClaudeCreate
}

func (*claudeRestoreOptionsEngine) ContainerAttach(context.Context, string, client.ContainerAttachOptions) (client.ContainerAttachResult, error) {
	panic("the fixture stops before attachment")
}

func TestClaudeRestorePublisherCanReadTheSandboxOwnedToken(t *testing.T) {
	volumes := &cacheEngine{failureEngine: &failureEngine{}, volumes: make(map[string]volumetypes.Volume)}
	docker := &claudeRestoreOptionsEngine{cacheEngine: volumes}
	runtime := &Runtime{engine: docker, installationID: "installation", mutationCtx: t.Context()}
	settings := appRuntime.DefaultClaudeContextSettings()
	for _, verify := range []bool{false, true} {
		err := runtime.publishClaudeAuth(t.Context(), "fixture-image", "owner", 1, []byte("fixture-token"), settings, verify)
		var failure *claudePublicationError
		if !errors.As(err, &failure) || failure.stage != "create" || failure.cause != errObservedClaudeCreate {
			t.Fatalf("did not observe the publisher container: %v", err)
		}
		host := docker.options.HostConfig
		expected := []string{"CHOWN"}
		if verify {
			expected = append(expected, "DAC_READ_SEARCH")
		}
		if !slices.Equal(host.CapAdd, expected) || !slices.Equal(host.CapDrop, []string{"ALL"}) ||
			docker.options.Config.User != "root" || !host.ReadonlyRootfs || host.NetworkMode != "none" ||
			!strings.Contains(docker.options.Config.Cmd[5], "fs.chownSync(dir+'/token',1000,1000)") {
			t.Fatalf("restore readback permissions or publisher isolation changed: verify=%t", verify)
		}
	}
}

// Node prints the input of a failed parse. A token whose transfer was cut must
// not reach the helper's output, which outlives the container in its log.
func TestClaudePublicationNeverPrintsACutToken(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	const secret = "sk-ant-cut-secret"
	whole, _ := json.Marshal(map[string]any{"revision": 1, "token": secret, "settings": appRuntime.DefaultClaudeContextSettings()})
	for cut := range len(whole) {
		// Every place around and inside the token, and a few others.
		if cut%16 != 0 && !bytes.Contains(whole[:cut], []byte("sk-")) {
			continue
		}
		cmd := exec.Command(node, "-e", claudePublishScript)
		cmd.Stdin = bytes.NewReader(whole[:cut])
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || len(output) != 0 {
			t.Fatalf("cut at %d: %v, output %q", cut, err, output)
		}
	}
	for _, input := range []string{"null", "[]", secret} {
		cmd := exec.Command(node, "-e", claudePublishScript)
		cmd.Stdin = strings.NewReader(input)
		if output, err := cmd.CombinedOutput(); err == nil || len(output) != 0 {
			t.Fatalf("%q: %v, output %q", input, err, output)
		}
	}
}
