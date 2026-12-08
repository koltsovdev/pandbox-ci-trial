//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/runtimewire"
	"golang.org/x/sys/unix"
)

// This writer waits for the child to consume the complete spec before returning.
// It forces the valid scheduling interleaving that exposed the old ordering:
// the payload can initialize its job control before the parent continues.
type foregroundSpecWriter struct {
	pipe, ready *os.File
	payloadPID  int
	header      bool
}

func (w *foregroundSpecWriter) Write(value []byte) (int, error) {
	n, err := w.pipe.Write(value)
	if err != nil {
		return n, err
	}
	if !w.header {
		w.header = true
		return n, nil
	}
	_ = w.ready.SetReadDeadline(time.Now().Add(3 * time.Second))
	var foreground int
	if _, err = fmt.Fscanln(w.ready, &foreground); err != nil {
		return n, err
	}
	if foreground != w.payloadPID {
		return n, fmt.Errorf("payload consumed spec while background: foreground=%d payload=%d", foreground, w.payloadPID)
	}
	return n, nil
}

func runForegroundHelper(payload bool) error {
	if payload {
		var spec ProcessSpec
		reader := os.NewFile(3, "spec")
		if err := runtimewire.ReadFrame(reader, &spec); err != nil {
			return err
		}
		_ = reader.Close()
		foreground, err := unix.IoctlGetInt(0, unix.TIOCGPGRP)
		if err != nil {
			return err
		}
		ready := os.NewFile(4, "ready")
		if _, err = fmt.Fprintln(ready, foreground); err != nil {
			return err
		}
		_ = ready.Close()
		return syscall.Exec("/bin/bash", []string{"/bin/bash", "--noprofile", "--norc", "-i"}, []string{"HOME=/tmp", "PATH=/usr/bin:/bin", "TERM=xterm", "PS1=foreground-prompt> "})
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	readyReader, readyWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer readyReader.Close()
	defer readyWriter.Close()
	command := exec.Command(os.Args[0], "--pandbox-foreground-payload")
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdin, os.Stdin
	command.ExtraFiles = []*os.File{reader, readyWriter}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err = command.Start(); err != nil {
		return err
	}
	_ = reader.Close()
	_ = readyWriter.Close()
	spec := ProcessSpec{Version: ProcessSpecVersion, ProfileID: ProcessProfileV1, ProfileDigest: strings.Repeat("a", 64), Mode: ModeTerminal, ResourceID: "foreground-test", OperationFingerprint: strings.Repeat("b", 64), Argv: []string{"/bin/bash", "--noprofile", "--norc", "-i"}, Cwd: "/tmp", UID: 1000, GID: 1000, Groups: []uint32{}, Environment: []string{"HOME=/tmp", "USER=sandbox", "LOGNAME=sandbox", "SHELL=/bin/bash", "PATH=/usr/bin:/bin", "XDG_CONFIG_HOME=/tmp/.config"}}
	spec.Digest, err = spec.computedDigest()
	if err == nil {
		err = dispatchProcessSpec(Config{Mode: ModeTerminal, Stdin: os.Stdin}, command.Process.Pid, &foregroundSpecWriter{pipe: writer, ready: readyReader, payloadPID: command.Process.Pid}, spec)
	}
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return err
	}
	_ = writer.Close()
	return command.Wait()
}

func TestTerminalAssignsForegroundBeforeReleasingProcessSpec(t *testing.T) {
	// A fresh session owns only this PTY. No Docker, writable cgroup, root or
	// global terminal settings are required for the kernel job-control regression.
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	if err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "--pandbox-foreground-supervisor")
	command.Stdin = slave
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var diagnostic bytes.Buffer
	command.Stdout, command.Stderr = &diagnostic, &diagnostic
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close(); _ = command.Process.Kill(); _ = command.Wait() }()
	_ = slave.Close()
	readUntil := func(want string) {
		t.Helper()
		var output []byte
		deadline := time.Now().Add(3 * time.Second)
		for !bytes.Contains(output, []byte(want)) && time.Now().Before(deadline) {
			fds := []unix.PollFd{{Fd: int32(master.Fd()), Events: unix.POLLIN}}
			if _, err := unix.Poll(fds, 100); err != nil {
				// Signals can interrupt poll without changing PTY state.
				// Keep the original deadline and retry only that interruption.
				if errors.Is(err, unix.EINTR) {
					continue
				}
				t.Fatal(err)
			}
			if fds[0].Revents&unix.POLLIN == 0 {
				continue
			}
			value := make([]byte, 1024)
			n, err := unix.Read(int(master.Fd()), value)
			if err != nil {
				t.Fatalf("PTY read: %v output=%q", err, output)
			}
			output = append(output, value[:n]...)
		}
		if !bytes.Contains(output, []byte(want)) {
			t.Fatalf("PTY did not produce %q: %q", want, output)
		}
	}
	readUntil("foreground-prompt> ")
	// The echo doesn't contain the full result; only an executing shell can pass.
	if _, err = unix.Write(int(master.Fd()), []byte("printf 'foreground-%s\\n' command-ok; exit\r")); err != nil {
		t.Fatal(err)
	}
	readUntil("foreground-command-ok")
	if err = command.Wait(); err != nil {
		t.Fatalf("foreground helper: %v %s", err, diagnostic.String())
	}
	t.Log("terminal-foreground-before-spec: PASS; real PTY prompt and command, deterministic child-before-parent scheduling")
}
