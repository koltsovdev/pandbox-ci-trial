package workspaceinit

import (
	"context"
	"encoding/json"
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
