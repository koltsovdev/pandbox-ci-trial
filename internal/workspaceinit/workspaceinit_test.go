package workspaceinit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPublishesOwnedCompletedStagingExactlyOnce(t *testing.T) {
	root := t.TempDir()
	operation := "prepare-session"
	fingerprint := strings.Repeat("a", 64)
	staging := filepath.Join(root, ".pandbox-init-"+operation)
	if err := os.MkdirAll(filepath.Join(staging, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	cloneURL := "https://gitlab.example/group/project.git"
	runGit(t, staging, "init", "-b", "main")
	runGit(t, staging, "config", "user.email", "test@example.com")
	runGit(t, staging, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(staging, "README.md"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, staging, "add", "README.md")
	runGit(t, staging, "commit", "-m", "fixture")
	runGit(t, staging, "remote", "add", "origin", cloneURL)
	commit, err := exec.Command("git", "-C", staging, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	receipt := Receipt{Version: 1, OperationID: operation, SpecFingerprint: fingerprint, CloneURL: cloneURL, Branch: "main", Commit: strings.TrimSpace(string(commit))}
	data, _ := json.Marshal(receipt)
	if err := os.WriteFile(filepath.Join(staging, ReceiptPath), data, 0o600); err != nil {
		t.Fatal(err)
	}
	request := Request{Workspace: root, OperationID: operation, SpecFingerprint: fingerprint, CloneURL: receipt.CloneURL, Branch: "main"}
	if err := Run(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), request); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "repo", ReceiptPath)); err != nil {
		t.Fatal(err)
	}
}

func runGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, output)
	}
}

func TestRunPreservesUnexpectedWorkspaceFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "repo", "user.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run(context.Background(), Request{Workspace: root, OperationID: "prepare-session", SpecFingerprint: strings.Repeat("a", 64), CloneURL: "https://gitlab.example/group/project.git", Branch: "main"})
	if err == nil {
		t.Fatal("unexpected user files were accepted")
	}
	if data, readErr := os.ReadFile(filepath.Join(root, "repo", "user.txt")); readErr != nil || string(data) != "keep" {
		t.Fatalf("user file changed: %q %v", data, readErr)
	}
}

func TestRunRejectsCredentialBearingCloneURL(t *testing.T) {
	err := Run(context.Background(), Request{Workspace: t.TempDir(), OperationID: "prepare-session", SpecFingerprint: strings.Repeat("a", 64), CloneURL: "https://token@gitlab.example/project.git", Branch: "main"})
	if err == nil {
		t.Fatal("URL userinfo was accepted")
	}
}

// serveTestRepo serves a bare repository over HTTPS, with a main branch and
// a feature/handoff branch, and returns its clone URL.
func serveTestRepo(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_SSL_NO_VERIFY", "true")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	served := t.TempDir()
	source := filepath.Join(t.TempDir(), "source")
	runGit(t, filepath.Dir(source), "init", "-q", "-b", "main", source)
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, source, "add", "README.md")
	runGit(t, source, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "fixture")
	runGit(t, source, "branch", "feature/handoff")
	runGit(t, served, "clone", "-q", "--bare", source, filepath.Join(served, "repo.git"))
	runGit(t, filepath.Join(served, "repo.git"), "update-server-info")
	server := httptest.NewTLSServer(http.FileServer(http.Dir(served)))
	t.Cleanup(server.Close)

	return server.URL + "/repo.git"
}

// Exit codes are trusted only from a payload that exited; a timeout is its own
// category and anything else is the generic failure.
func TestClassifyFailureTrustsOnlyExitedPayloads(t *testing.T) {
	code := func(value int) *int { return &value }
	for _, tc := range []struct {
		reason string
		exit   *int
		want   string
	}{
		{payloadExited, code(cloneFailed), "repository_clone_failed"},
		{payloadExited, code(checkoutFailed), "repository_checkout_failed"},
		{payloadExited, code(receiptFailed), "repository_receipt_failed"},
		{payloadExited, code(publishFailed), "repository_publish_failed"},
		{payloadExited, code(serverUnreachable), "repository_server_unreachable"},
		{payloadExited, code(downloadInterrupted), "repository_download_interrupted"},
		{payloadExited, code(accessDenied), "repository_access_denied"},
		{payloadExited, code(branchMissing), "repository_branch_missing"},
		{payloadExited, code(1), "repository_initialization_failed"},
		{payloadExited, nil, "repository_initialization_failed"},
		{"supervisor_lost", code(cloneFailed), "repository_initialization_failed"},
		{deadlineExceeded, code(cloneFailed), "repository_initialization_timeout"},
		{deadlineExceeded, nil, "repository_initialization_timeout"},
	} {
		if got := ClassifyFailure(tc.reason, tc.exit); got.Code != tc.want || got.Message == "" {
			t.Errorf("%s/%v: got %+v, want %s", tc.reason, tc.exit, got, tc.want)
		}
	}
	// The clone always uses the repository's default branch.
	if message := ClassifyFailure(payloadExited, code(branchMissing)).Message; !strings.Contains(message, "default branch") || strings.Contains(message, "selected") {
		t.Errorf("missing branch message: %q", message)
	}
	// An unknown reason must not send the owner to check the access at once.
	message := ClassifyFailure(payloadExited, code(cloneFailed)).Message
	if again, check := strings.Index(message, "Create the sandbox again."), strings.Index(message, "If it fails again, check access"); again < 0 || check < again {
		t.Errorf("clone failure message: %q", message)
	}
}

func TestCloneExitCodeRecognizesGitMessages(t *testing.T) {
	const unable = "fatal: unable to access 'https://git.example/team/repo.git/': "
	for message, want := range map[string]int{
		unable + "Could not resolve host: git.example":                                              serverUnreachable,
		unable + "Failed to connect to git.example port 443 after 7 ms: Couldn't connect to server": serverUnreachable,
		unable + "Operation timed out after 300000 milliseconds with 0 bytes received":              serverUnreachable,
		unable + "Recv failure: Connection reset by peer":                                           serverUnreachable,
		unable + "Empty reply from server":                                                          serverUnreachable,
		unable + "gnutls_handshake() failed: The TLS connection was non-properly terminated.":       serverUnreachable,
		unable + "The requested URL returned error: 502":                                            serverUnreachable,
		"error: RPC failed; HTTP 502 curl 22 The requested URL returned error: 502":                 downloadInterrupted,
		"error: RPC failed; curl 56 GnuTLS recv error (-54): Error in the pull function.":           downloadInterrupted,
		"error: RPC failed; curl 28 Failed to connect to git.example port 443":                      downloadInterrupted,
		"error: 4183 bytes of body are still expected\nfetch-pack: unexpected disconnect while reading sideband packet\nfatal: early EOF\nfatal: fetch-pack: invalid index-pack output": downloadInterrupted,
		"fatal: the remote end hung up unexpectedly":                                                        downloadInterrupted,
		unable + "The requested URL returned error: 403":                                                    accessDenied,
		"error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403":                         accessDenied,
		"remote: HTTP Basic: Access denied.\nfatal: Authentication failed for 'https://git.example/r.git/'": accessDenied,
		"fatal: could not read Username for 'https://git.example': terminal prompts disabled":               accessDenied,
		"fatal: repository 'https://git.example/team/repo.git/' not found":                                  accessDenied,
		"fatal: Remote branch main not found in upstream origin":                                            branchMissing,
		"error: unable to write file large.bin\nfatal: unable to checkout working tree":                     cloneFailed,
		unable + "The requested URL returned error: 429":                                                    cloneFailed,
		unable + "server certificate verification failed. CAfile: none CRLfile: none":                       cloneFailed,
		"": cloneFailed,
	} {
		if got := cloneExitCode([]byte("Cloning into '/workspace/repo'...\n" + message + "\n")); got != want {
			t.Errorf("%q: got %d, want %d", message, got, want)
		}
	}
}

func TestInitializerFailureExitCodes(t *testing.T) {
	url := serveTestRepo(t)
	refusing := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer refusing.Close()
	closed := httptest.NewTLSServer(http.NotFoundHandler())
	closed.Close()
	clone := func(url, branch string) error {
		return Run(t.Context(), Request{Workspace: t.TempDir(), OperationID: "bad-checkout", SpecFingerprint: strings.Repeat("b", 64), CloneURL: url, Branch: branch})
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		code int
		err  error
	}{
		{"closed port", 44, clone(closed.URL+"/repo.git", "main")},
		{"unauthorized", 46, clone(refusing.URL+"/repo.git", "main")},
		{"missing branch", 47, clone(url, "missing")},
		{"checkout", 41, validateCheckout(t.Context(), t.TempDir(), Receipt{Commit: "missing"})},
		{"receipt", 42, saveAndPublish(blocked, t.TempDir(), Receipt{})},
		{"publish", 43, saveAndPublish(t.TempDir(), blocked, Receipt{})},
		{"fallback", 1, os.ErrInvalid},
	} {
		if tc.err == nil || ExitCode(tc.err) != tc.code {
			t.Errorf("%s: expected %d, got %d (%v)", tc.name, tc.code, ExitCode(tc.err), tc.err)
		}
	}
}

// A handed-over workspace must reach every branch, not only the default one.
func TestRunClonesEveryBranchWithTheStandardRefspec(t *testing.T) {
	url := serveTestRepo(t)
	root := t.TempDir()
	request := Request{Workspace: root, OperationID: "prepare-session", SpecFingerprint: strings.Repeat("b", 64), CloneURL: url, Branch: "main"}
	if err := Run(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	refspec, err := exec.Command("git", "-C", repo, "config", "--get-all", "remote.origin.fetch").Output()
	if err != nil || strings.TrimSpace(string(refspec)) != "+refs/heads/*:refs/remotes/origin/*" {
		t.Fatalf("fetch refspec = %q, %v", refspec, err)
	}
	runGit(t, repo, "rev-parse", "--verify", "-q", "refs/remotes/origin/feature/handoff")
	runGit(t, repo, "checkout", "-q", "feature/handoff")
}
