//go:build linux

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/runtimewire"
	"golang.org/x/sys/unix"
)

// ShellOwnerVerb is private to the installed Bash-compatible launcher. This
// path runs without privileges and never supplies execution evidence to Core.
const ShellOwnerVerb = "--pandbox-shell-owner"

type shellResult struct {
	ExitCode int    `json:"exit_code"`
	Failure  string `json:"failure,omitempty"`
}

// RunShell preserves Bash's native interactive and ordinary invocation paths.
// Codex's pipe tool kills its shell process group even on normal completion.
// The isolated relay owner lets descendants remain in the existing execution
// cgroup without asking the agent to use a special background command.
func RunShell(ctx context.Context, args []string) (int, error) {
	if os.Getenv("CODEX_THREAD_ID") == "" || isTerminal(os.Stdin) || isTerminal(os.Stdout) || isTerminal(os.Stderr) {
		return 125, unix.Exec("/bin/bash", append([]string{"/bin/bash"}, args...), os.Environ())
	}
	self, err := os.Executable()
	if err != nil {
		return 125, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return 125, err
	}
	defer reader.Close()
	owner := exec.Command(self, append([]string{ShellOwnerVerb}, args...)...)
	owner.Stdin, owner.Stdout, owner.Stderr = os.Stdin, os.Stdout, os.Stderr
	owner.ExtraFiles = []*os.File{writer}
	owner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := owner.Start(); err != nil {
		writer.Close()
		return 125, err
	}
	writer.Close()
	result := make(chan struct {
		value shellResult
		err   error
	}, 1)
	go func() {
		var value shellResult
		err := runtimewire.ReadFrame(reader, &value)
		result <- struct {
			value shellResult
			err   error
		}{value, err}
	}()
	select {
	case receipt := <-result:
		if receipt.err != nil {
			stopShellOwner(owner)
			return 125, fmt.Errorf("shell completion receipt unavailable: %w", receipt.err)
		}
		if receipt.value.Failure != "" {
			return 125, errors.New(receipt.value.Failure)
		}
		return receipt.value.ExitCode, nil
	case <-ctx.Done():
		stopShellOwner(owner)
		return 143, nil
	}
}

func stopShellOwner(owner *exec.Cmd) {
	// Keep the direct child unreaped until escalation so its PID/group identity
	// cannot be recycled while signaling. The outer supervisor owns the cgroup.
	_ = unix.Kill(-owner.Process.Pid, unix.SIGTERM)
	time.Sleep(time.Second)
	_ = unix.Kill(-owner.Process.Pid, unix.SIGKILL)
	_ = owner.Wait()
}

// RunShellOwner is an unprivileged per-tool output owner. The root result is
// sent on a separate FD after the finite output barrier; payload bytes cannot
// forge it. After completion, inherited pipes are drained to a bounded discard
// sink until EOF. Ownership and stop remain with the enclosing execution group.
func RunShellOwner(args []string) (int, error) {
	control := os.NewFile(3, "pandbox-shell-control")
	unix.CloseOnExec(3)
	defer control.Close()
	relay, err := newOutputRelay(os.Stdout, os.Stderr)
	if err != nil {
		return 125, err
	}
	command := exec.Command("/bin/bash", args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, relay.stdout(), relay.stderr()
	if err := command.Start(); err != nil {
		relay.abort()
		return 125, err
	}
	relay.start()
	code := exitCode(command.Wait())
	if code < 0 {
		code = 128 + int(command.ProcessState.Sys().(syscall.WaitStatus).Signal())
	}
	barrier := relay.barrier()
	result := shellResult{ExitCode: code}
	if barrier.incomplete {
		result.Failure = barrier.reason
	}
	if err := runtimewire.WriteFrame(control, result); err != nil {
		return 125, err
	}
	control.Close()
	relay.wait()
	return code, nil
}

func isTerminal(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), unix.TCGETS)
	return err == nil
}
