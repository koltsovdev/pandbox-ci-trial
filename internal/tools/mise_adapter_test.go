package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

type recordedMiseCommand struct {
	calls [][]string
}

type fixtureMiseLockCommand struct {
	lock []byte
}

func (fixtureMiseLockCommand) Run(context.Context, []string) ([]byte, error) {
	return nil, errors.New("unexpected mise invocation")
}

func (c fixtureMiseLockCommand) Lock(context.Context, []byte, string) (MiseLockBundle, error) {
	return MiseLockBundle{Lock: c.lock}, nil
}

const incompleteGitHubCLILock = `lockfile_version = 3

[[tools."aqua:cli/cli"]]
version = "2.105.0"
backend = "aqua:cli/cli"
specifiers = ["2.105.0"]

[tools."aqua:cli/cli"."platforms.linux-x64"]
provenance = "github-attestations"
`
const completeGitHubCLILock = incompleteGitHubCLILock + `checksum = "sha256:79e7ab5db738c48777b696e374f8b428f0647debfb424f44d2f426370407fe2f"
url = "https://github.com/cli/cli/releases/download/v2.105.0/gh_2.105.0_linux_amd64.tar.gz"
`

func TestMiseFreezeRejectsIncompleteGitHubCLIPlatformLock(t *testing.T) {
	selected := []environment.Tool{{ID: "github-cli", Version: "2.105.0", Backend: "aqua:cli/cli"}}
	armLock := strings.NewReplacer("linux-x64", "linux-arm64", "linux_amd64", "linux_arm64").Replace(completeGitHubCLILock)
	for _, tc := range []struct {
		name     string
		lock     string
		platform string
		wantOK   bool
	}{
		{name: "only provenance", lock: incompleteGitHubCLILock, platform: "linux/amd64"},
		{name: "wrong platform", lock: completeGitHubCLILock, platform: "linux/arm64"},
		{name: "wrong version", lock: strings.ReplaceAll(completeGitHubCLILock, "2.105.0", "2.104.0"), platform: "linux/amd64"},
		{name: "wrong backend", lock: strings.ReplaceAll(completeGitHubCLILock, `backend = "aqua:cli/cli"`, `backend = "github:cli/cli"`), platform: "linux/amd64"},
		{name: "invalid checksum", lock: strings.Replace(completeGitHubCLILock, "sha256:79e7", "sha256:zzzz", 1), platform: "linux/amd64"},
		{name: "non-HTTPS source", lock: strings.Replace(completeGitHubCLILock, "https://", "http://", 1), platform: "linux/amd64"},
		{name: "amd64 source without API URL", lock: completeGitHubCLILock, platform: "linux/amd64", wantOK: true},
		{name: "arm64 source without API URL", lock: armLock, platform: "linux/arm64", wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, err := (MiseAdapter{Command: fixtureMiseLockCommand{lock: []byte(tc.lock)}}).FreezeInput(t.Context(), selected, tc.platform)
			if tc.wantOK {
				if err != nil || len(input.Lock) == 0 {
					t.Fatalf("complete GitHub CLI lock was rejected: %v", err)
				}
				return
			}
			var response *MiseCommandError
			if !errors.As(err, &response) || response.Kind != miseFailureResponse || len(input.Lock) != 0 {
				t.Fatalf("incomplete GitHub CLI lock was not rejected as an invalid response: lock_bytes=%d, err=%v", len(input.Lock), err)
			}
		})
	}
}

func TestMiseFreezeRejectsPythonWithoutVerifiedPlatformArtifact(t *testing.T) {
	selection := []environment.Tool{{ID: "python", Version: "3.13.12", Backend: "core:python"}}
	validLock := []byte(`# @generated
lockfile_version = 3

[[tools.python]]
version = "3.13.12"
backend = "core:python"
specifiers = ["3.13.12"]

[tools.python."platforms.linux-x64"]
checksum = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
url = "https://example.invalid/python.tar.gz"
provenance = "github-attestations"
`)
	for _, tc := range []struct {
		name, issue string
		lock        []byte
	}{
		{name: "empty lock", issue: "selection_missing", lock: []byte("lockfile_version = 3\n\n[tools]\n")},
		{name: "different version", issue: "selection_missing", lock: []byte(strings.ReplaceAll(string(validLock), "3.13.12", "3.13.0"))},
		{name: "different target platform", issue: "platform_missing", lock: []byte(strings.ReplaceAll(string(validLock), "linux-x64", "linux-arm64"))},
		{name: "missing URL", issue: "url_missing", lock: bytes.ReplaceAll(validLock, []byte("url = \"https://example.invalid/python.tar.gz\"\n"), nil)},
		{name: "invalid URL", issue: "url_invalid", lock: bytes.ReplaceAll(validLock, []byte("https://"), []byte("http://"))},
		{name: "missing checksum", issue: "checksum_missing", lock: bytes.ReplaceAll(validLock, []byte("checksum = \"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n"), nil)},
		{name: "invalid checksum", issue: "checksum_invalid", lock: bytes.ReplaceAll(validLock, []byte("sha256:"), []byte("sha512:"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := append([]environment.Tool(nil), selection...)
			_, err := (MiseAdapter{Command: fixtureMiseLockCommand{lock: tc.lock}}).FreezeInput(t.Context(), selected, "linux/amd64")
			var typed *MiseCommandError
			if !errors.As(err, &typed) || typed.Kind != miseFailureUnsupported || typed.Stage != "lock" || typed.Backend != "core:python" || typed.Version != selected[0].Version || typed.TargetPlatform != "linux/amd64" || typed.LockIssue != tc.issue {
				t.Fatalf("unavailable Python artifact was not classified by selection and platform: %+v, %v", typed, err)
			}
			if strings.Contains(err.Error(), "example.invalid") || strings.Contains(err.Error(), "012345") {
				t.Fatalf("lock contents escaped the typed failure: %v", err)
			}
		})
	}

	selected := []environment.Tool{{ID: "python", Version: "3.13.12", Backend: "core:python"}}
	if _, err := (MiseAdapter{Command: fixtureMiseLockCommand{lock: validLock}}).FreezeInput(t.Context(), selected, "linux/amd64"); err != nil {
		t.Fatalf("verified Python artifact lock was rejected: %v", err)
	}
}

func TestMiseFreezeServiceOnlyProfileDoesNotInvokeToolLocker(t *testing.T) {
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		input, err := (MiseAdapter{}).FreezeInput(t.Context(), nil, platform)
		if err != nil || string(input.Config) != "[tools]\n" || string(input.Lock) != "lockfile_version = 3\n" || len(input.DependencyLocks) != 0 {
			t.Fatalf("empty tools on %s: %+v, %v", platform, input, err)
		}
	}
	if _, err := (MiseAdapter{}).FreezeInput(t.Context(), nil, "windows/amd64"); err == nil {
		t.Fatal("unsupported platform accepted")
	}
}

func TestMiseDependencyLockMustMatchFrozenNPMGraph(t *testing.T) {
	base := ".mise/locks/npm-openai-codex/0.157.0"
	graph := []byte("integrity: sha512-frozen\n")
	digest := sha256.Sum256(graph)
	input := MiseFrozenInput{
		Lock: []byte(fmt.Sprintf("aube = { path = %q, digest = %q }\n", base, "sha256:"+hex.EncodeToString(digest[:]))),
		DependencyLocks: map[string][]byte{
			base + "/package.json":   []byte(`{"name":"mise-npm-install"}`),
			base + "/aube-lock.yaml": graph,
		},
	}
	if err := validateMiseDependencyLocks(input); err != nil {
		t.Fatal(err)
	}
	delete(input.DependencyLocks, base+"/package.json")
	if err := validateMiseDependencyLocks(input); err == nil {
		t.Fatal("missing transitive package input was accepted")
	}
	input.DependencyLocks[base+"/package.json"] = []byte(`{"name":"mise-npm-install"}`)
	input.DependencyLocks[base+"/aube-lock.yaml"] = []byte("changed")
	if err := validateMiseDependencyLocks(input); err == nil {
		t.Fatal("changed transitive lock was accepted")
	}
	input.Lock = []byte(`aube = { path = "../../outside", digest = "sha256:` + hex.EncodeToString(digest[:]) + `" }`)
	if err := validateMiseDependencyLocks(input); err == nil {
		t.Fatal("lock path outside the build context was accepted")
	}
}

func TestLocalMiseLockCapturesPackageInputsBeforeRemovingTemporaryDirectory(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "mise")
	graph := []byte("frozen graph\n")
	digest := sha256.Sum256(graph)
	script := fmt.Sprintf("#!/bin/sh\nmkdir -p .mise/locks/npm-openai-codex/0.157.0\nprintf 'frozen graph\\n' > .mise/locks/npm-openai-codex/0.157.0/aube-lock.yaml\nprintf '{\"name\":\"mise-npm-install\"}' > .mise/locks/npm-openai-codex/0.157.0/package.json\nprintf 'aube = { path = \".mise/locks/npm-openai-codex/0.157.0\", digest = \"sha256:%s\" }\\n' > mise.lock\n", hex.EncodeToString(digest[:]))
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	bundle, err := (LocalMiseCommand{Binary: binary}).Lock(t.Context(), []byte("[tools]\n"), "linux/arm64")
	if err != nil {
		t.Fatal(err)
	}
	input := MiseFrozenInput{Lock: bundle.Lock, DependencyLocks: bundle.Files}
	if err := validateMiseDependencyLocks(input); err != nil {
		t.Fatal(err)
	}
}

func (c *recordedMiseCommand) Run(_ context.Context, args []string) ([]byte, error) {
	c.calls = append(c.calls, append([]string(nil), args...))
	switch args[0] {
	case "registry":
		return []byte(`[{"short":"go","backends":["core:go"],"bins":["go"],"description":"Go"},{"short":"codex","backends":["aqua:openai/codex","npm:@openai/codex"],"bins":["codex"]},{"short":"rare-cli","backends":["asdf:some/plugin"]}]`), nil
	case "ls-remote":
		return []byte(`[{"version":"17.0.20+8"},{"version":"17.0.19+7"}]`), nil
	case "latest":
		return []byte("17.0.20+8\n"), nil
	}
	return nil, errors.New("unexpected command")
}

func TestMiseRegistryAndVersionsPreserveBackendVersion(t *testing.T) {
	command := &recordedMiseCommand{}
	adapter := MiseAdapter{Command: command}
	entries, err := adapter.Registry(context.Background())
	if err != nil || len(entries) != 4 {
		t.Fatalf("registry = %+v, %v", entries, err)
	}
	if entries[0].Backend != "npm:@anthropic-ai/claude-code" || entries[1].Backend != "npm:@openai/codex" || entries[2].Backend != "core:go" || entries[3].Unavailable == "" {
		t.Fatalf("backend policy = %+v", entries)
	}
	snapshot, err := adapter.Versions(context.Background(), MiseRegistryEntry{ID: "java", Backend: "core:java"})
	if err != nil || snapshot.Latest != "17.0.20+8" || len(snapshot.Versions) != 2 {
		t.Fatalf("versions = %+v, %v", snapshot, err)
	}
	if got := strings.Join(command.calls[2], " "); got != "latest core:java" {
		t.Fatalf("latest used unexpected command %q", got)
	}
}

// Only Claude Code lists releases younger than mise's 24 h gate; its Latest and
// every other backend keep mise's default.
func TestMiseVersionsListsYoungReleasesOnlyForClaudeCode(t *testing.T) {
	for _, tc := range []struct {
		backend string
		list    string
	}{
		{"npm:@anthropic-ai/claude-code", "ls-remote --json --no-versions-host --minimum-release-age 0s npm:@anthropic-ai/claude-code"},
		{"npm:@openai/codex", "ls-remote --json --no-versions-host npm:@openai/codex"},
		{"aqua:gitlab-org/cli", "ls-remote --json --no-versions-host aqua:gitlab-org/cli"},
		{"core:java", "ls-remote --json --no-versions-host core:java"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			command := &recordedMiseCommand{}
			if _, err := (MiseAdapter{Command: command}).Versions(t.Context(), MiseRegistryEntry{Backend: tc.backend}); err != nil {
				t.Fatal(err)
			}
			if len(command.calls) != 2 {
				t.Fatalf("calls = %q", command.calls)
			}
			if got := strings.Join(command.calls[0], " "); got != tc.list {
				t.Fatalf("ls-remote argv = %q, want %q", got, tc.list)
			}
			if got := strings.Join(command.calls[1], " "); got != "latest "+tc.backend {
				t.Fatalf("latest argv = %q, want the gated default", got)
			}
		})
	}
}

func TestLocalMiseCommandDoesNotReadCallerEnvironment(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "mise-fixture")
	content := "#!/bin/sh\nprintf '%s\\n' \"$MISE_NO_CONFIG|$HOME|$PWD|$SECRET_FOR_TEST|$MISE_ALL_COMPILE|$MISE_NODE_COMPILE|$MISE_USE_VERSIONS_HOST|$MISE_CACHE_DIR\"\n"
	if err := os.WriteFile(binary, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	cacheRoot := t.TempDir()
	t.Setenv("SECRET_FOR_TEST", "must-not-leak")
	t.Setenv("HOME", "/tmp/caller-home")
	t.Setenv("MISE_ALL_COMPILE", "1")
	t.Setenv("MISE_NODE_COMPILE", "1")
	t.Setenv("MISE_USE_VERSIONS_HOST", "1")
	output, err := (LocalMiseCommand{Binary: binary, CacheRoot: cacheRoot}).Run(context.Background(), []string{"registry", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimSpace(string(output)), "|")
	if len(fields) != 8 || fields[0] != "1" || fields[1] == "/tmp/caller-home" || fields[1] != fields[2] || fields[3] != "" || fields[4] != "0" || fields[5] != "0" || fields[6] != "0" || !strings.HasPrefix(fields[7], filepath.Join(cacheRoot, "pandbox-mise-cache-")) {
		t.Fatalf("mise command inherited caller state: %q", output)
	}
	if _, err := os.Stat(fields[7]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private mise cache was not removed after the command: path=%q err=%v", fields[7], err)
	}
}

func writeMiseFixture(t *testing.T, directory, script string, mode os.FileMode) string {
	t.Helper()
	binary := filepath.Join(directory, "mise-fixture")
	if err := os.WriteFile(binary, []byte(script), mode); err != nil {
		t.Fatal(err)
	}
	return binary
}

func misePathWithBash(t *testing.T) string {
	t.Helper()
	path := t.TempDir()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bash, filepath.Join(path, "bash")); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMisePythonVersionsParseStdoutWithStderrWarnings(t *testing.T) {
	path := misePathWithBash(t)
	binary := writeMiseFixture(t, t.TempDir(), "#!/bin/sh\ncase \"$1\" in ls-remote) printf '[{\"version\":\"3.13.0\"}]\\n'; printf 'metadata warning\\n' >&2 ;; latest) printf '3.13.0\\n'; printf 'latest warning\\n' >&2 ;; esac\n", 0o700)
	adapter := MiseAdapter{Command: LocalMiseCommand{Binary: binary, SearchPath: path}}
	snapshot, err := adapter.Versions(t.Context(), MiseRegistryEntry{ID: "python", Backend: "core:python"})
	if err != nil || snapshot.Latest != "3.13.0" || len(snapshot.Versions) != 1 || snapshot.Versions[0].Version != "3.13.0" {
		t.Fatalf("stdout parse was contaminated by stderr: %+v, %v", snapshot, err)
	}
}

func TestMisePythonMalformedJSONAndLatestRelationshipAreTyped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"malformed list", "#!/bin/sh\nprintf '{bad json'\n"},
		{"latest missing from list", "#!/bin/sh\ncase \"$1\" in ls-remote) printf '[{\"version\":\"3.12.0\"}]\\n' ;; latest) printf '3.13.0\\n' ;; esac\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := misePathWithBash(t)
			binary := writeMiseFixture(t, t.TempDir(), tc.script, 0o700)
			_, err := (MiseAdapter{Command: LocalMiseCommand{Binary: binary, SearchPath: path}}).Versions(t.Context(), MiseRegistryEntry{ID: "python", Backend: "core:python"})
			var typed *MiseCommandError
			if !errors.As(err, &typed) || typed.Kind != miseFailureResponse {
				t.Fatalf("untyped provider response error: %T %v", err, err)
			}
			if tc.name == "malformed list" {
				var syntax *json.SyntaxError
				if !errors.As(err, &syntax) {
					t.Fatalf("JSON parse cause was not preserved: %T %v", err, err)
				}
			}
		})
	}
}

func TestMiseFailuresRetainStageExitAndLocalCause(t *testing.T) {
	path := misePathWithBash(t)
	for _, tc := range []struct {
		name       string
		script     string
		mode       os.FileMode
		kind       string
		dependency string
		exit       int
		wantCause  error
	}{
		{"outer exit one", "#!/bin/sh\nprintf 'outer failure\\n' >&2\nexit 1\n", 0o700, miseFailureCommand, "", 1, nil},
		{"outer exit one with nested bash diagnostic", "#!/bin/sh\nprintf \"env: can't execute 'bash': No such file or directory\\n\" >&2\nexit 1\n", 0o700, miseFailureCommand, "", 1, nil},
		{"python build denied on non-executable cache", "#!/bin/sh\nprintf 'mise ERROR failed to execute command: /tmp/cache/python/pyenv/plugins/python-build/bin/python-build --definitions\\n' >&2\nprintf 'mise ERROR Permission denied (os error 13)\\n' >&2\nexit 1\n", 0o700, miseFailureLaunch, "python-build", 1, nil},
		{"unrelated permission diagnostic remains a command error", "#!/bin/sh\nprintf 'Permission denied (os error 13)\\n' >&2\nexit 1\n", 0o700, miseFailureCommand, "", 1, nil},
		{"nested missing bash exit 127", "#!/bin/sh\nprintf \"env: can't execute 'bash': No such file or directory\\n\" >&2\nexit 127\n", 0o700, miseFailureDependency, "bash", 127, nil},
		{"denied executable", "#!/bin/sh\nexit 0\n", 0o600, miseFailureLaunch, "mise", 0, os.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := writeMiseFixture(t, t.TempDir(), tc.script, tc.mode)
			_, err := (MiseAdapter{Command: LocalMiseCommand{Binary: binary, SearchPath: path}}).Versions(t.Context(), MiseRegistryEntry{ID: "python", Backend: "core:python"})
			var typed *MiseCommandError
			if !errors.As(err, &typed) || typed.Stage != "versions" || typed.Backend != "core:python" || typed.Kind != tc.kind || typed.Dependency != tc.dependency {
				t.Fatalf("failure type or stage was lost: %+v, %v", typed, err)
			}
			if strings.Contains(err.Error(), "outer failure") || strings.Contains(err.Error(), "No such file or directory") {
				t.Fatalf("raw command diagnostics escaped the typed error: %v", err)
			}
			if tc.exit != 0 && (typed.ExitCode == nil || *typed.ExitCode != tc.exit) {
				t.Fatalf("outer exit code=%v want %d", typed.ExitCode, tc.exit)
			}
			if tc.wantCause != nil && !errors.Is(err, tc.wantCause) {
				t.Fatalf("launch cause was not preserved: %v", err)
			}
			if tc.exit != 0 {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatalf("outer process exit cause was not preserved: %v", err)
				}
			}
		})
	}
}

func TestMiseLockPythonBuildPermissionDeniedIsLocalExecutorFailure(t *testing.T) {
	binary := writeMiseFixture(t, t.TempDir(), "#!/bin/sh\nprintf 'mise ERROR failed to execute command: /tmp/cache/python/pyenv/plugins/python-build/bin/python-build --definitions\\n' >&2\nprintf 'mise ERROR Permission denied (os error 13)\\n' >&2\nexit 1\n", 0o700)
	_, err := (LocalMiseCommand{Binary: binary}).Lock(t.Context(), []byte("[tools]\n\"core:python\" = \"3.13.0\"\n"), "linux/amd64")
	var typed *MiseCommandError
	if !errors.As(err, &typed) || typed.Stage != "lock" || typed.Backend != "core:python" || typed.Kind != miseFailureLaunch || typed.Dependency != "python-build" || typed.ExitCode == nil || *typed.ExitCode != 1 {
		t.Fatalf("Python lock denied by its cache mount was not classified as a local executor failure: %+v, %v", typed, err)
	}
	if strings.Contains(err.Error(), "/tmp/cache") || strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("raw cache diagnostics escaped the typed error: %v", err)
	}
}

func TestMiseExecutorMissingExecutableAndBashAreLocalFailures(t *testing.T) {
	command := LocalMiseCommand{Binary: filepath.Join(t.TempDir(), "missing-mise"), SearchPath: t.TempDir()}
	_, err := (MiseAdapter{Command: command}).Versions(t.Context(), MiseRegistryEntry{ID: "go", Backend: "core:go"})
	var typed *MiseCommandError
	if !errors.As(err, &typed) || typed.Kind != miseFailureLaunch || typed.Dependency != "mise" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing mise was not typed as a local failure: %+v, %v", typed, err)
	}

	binary := writeMiseFixture(t, t.TempDir(), "#!/bin/sh\nexit 0\n", 0o700)
	_, err = (MiseAdapter{Command: LocalMiseCommand{Binary: binary, SearchPath: t.TempDir()}}).Versions(t.Context(), MiseRegistryEntry{ID: "python", Backend: "core:python"})
	if !errors.As(err, &typed) || typed.Kind != miseFailureDependency || typed.Dependency != "bash" || typed.Stage != "versions" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing bash was not typed as a local failure: %+v, %v", typed, err)
	}
}

func TestMiseOutputLimitAndTimeoutAreBoundedAndTyped(t *testing.T) {
	large := writeMiseFixture(t, t.TempDir(), "#!/bin/sh\n/usr/bin/head -c 70000 /dev/zero >&2\n", 0o700)
	_, err := (MiseAdapter{Command: LocalMiseCommand{Binary: large}}).Versions(t.Context(), MiseRegistryEntry{ID: "go", Backend: "core:go"})
	var typed *MiseCommandError
	if !errors.As(err, &typed) || typed.Kind != miseFailureResponse {
		t.Fatalf("stderr output limit was not enforced: %T %v", err, err)
	}

	sleeper := writeMiseFixture(t, t.TempDir(), "#!/bin/sh\nsleep 10\n", 0o700)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	_, err = (MiseAdapter{Command: LocalMiseCommand{Binary: sleeper}}).Versions(ctx, MiseRegistryEntry{ID: "go", Backend: "core:go"})
	if !errors.As(err, &typed) || typed.Kind != miseFailureTimeout || !typed.TimedOut || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout cause or metadata was lost: %+v, %v", typed, err)
	}
}

func TestMiseCallerCancellationRemainsCancellation(t *testing.T) {
	sleeper := writeMiseFixture(t, t.TempDir(), "#!/bin/sh\nsleep 10\n", 0o700)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := (MiseAdapter{Command: LocalMiseCommand{Binary: sleeper}}).Versions(ctx, MiseRegistryEntry{ID: "go", Backend: "core:go"})
	var typed *MiseCommandError
	if !errors.As(err, &typed) || typed.Kind != "cancelled" || typed.TimedOut || !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation changed outcome: %+v, %v", typed, err)
	}
}
