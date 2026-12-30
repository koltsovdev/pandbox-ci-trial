//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/runtimewire"
)

func TestBridgeAuthenticatesAndCarriesBoundedFramesOverUnixSocket(t *testing.T) {
	directory := t.TempDir()
	identityPath := filepath.Join(directory, "runtime.json")
	socketPath := filepath.Join(directory, "agent.sock")
	identityJSON, _ := json.Marshal(identity{Credential: "sandbox-secret"})
	if err := os.WriteFile(identityPath, identityJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("PANDBOX_RUNTIME_IDENTITY", identityPath)
	t.Setenv("PANDBOX_RUNTIME_SOCKET", socketPath)

	serverDone := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			serverDone <- acceptErr
			return
		}
		defer connection.Close()
		var hello map[string]string
		if readErr := runtimewire.ReadFrame(connection, &hello); readErr != nil {
			serverDone <- readErr
			return
		}
		if hello["type"] != "bridge_hello" || hello["credential"] != "sandbox-secret" {
			serverDone <- &unexpectedHello{hello: hello}
			return
		}
		var request map[string]string
		if readErr := runtimewire.ReadFrame(connection, &request); readErr != nil {
			serverDone <- readErr
			return
		}
		serverDone <- runtimewire.WriteFrame(connection, map[string]string{"type": "reply", "value": request["value"]})
	}()

	var input bytes.Buffer
	if err := runtimewire.WriteFrame(&input, map[string]string{"type": "request", "value": "Hello ø"}); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := run(&input, &output); err != nil {
		t.Fatal(err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
	var response map[string]string
	if err := runtimewire.ReadFrame(&output, &response); err != nil {
		t.Fatal(err)
	}
	if response["value"] != "Hello ø" {
		t.Fatalf("bridge response = %#v", response)
	}
}

func TestBridgeWaitsForRuntimeStartup(t *testing.T) {
	directory := t.TempDir()
	identityPath := filepath.Join(directory, "runtime.json")
	socketPath := filepath.Join(directory, "agent.sock")

	type result struct {
		identity   identity
		connection net.Conn
		err        error
	}
	ready := make(chan result, 1)
	go func() {
		runtimeIdentity, connection, err := waitForRuntime(identityPath, socketPath, 2*time.Second)
		ready <- result{identity: runtimeIdentity, connection: connection, err: err}
	}()

	time.Sleep(100 * time.Millisecond)
	identityJSON, _ := json.Marshal(identity{Credential: "eventual-secret"})
	if err := os.WriteFile(identityPath, identityJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		connection, _ := listener.Accept()
		accepted <- connection
	}()
	got := <-ready
	if got.err != nil {
		t.Fatalf("wait for runtime: %v", got.err)
	}
	defer got.connection.Close()
	if got.identity.Credential != "eventual-secret" {
		t.Fatalf("identity = %+v", got.identity)
	}
	serverConnection := <-accepted
	serverConnection.Close()
}

func TestScopedFileOperationsCannotEscapeThroughSymlinks(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	private := filepath.Join(parent, "private")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(private, "runtime.json")
	if err := os.WriteFile(secret, []byte("private"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(private, filepath.Join(root, "attachments")); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := scopedRead(root, "attachments/runtime.json", &output, 1024); err == nil {
		t.Fatalf("scopedRead escaped root and returned %q", output.String())
	}
	if err := scopedWrite(root, "attachments/runtime.json", bytes.NewBufferString("overwrite"), 0o600); err == nil {
		t.Fatal("scopedWrite escaped root through a parent symlink")
	}
	contents, err := os.ReadFile(secret)
	if err != nil || string(contents) != "private" {
		t.Fatalf("private file changed: contents=%q error=%v", contents, err)
	}
}

func TestScopedWritePublishesMetadataOnOpenedFile(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "upload")); err != nil {
		t.Fatal(err)
	}
	if err := scopedWrite(root, "upload", bytes.NewBufferString("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideInfo, err := os.Stat(outside)
	if err != nil || outsideInfo.Mode().Perm() != 0o644 {
		t.Fatalf("outside metadata changed: mode=%v error=%v", outsideInfo.Mode().Perm(), err)
	}
	inside, err := os.ReadFile(filepath.Join(root, "upload"))
	if err != nil || string(inside) != "inside" {
		t.Fatalf("published file=%q error=%v", inside, err)
	}
	insideInfo, _ := os.Stat(filepath.Join(root, "upload"))
	if insideInfo.Mode().Perm() != 0o600 {
		t.Fatalf("published mode=%o", insideInfo.Mode().Perm())
	}
}

func TestScopedReadRejectsFIFOWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- scopedRead(root, "pipe", io.Discard, 1024) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO was accepted as a regular file")
		}
	case <-time.After(time.Second):
		t.Fatal("scopedRead blocked while opening a FIFO")
	}
}

func TestPrepareAuthHomeCreatesRestrictsAndPreservesContents(t *testing.T) {
	root := t.TempDir()
	if err := prepareAuthHome(root, ".codex-owner"); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(root, ".codex-owner", "auth.json")
	if err := os.WriteFile(auth, []byte("credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(auth), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareAuthHome(root, ".codex-owner"); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(auth)
	if err != nil || string(contents) != "credential" {
		t.Fatalf("credential changed: contents=%q error=%v", contents, err)
	}
	info, _ := os.Stat(filepath.Dir(auth))
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("private auth mode=%o", info.Mode().Perm())
	}
}

func TestPrepareAuthHomeRejectsUnsafeExistingEntries(t *testing.T) {
	for _, setup := range []struct {
		name string
		run  func(string) error
	}{
		{name: "file", run: func(path string) error { return os.WriteFile(path, []byte("x"), 0o600) }},
		{name: "symlink", run: func(path string) error { return os.Symlink(t.TempDir(), path) }},
	} {
		t.Run(setup.name, func(t *testing.T) {
			root := t.TempDir()
			if err := setup.run(filepath.Join(root, ".codex-owner")); err != nil {
				t.Fatal(err)
			}
			if err := prepareAuthHome(root, ".codex-owner"); err == nil {
				t.Fatal("unsafe auth home was accepted")
			}
		})
	}
}

func TestPrepareAuthHomeRejectsNestedNameAndUnwritableHome(t *testing.T) {
	root := t.TempDir()
	if err := prepareAuthHome(root, "nested/.codex-owner"); err == nil {
		t.Fatal("nested private auth path was accepted")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	if err := prepareAuthHome(root, ".codex-owner"); err == nil {
		t.Fatal("unwritable private auth home was accepted")
	}
}

type unexpectedHello struct{ hello map[string]string }

func (e *unexpectedHello) Error() string { return "unexpected bridge hello" }

func TestScopedReadReturnsOnlyConfirmedBoundedRegularFiles(t *testing.T) {
	root := t.TempDir()
	contents := []byte("abc")
	if err := os.WriteFile(filepath.Join(root, "result"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := scopedRead(root, "result", &out, 3); err != nil || !bytes.Equal(out.Bytes(), contents) {
		t.Fatalf("read at limit = %q, %v", out.Bytes(), err)
	}
	out.Reset()
	if err := scopedRead(root, "result", &out, 2); !errors.Is(err, errReadTooLarge) || out.Len() != 0 {
		t.Fatalf("read above limit = %q, %v", out.Bytes(), err)
	}
	if err := scopedRead(root, "gone", &out, 3); !errors.Is(err, errReadMissing) || out.Len() != 0 {
		t.Fatalf("missing read = %q, %v", out.Bytes(), err)
	}
}

func TestScopedReadTreatsLostPermissionsAsAChangedFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permissions; the runtime agent test drops helper privileges")
	}
	root := t.TempDir()
	filename := filepath.Join(root, "result")
	if err := os.WriteFile(filename, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := scopedRead(root, "result", io.Discard, 3); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filename, 0); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := scopedRead(root, "result", &output, 3); !errors.Is(err, errReadChanged) || output.Len() != 0 {
		t.Fatalf("unreadable file returned %q, %v", output.Bytes(), err)
	}
}
