//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/resourcegroup"
)

type rootResultTestGroup struct{ kills int }

func (g *rootResultTestGroup) KillStrict() error        { g.kills++; return nil }
func (g *rootResultTestGroup) Populated() (bool, error) { return false, nil }

type rootResultCancelWriter struct {
	once   sync.Once
	cancel chan os.Signal
}

func (w *rootResultCancelWriter) Write(value []byte) (int, error) {
	w.once.Do(func() { w.cancel <- syscall.SIGUSR1 })
	return len(value), nil
}

func TestRootReceiptFailureObservesInitializerCancellation(t *testing.T) {
	directory := t.TempDir()
	blocked := filepath.Join(directory, "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancel := make(chan os.Signal, 1)
	writer := &rootResultCancelWriter{cancel: cancel}
	group := &rootResultTestGroup{}
	ended := time.Now().UTC()
	state := State{Mode: ModeInitializer, Status: "running", RootExited: true, ExitCode: intPointer(7), RootEndedAt: &ended, Reason: "payload_exited"}
	// The timeout bounds the negative control; the operation cancellation is
	// sent independently after a real filesystem write failure is observed.
	ctx, stop := context.WithTimeout(t.Context(), 350*time.Millisecond)
	defer stop()
	err := persistRootResult(ctx, Config{Mode: ModeInitializer, StatePath: filepath.Join(blocked, "state.json"), Cancel: cancel, Control: writer}, group, &state)
	if err == nil {
		t.Fatal("failed receipt was reported as committed")
	}
	if len(cancel) != 0 || state.OperationReason != "execution_cancelled" {
		t.Fatalf("initializer cancellation ignored during repeated receipt failure: pending=%d operation_reason=%q", len(cancel), state.OperationReason)
	}
	if group.kills != 1 || *state.ExitCode != 7 || !state.RootEndedAt.Equal(ended) {
		t.Fatalf("cleanup/root evidence changed: kills=%d state=%+v", group.kills, state)
	}
}

func TestRootReceiptFailureCancellationSurvivesStalledControlReader(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	if err := writer.SetWriteDeadline(time.Now().Add(10 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	// Fill the actual control pipe without a reader, then remove the deadline.
	if _, err := writer.Write(make([]byte, 1<<20)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("fill control pipe: %v", err)
	}
	if err := writer.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	blocked := filepath.Join(directory, "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancel := make(chan os.Signal, 1)
	cancel <- syscall.SIGUSR1
	group := &rootResultTestGroup{}
	state := State{Mode: ModeInitializer, Status: "running", RootExited: true, ExitCode: intPointer(7)}
	done := make(chan error, 1)
	go func() {
		done <- persistRootResult(t.Context(), Config{Mode: ModeInitializer, StatePath: filepath.Join(blocked, "state.json"), Cancel: cancel, Control: writer}, group, &state)
	}()
	select {
	case err := <-done:
		if err == nil || len(cancel) != 0 || group.kills != 1 || state.OperationReason != "execution_cancelled" {
			t.Fatalf("cancellation/result = %v, pending=%d kills=%d state=%+v", err, len(cancel), group.kills, state)
		}
	case <-time.After(3 * time.Second):
		// Release and join the negative control so a failed regression leaks no
		// blocked writer or fake owner into the remaining supervisor tests.
		reader.Close()
		<-done
		t.Fatal("a stalled control reader prevented cancellation during receipt failure")
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--pandbox-background-http-server" {
		if err := runBackgroundHTTPServer(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(125)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && (os.Args[1] == "--pandbox-foreground-supervisor" || os.Args[1] == "--pandbox-foreground-payload") {
		if err := runForegroundHelper(os.Args[1] == "--pandbox-foreground-payload"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(125)
		}
		os.Exit(0)
	}
	if IsLauncher(os.Args[1:]) {
		if err := Launch(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(126)
		}
		return
	}
	for _, argument := range os.Args[1:] {
		if strings.HasPrefix(argument, "--pandbox-fork-chain=") {
			runForkChain(argument, os.Args[len(os.Args)-1])
			return
		}
	}
	if os.Getenv("PANDBOX_SUPERVISOR_HELPER") == "1" {
		var cfg struct {
			DeadlineAt time.Time `json:"deadline_at"`
			AcceptedAt time.Time `json:"accepted_at"`
			ResourceID string    `json:"resource_id"`
			Mode       Mode      `json:"mode"`
			StatePath  string    `json:"state_path"`
			SpecSocket string    `json:"spec_socket"`
		}
		if err := json.Unmarshal([]byte(os.Getenv("PANDBOX_SUPERVISOR_CONFIG")), &cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(126)
		}
		ctx, cancel := context.WithCancel(context.Background())
		signals := make(chan os.Signal, 1)
		signalNotify(signals)
		go func() { <-signals; cancel() }()
		_, err := Run(ctx, Config{DeadlineAt: cfg.DeadlineAt, AcceptedAt: cfg.AcceptedAt, ResourceID: cfg.ResourceID, Mode: cfg.Mode, StatePath: cfg.StatePath, SpecSocket: cfg.SpecSocket, Grace: 150 * time.Millisecond})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(125)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runBackgroundHTTPServer(identityPath string) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.WriteFile(identityPath, []byte(fmt.Sprintf("%s %d\n", listener.Addr().String(), os.Getpid())), 0o600); err != nil {
		return err
	}
	return http.Serve(listener, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte("ready"))
	}))
}

func runForkChain(argument, marker string) {
	remaining, err := strconv.Atoi(strings.TrimPrefix(argument, "--pandbox-fork-chain="))
	if err != nil {
		os.Exit(126)
	}
	if remaining == 0 {
		time.Sleep(300 * time.Millisecond)
		_ = os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0o600)
		os.Exit(0)
	}
	child := exec.Command(os.Args[0], fmt.Sprintf("--pandbox-fork-chain=%d", remaining-1), marker)
	child.Stdout, child.Stderr = nil, nil
	if child.Start() != nil {
		os.Exit(125)
	}
	time.Sleep(time.Millisecond)
	os.Exit(0)
}

func signalNotify(channel chan<- os.Signal) {
	// Kept behind a helper so the normal test process never changes its signal
	// handling or subreaper status.
	signalNotifyContext(channel)
}

func TestSupervisorTerminatesEscapedDescendantsAndPreservesUnrelatedProcess(t *testing.T) {
	requireWritableCgroup(t)
	directory := t.TempDir()
	childPath := filepath.Join(directory, "child.pid")
	statePath := filepath.Join(directory, "state.json")
	unrelated := exec.Command("sleep", "30")
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unrelated.Process.Kill(); _ = unrelated.Wait() })

	script := fmt.Sprintf("setsid sh -c 'sleep 30 & echo $! > %s; wait' & wait", shellQuote(childPath))
	process := startHelper(t, ModeTerminal, statePath, []string{"sh", "-c", script})
	childPID := waitPIDFile(t, childPath)
	waitState(t, statePath, "running")
	if err := process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitProcess(t, process)
	if processExists(childPID) {
		t.Fatalf("escaped descendant %d survived terminal termination", childPID)
	}
	if !processExists(unrelated.Process.Pid) {
		t.Fatal("unrelated process was terminated")
	}
}

func TestTerminalShellExitCleansDetachedBackgroundWork(t *testing.T) {
	requireWritableCgroup(t)
	directory := t.TempDir()
	childPath := filepath.Join(directory, "detached.pid")
	statePath := filepath.Join(directory, "state.json")
	// The intermediate shell exits without waiting. setsid and nohup deliberately
	// remove the child from the payload's process group and terminal. The owned
	// cgroup keeps it scoped while the container init adopts and reaps it.
	script := fmt.Sprintf("nohup setsid sh -c 'sleep 30 & echo $! > %s; wait' >/dev/null 2>&1 & while [ ! -s %s ]; do sleep .01; done; exit 0", shellQuote(childPath), shellQuote(childPath))
	process := startHelper(t, ModeTerminal, statePath, []string{"sh", "-c", script})
	childPID := waitPIDFile(t, childPath)
	waitProcess(t, process)
	if processExists(childPID) {
		t.Fatalf("detached descendant %d survived shell exit", childPID)
	}
	var state State
	readJSON(t, statePath, &state)
	if state.Status != "ended" || state.Reason != "payload_exited" {
		t.Fatalf("final state = %+v", state)
	}
}

func TestTerminalDoesNotFinishDuringSequentialForkChain(t *testing.T) {
	requireWritableCgroup(t)
	directory := t.TempDir()
	marker := filepath.Join(directory, "late-marker")
	statePath := filepath.Join(directory, "state.json")
	// Every process starts exactly one successor and exits. This is the bounded
	// sequential-fork race that can make one /proc traversal look empty.
	process := startHelper(t, ModeTerminal, statePath, []string{os.Args[0], "--pandbox-fork-chain=250", marker})
	waitProcess(t, process)
	time.Sleep(400 * time.Millisecond)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descendant wrote after supervisor completion: %v", err)
	}
}

func TestExecutionPersistsRootCompletionWhileBackgroundServerRemainsAlive(t *testing.T) {
	requireWritableCgroup(t)
	directory := t.TempDir()
	serverIdentityPath := filepath.Join(directory, "server.identity")
	statePath := filepath.Join(directory, "state.json")
	script := fmt.Sprintf("%s --pandbox-background-http-server %s & while [ ! -s %s ]; do sleep .01; done; exit 7", shellQuote(os.Args[0]), shellQuote(serverIdentityPath), shellQuote(serverIdentityPath))
	process := startHelper(t, ModeExecution, statePath, []string{"sh", "-c", script})
	t.Cleanup(func() {
		_ = process.Signal(syscall.SIGTERM)
		waitProcess(t, process)
	})
	address, serverPID := waitServerIdentity(t, serverIdentityPath)
	state := waitExecutionRootAndOutputBarrier(t, statePath)
	if state.ExitCode == nil || *state.ExitCode != 7 || state.RootEndedAt == nil {
		t.Fatalf("root result = %+v, want exit 7 and a root-exit timestamp", state)
	}
	if state.Status != "retained" || !state.OutputBarrier {
		t.Fatalf("resource/output state = %q/%t, want retained with a committed output barrier", state.Status, state.OutputBarrier)
	}
	if !processExists(serverPID) {
		t.Fatalf("background server %d exited with the command root", serverPID)
	}
	client := &http.Client{Timeout: time.Second}
	response, err := client.Get("http://" + address)
	if err != nil {
		t.Fatalf("background server stopped responding after root completion: %v", err)
	}
	body := make([]byte, 16)
	count, readErr := response.Body.Read(body)
	closeErr := response.Body.Close()
	if readErr != nil && !errors.Is(readErr, os.ErrClosed) {
		t.Fatalf("read server response: %v", readErr)
	}
	if closeErr != nil || string(body[:count]) != "ready" {
		t.Fatalf("background server response = %q, close error %v", body[:count], closeErr)
	}
}

func TestSupervisorWaitsForThreadGroupAfterLeaderBecomesZombie(t *testing.T) {
	requireWritableCgroup(t)
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler is required for the pthread lifecycle regression")
	}
	directory := t.TempDir()
	source := filepath.Join(directory, "threaded-child.c")
	binary := filepath.Join(directory, "threaded-child")
	program := `#define _GNU_SOURCE
#include <pthread.h>
#include <unistd.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
static void *work(void *marker) {
  usleep(500000);
  FILE *f = fopen(marker, "w");
  if (f) { fputs("worker-finished\n", f); fclose(f); }
  usleep(200000);
  return NULL;
}
int main(int argc, char **argv) {
  if (argc != 2) return 2;
  signal(SIGTERM, SIG_IGN);
  pid_t child = fork();
  if (child < 0) return 3;
  if (child > 0) { usleep(50000); return 0; }
  pthread_t thread;
  if (pthread_create(&thread, NULL, work, argv[1]) != 0) return 4;
  pthread_exit(NULL);
}`
	if err := os.WriteFile(source, []byte(program), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command(compiler, "-pthread", "-O2", "-o", binary, source).CombinedOutput(); err != nil {
		t.Fatalf("compile pthread fixture: %v\n%s", err, output)
	}
	for _, mode := range []Mode{ModeTerminal, ModeExecution} {
		t.Run(string(mode), func(t *testing.T) {
			marker := filepath.Join(directory, string(mode)+"-marker")
			statePath := filepath.Join(directory, string(mode)+"-state.json")
			process := startHelper(t, mode, statePath, []string{binary, marker})
			waitProcess(t, process)
			var state State
			readJSON(t, statePath, &state)
			if state.Status != "ended" || state.EndedAt == nil {
				t.Fatalf("final state = %+v", state)
			}
			if mode == ModeTerminal {
				time.Sleep(800 * time.Millisecond)
			}
			info, err := os.Stat(marker)
			if mode == ModeTerminal && errors.Is(err, os.ErrNotExist) {
				return
			}
			if err != nil {
				t.Fatalf("thread worker result: %v", err)
			}
			if info.ModTime().After(*state.EndedAt) {
				t.Fatalf("thread worker wrote at %s after ended_at %s", info.ModTime(), state.EndedAt)
			}
		})
	}
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{name: "resource", cfg: Config{Mode: ModeExecution, StatePath: "/tmp/state", SpecSocket: "/tmp/spec"}},
		{name: "mode", cfg: Config{ResourceID: "id", StatePath: "/tmp/state", SpecSocket: "/tmp/spec"}},
		{name: "state path", cfg: Config{ResourceID: "id", Mode: ModeExecution, StatePath: "state", SpecSocket: "/tmp/spec"}},
		{name: "spec socket", cfg: Config{ResourceID: "id", Mode: ModeExecution, StatePath: "/tmp/state"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if validateConfig(context.Background(), test.cfg) == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

type helperOptions struct {
	Deadline time.Time
	Stdout   *os.File
}

func startHelper(t *testing.T, mode Mode, statePath string, command []string, options ...helperOptions) *os.Process {
	t.Helper()
	resourceID := filepath.Base(filepath.Dir(statePath)) + "-" + filepath.Base(statePath)
	socketPath := statePath + ".spec.sock"
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close(); _ = os.Remove(socketPath) })
	spec := ProcessSpec{
		Version: ProcessSpecVersion, ProfileID: ProcessProfileV1,
		ProfileDigest: strings.Repeat("a", 64), Mode: mode, ResourceID: resourceID,
		OperationFingerprint: strings.Repeat("b", 64), Argv: command,
		Cwd: "/", UID: 1000, GID: 1000, Groups: []uint32{},
		Environment: []string{"HOME=/tmp", "USER=sandbox", "LOGNAME=sandbox", "SHELL=/bin/sh", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "XDG_CONFIG_HOME=/tmp/.config"},
	}
	spec.Digest, err = spec.computedDigest()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Dir(statePath), 1000, 1000); err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr == nil {
			acceptErr = WriteProcessSpec(connection, spec)
			_ = connection.Close()
		}
		serveDone <- acceptErr
	}()
	configuration := map[string]any{"resource_id": resourceID, "mode": mode, "state_path": statePath, "spec_socket": socketPath}
	if len(options) > 0 && !options[0].Deadline.IsZero() {
		configuration["deadline_at"] = options[0].Deadline
		configuration["accepted_at"] = time.Now().UTC()
	}
	config, err := json.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), "PANDBOX_SUPERVISOR_HELPER=1", "PANDBOX_SUPERVISOR_CONFIG="+string(config))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if len(options) > 0 && options[0].Stdout != nil {
		cmd.Stdout = options[0].Stdout
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { <-serveDone }()
	return cmd.Process
}

func requireWritableCgroup(t *testing.T) {
	t.Helper()
	name := fmt.Sprintf("pandbox-supervisor-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	group, err := resourcegroup.Create(resourcegroup.DefaultMountpoint, name)
	if err != nil {
		t.Skipf("writable private cgroup v2 hierarchy is required: %v", err)
	}
	if err := group.Delete(); err != nil {
		t.Fatalf("delete cgroup capability probe: %v", err)
	}
	if _, err := resourcegroup.PrepareLayout(resourcegroup.DefaultMountpoint); err != nil {
		t.Fatal(err)
	}
}

func waitProcess(t *testing.T, process *os.Process) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := process.Wait(); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("wait supervisor: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = process.Kill()
		t.Fatal("supervisor did not exit")
	}
}

func waitPIDFile(t *testing.T, filename string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		value, err := os.ReadFile(filename)
		if err == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(value)))
			if parseErr == nil {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("child PID was not written")
	return 0
}

func waitServerIdentity(t *testing.T, filename string) (string, int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		value, err := os.ReadFile(filename)
		if err == nil {
			fields := strings.Fields(string(value))
			if len(fields) == 2 {
				pid, parseErr := strconv.Atoi(fields[1])
				if parseErr == nil {
					return fields[0], pid
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("background HTTP server did not publish its identity")
	return "", 0
}

func waitExecutionRootAndOutputBarrier(t *testing.T, filename string) State {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var state State
		if readJSONOptional(filename, &state) == nil && state.RootExited && state.Status == "retained" && state.OutputBarrier {
			return state
		}
		time.Sleep(10 * time.Millisecond)
	}
	var state State
	_ = readJSONOptional(filename, &state)
	t.Fatalf("root completion was not persisted while its server remained alive: %+v", state)
	return State{}
}

func waitState(t *testing.T, filename, status string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var state State
		if readJSONOptional(filename, &state) == nil && state.Status == status {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("state %q was not observed", status)
}

func readJSON(t *testing.T, filename string, target any) {
	t.Helper()
	if err := readJSONOptional(filename, target); err != nil {
		t.Fatal(err)
	}
}

func readJSONOptional(filename string, target any) error {
	value, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	return json.Unmarshal(value, target)
}

func processExists(pid int) bool { return syscall.Kill(pid, 0) == nil }

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
