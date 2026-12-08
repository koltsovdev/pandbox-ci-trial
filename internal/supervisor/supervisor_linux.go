//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/resourcegroup"
	"github.com/koltsovdev/pandbox/internal/runtimewire"
	"golang.org/x/sys/unix"
)

type Mode string

const (
	ModeTerminal    Mode = "terminal"
	ModeExecution   Mode = "execution"
	ModeInitializer Mode = "initializer"
	launcherVerb         = "__pandbox_cgroup_launch"
)

type Config struct {
	DeadlineAt            time.Time
	AcceptedAt            time.Time
	ResourceID            string
	RuntimeIncarnation    string
	Mode                  Mode
	StatePath             string
	SpecSocket            string
	Grace                 time.Duration
	Poll                  time.Duration
	Control               io.Writer
	Cancel                <-chan os.Signal
	Stdin, Stdout, Stderr *os.File
	CgroupRoot, Launcher  string
}
type State struct {
	DeadlineAt         *time.Time `json:"deadline_at,omitempty"`
	ResourceID         string     `json:"resource_id"`
	RuntimeIncarnation string     `json:"runtime_incarnation,omitempty"`
	Mode               Mode       `json:"mode"`
	Status             string     `json:"status"`
	Cgroup             string     `json:"cgroup"`
	SupervisorPID      int        `json:"supervisor_pid"`
	PayloadPID         int        `json:"payload_pid"`
	PayloadStart       uint64     `json:"payload_start"`
	StopRequestedAt    *time.Time `json:"stop_requested_at,omitempty"`
	RootExited         bool       `json:"root_exited"`
	ExitCode           *int       `json:"exit_code,omitempty"`
	ExitSignal         string     `json:"exit_signal,omitempty"`
	RootEndedAt        *time.Time `json:"root_ended_at,omitempty"`
	OutputBarrier      bool       `json:"output_barrier,omitempty"`
	OutputEndedAt      *time.Time `json:"output_ended_at,omitempty"`
	OutputIncomplete   bool       `json:"output_incomplete,omitempty"`
	OutputFailure      string     `json:"output_failure,omitempty"`
	OutputPendingBytes int64      `json:"output_pending_bytes,omitempty"`
	StartedAt          time.Time  `json:"started_at"`
	EndedAt            *time.Time `json:"ended_at,omitempty"`
	Reason             string     `json:"reason,omitempty"`
	CleanupReason      string     `json:"cleanup_reason,omitempty"`
	OperationReason    string     `json:"operation_reason,omitempty"`
}
type Result struct {
	ExitCode int
	Reason   string
}
type processRef struct {
	pid       int
	startTime uint64
	pidfd     int
}

// Run owns exactly one kernel cgroup. The trusted supervisor remains outside
// it; only the pre-exec launcher and every payload descendant enter it.
func Run(ctx context.Context, cfg Config) (Result, error) {
	if err := validateConfig(ctx, cfg); err != nil {
		return Result{}, err
	}
	if cfg.Grace <= 0 {
		cfg.Grace = 2 * time.Second
	}
	if cfg.Poll <= 0 {
		cfg.Poll = 20 * time.Millisecond
	}
	// This timer is independent of the runtime event loop and output relay.
	// time.NewTimer uses monotonic time after this single UTC conversion.
	runCtx, disarm := executionDeadlineContext(ctx, cfg.DeadlineAt, cfg.AcceptedAt, time.Now())
	defer disarm()
	spec, err := ReadProcessSpecContext(runCtx, cfg.SpecSocket, cfg.Mode, cfg.ResourceID)
	if err != nil {
		if runCtx.Err() == context.DeadlineExceeded && !cfg.DeadlineAt.IsZero() {
			return expiredBeforeLaunch(cfg)
		}
		return Result{}, err
	}
	if cfg.CgroupRoot == "" {
		cfg.CgroupRoot = resourcegroup.DefaultMountpoint
	}
	if cfg.Launcher == "" {
		var err error
		cfg.Launcher, err = os.Executable()
		if err != nil {
			return Result{}, fmt.Errorf("resolve trusted launcher: %w", err)
		}
	}
	if runCtx.Err() != nil {
		return expiredBeforeLaunch(cfg)
	}
	groupName := resourceGroupName(cfg.Mode, cfg.ResourceID)
	group, err := resourcegroup.Create(cfg.CgroupRoot, groupName)
	if err != nil {
		return Result{}, fmt.Errorf("create owned process group: %w", err)
	}
	accepted := false
	defer func() {
		// A startup failure must not exit while a launcher or early descendant
		// still occupies the group. Runtime uses this pre-acceptance stop boundary
		// to distinguish failed startup from loss of an accepted resource owner.
		if !accepted {
			ensureGroupStopped(group, cfg.Grace, cfg.Poll, func(error) {
				notifyLifecycle(cfg.Control, "startup_cleanup_unconfirmed", State{ResourceID: cfg.ResourceID, RuntimeIncarnation: cfg.RuntimeIncarnation, Status: "stopping", Cgroup: group.Name(), SupervisorPID: os.Getpid()}, "termination_unconfirmed")
			})
		}
		_ = group.Delete()
	}()
	var relay *outputRelay
	stdout, stderr := cfg.Stdout, cfg.Stderr
	if cfg.Mode != ModeTerminal {
		relay, err = newOutputRelay(cfg.Stdout, cfg.Stderr)
		if err != nil {
			return Result{}, err
		}
		stdout, stderr = relay.stdout(), relay.stderr()
	}
	defer func() {
		if relay != nil {
			relay.abort()
		}
	}()

	readyReader, readyWriter, err := os.Pipe()
	if err != nil {
		return Result{}, fmt.Errorf("create launcher readiness pipe: %w", err)
	}
	defer readyReader.Close()
	specReader, specWriter, err := os.Pipe()
	if err != nil {
		return Result{}, fmt.Errorf("create launcher specification pipe: %w", err)
	}
	defer specReader.Close()
	args := []string{launcherVerb, cfg.CgroupRoot, groupName}
	command := exec.Command(cfg.Launcher, args...)
	command.Stdin, command.Stdout, command.Stderr = cfg.Stdin, stdout, stderr
	command.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8"}
	command.Dir = "/"
	command.ExtraFiles = []*os.File{readyWriter, specReader}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if runCtx.Err() != nil {
		readyWriter.Close()
		specWriter.Close()
		return expiredBeforeLaunch(cfg)
	}
	if err := command.Start(); err != nil {
		readyWriter.Close()
		specWriter.Close()
		return Result{}, fmt.Errorf("start trusted launcher: %w", err)
	}
	if relay != nil {
		relay.start()
	}
	readyWriter.Close()
	specReader.Close()
	launchDue := time.Now().Add(processSpecTimeout)
	if due, ok := runCtx.Deadline(); ok && due.Before(launchDue) {
		launchDue = due
	}
	_ = specWriter.SetWriteDeadline(launchDue)
	_ = readyReader.SetReadDeadline(launchDue)
	if err := dispatchProcessSpec(cfg, command.Process.Pid, specWriter, spec); err != nil {
		specWriter.Close()
		_ = command.Process.Kill()
		_ = command.Wait()
		return Result{}, fmt.Errorf("send launcher process spec: %w", err)
	}
	if err := specWriter.Close(); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return Result{}, fmt.Errorf("close launcher process spec: %w", err)
	}
	if cfg.Mode == ModeExecution && cfg.Stdin != nil {
		// The payload holds its own copy. Without this one, a live input pipe
		// reports EPIPE as soon as the payload exits instead of buffering into
		// a pipe nobody reads.
		_ = cfg.Stdin.Close()
	}
	root, err := readProcess(command.Process.Pid)
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return Result{}, fmt.Errorf("identify payload launcher: %w", err)
	}
	defer root.close()
	if err := awaitLauncherReady(readyReader); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return Result{}, err
	}
	state := State{ResourceID: cfg.ResourceID, RuntimeIncarnation: cfg.RuntimeIncarnation, Mode: cfg.Mode, Status: "running", Cgroup: group.Name(), SupervisorPID: os.Getpid(), PayloadPID: root.pid, PayloadStart: root.startTime, StartedAt: time.Now().UTC()}
	if !cfg.DeadlineAt.IsZero() {
		deadline := cfg.DeadlineAt.UTC()
		state.DeadlineAt = &deadline
	}
	if err := writeState(cfg.StatePath, state); err != nil {
		_ = root.signal(unix.SIGKILL)
		_ = group.KillStrict()
		_ = command.Wait()
		return Result{}, err
	}
	accepted = true
	waitResult := make(chan error, 1)
	var completion atomic.Pointer[rootCompletion]
	go func() { err := command.Wait(); completion.Store(&rootCompletion{at: time.Now()}); waitResult <- err }()
	stopReason, waitErr := observeRootBoundary(ctx, runCtx, cfg, waitResult, &completion)
	if stopReason == "" {
		setRootResult(&state, waitErr, "payload_exited")
		if err := persistRootResult(runCtx, cfg, group, &state); err != nil {
			return Result{}, err
		}
		if cfg.Mode != ModeInitializer {
			disarm()
		}
		notifyLifecycle(cfg.Control, "root_completed", state, "")
		if cfg.Mode == ModeTerminal {
			ensureGroupStopped(group, cfg.Grace, cfg.Poll, func(error) {
				state.Status, state.CleanupReason = "stopping", "termination_unconfirmed"
				_ = writeState(cfg.StatePath, state)
			})
			commitOutputBarrier(cfg, relay, &state)
		} else if cfg.Mode == ModeExecution {
			populated, err := group.Populated()
			if err != nil {
				state.Status, state.CleanupReason = "unknown", "population_unavailable"
				if writeErr := writeState(cfg.StatePath, state); writeErr != nil {
					return Result{}, fmt.Errorf("persist root exit result: %v; record resource state: %w", err, writeErr)
				}
				commitOutputBarrier(cfg, relay, &state)
				return Result{ExitCode: *state.ExitCode, Reason: state.Reason}, fmt.Errorf("check retained process group: %w", err)
			}
			if populated {
				state.Status = "retained"
			} else {
				state.Status, state.EndedAt = "ended", state.RootEndedAt
			}
			if err := writeState(cfg.StatePath, state); err != nil {
				return Result{ExitCode: *state.ExitCode, Reason: state.Reason}, err
			}
			commitOutputBarrier(cfg, relay, &state)
			if populated {
				if reason, err := waitForInitializerEmpty(ctx, cfg.Cancel, group, cfg.Poll); err != nil {
					state.Status, state.CleanupReason, state.OperationReason = "stopping", "termination_requested", reason
					if writeErr := writeState(cfg.StatePath, state); writeErr != nil {
						return Result{}, fmt.Errorf("persist retained-group stop: %v; write supervisor state: %w", err, writeErr)
					}
					ensureGroupStopped(group, cfg.Grace, cfg.Poll, func(stopErr error) {
						state.Status, state.CleanupReason = "stopping", "termination_unconfirmed"
						_ = writeState(cfg.StatePath, state)
						_ = stopErr
					})
				}
			}
		} else {
			if reason, err := waitForInitializerEmpty(runCtx, cfg.Cancel, group, cfg.Poll); err != nil {
				if ctx.Err() == nil && runCtx.Err() == context.DeadlineExceeded {
					reason = "deadline_exceeded"
				}
				state.Status, state.CleanupReason, state.OperationReason = "stopping", "termination_requested", reason
				if err := writeState(cfg.StatePath, state); err != nil {
					notifyLifecycle(cfg.Control, "termination_state_persist_failed", state, "state_write_failed")
				}
				ensureGroupStopped(group, cfg.Grace, cfg.Poll, func(error) {
					state.Status, state.CleanupReason = "stopping", "termination_unconfirmed"
					_ = writeState(cfg.StatePath, state)
				})
			}
			commitOutputBarrier(cfg, relay, &state)
		}
	} else {
		if err := terminateRootAndGroup(ctx, cfg, group, root, waitResult, &state, stopReason); err != nil {
			return Result{}, err
		}
		if err := persistRootResult(ctx, cfg, group, &state); err != nil {
			return Result{}, err
		}
		notifyLifecycle(cfg.Control, "root_completed", state, "")
		ensureGroupStopped(group, cfg.Grace, cfg.Poll, func(error) {
			state.Status, state.CleanupReason = "stopping", "termination_unconfirmed"
			_ = writeState(cfg.StatePath, state)
		})
		commitOutputBarrier(cfg, relay, &state)
	}

	now := time.Now().UTC()
	state.Status, state.EndedAt, state.CleanupReason = "ended", &now, ""
	if err := writeState(cfg.StatePath, state); err != nil {
		return Result{ExitCode: *state.ExitCode, Reason: state.Reason}, err
	}
	notifyLifecycle(cfg.Control, "resource_drained", state, "")
	return Result{ExitCode: *state.ExitCode, Reason: state.Reason}, nil
}

// Initializers finish only when their required tree drains. Unlike ordinary
// executions, a cancel after root exit must still stop that tree. The signal
// observer only cancels the wait; this Run owner serializes all state changes.
func waitForInitializerEmpty(ctx context.Context, signals <-chan os.Signal, group *resourcegroup.Group, poll time.Duration) (string, error) {
	waitCtx, cancel := context.WithCancel(ctx)
	done, exited := make(chan struct{}), make(chan struct{})
	reasons := make(chan string, 1)
	go func() {
		defer close(exited)
		select {
		case <-signals:
			reasons <- "execution_cancelled"
			cancel()
		case <-ctx.Done():
			reasons <- "runtime_stopped"
			cancel()
		case <-done:
		}
	}()
	err := waitForEmpty(waitCtx, group, poll)
	close(done)
	cancel()
	<-exited
	if err == nil {
		return "", nil
	}
	select {
	case reason := <-reasons:
		return reason, err
	default:
		if ctx.Err() != nil {
			return "runtime_stopped", err
		}
		return "resource_lost", err
	}
}

func terminateRootAndGroup(ctx context.Context, cfg Config, group *resourcegroup.Group, root processRef, waitResult <-chan error, state *State, reason string) error {
	state.Status, state.CleanupReason, state.OperationReason = "stopping", "termination_requested", reason
	requestedAt := time.Now().UTC()
	state.StopRequestedAt = &requestedAt
	if err := writeState(cfg.StatePath, *state); err != nil {
		notifyLifecycle(cfg.Control, "termination_state_persist_failed", *state, "state_write_failed")
	}
	_ = root.signal(unix.SIGTERM)
	timer := time.NewTimer(cfg.Grace)
	defer timer.Stop()
	var waitErr error
	select {
	case waitErr = <-waitResult:
	case <-timer.C:
		_ = root.signal(unix.SIGKILL)
		if err := group.KillStrict(); err != nil {
			state.Status, state.CleanupReason = "stopping", "termination_unconfirmed"
			_ = writeState(cfg.StatePath, *state)
		}
		waitErr = awaitRootConfirmation(cfg, state, waitResult)
	case <-ctx.Done():
		_ = group.KillStrict()
		waitErr = awaitRootConfirmation(cfg, state, waitResult)
	}
	setRootResult(state, waitErr, reason)
	return nil
}

func setRootResult(state *State, waitErr error, reason string) {
	if state.RootExited {
		return
	}
	now := time.Now().UTC()
	state.RootExited = true
	state.ExitCode = intPointer(exitCode(waitErr))
	state.ExitSignal = exitSignal(waitErr)
	state.RootEndedAt = &now
	state.Reason = reason
}

type rootResultGroup interface {
	KillStrict() error
	Populated() (bool, error)
}

// persistRootResult commits the immutable command outcome before any wait on
// the remaining resource group. A caller may keep owning that group after the
// execution itself is terminal.
func persistRootResult(ctx context.Context, cfg Config, group rootResultGroup, state *State) error {
	backoff := 100 * time.Millisecond
	stopRequested := false
	for {
		if err := writeState(cfg.StatePath, *state); err == nil {
			return nil
		} else {
			notifyLifecycle(cfg.Control, "root_result_persist_failed", *state, "state_write_failed")
		}
		select {
		case <-cfg.Cancel:
			// Cancellation is a separate operation signal, including after an
			// initializer root exits. Keep its immutable wait result intact.
			state.Status = "stopping"
			state.OperationReason = "execution_cancelled"
		default:
		}
		if (ctx.Err() != nil || state.Status == "stopping") && !stopRequested {
			if ctx.Err() != nil && state.OperationReason == "" {
				state.OperationReason = "runtime_stopped"
				if errors.Is(ctx.Err(), context.DeadlineExceeded) && !cfg.DeadlineAt.IsZero() {
					state.OperationReason = "deadline_exceeded"
				}
			}
			if state.StopRequestedAt == nil {
				now := time.Now().UTC()
				state.StopRequestedAt = &now
			}
			state.Status, state.CleanupReason = "stopping", "root_result_persist_failed"
			_ = group.KillStrict()
			stopRequested = true
		}
		if stopRequested {
			populated, err := group.Populated()
			if err == nil && !populated {
				return errors.New("root exit result could not be committed after resource cleanup")
			}
		}
		_ = waitPoll(context.Background(), backoff)
		if backoff < 2*time.Second {
			backoff *= 2
			if backoff > 2*time.Second {
				backoff = 2 * time.Second
			}
		}
	}
}

func commitOutputBarrier(cfg Config, relay *outputRelay, state *State) {
	if relay == nil || state.OutputBarrier {
		return
	}
	result := relay.barrier()
	now := time.Now().UTC()
	state.OutputBarrier, state.OutputEndedAt = true, &now
	state.OutputIncomplete, state.OutputFailure, state.OutputPendingBytes = result.incomplete, result.reason, result.pendingBytes
	if err := writeState(cfg.StatePath, *state); err != nil {
		state.OutputIncomplete, state.OutputFailure = true, "output_barrier_state_write_failed"
	}
	notifyLifecycle(cfg.Control, "output_barrier", *state, state.OutputFailure)
}

type lifecycleEvent struct {
	Type  string `json:"type"`
	State State  `json:"state"`
	Error string `json:"error,omitempty"`
}

func notifyLifecycle(writer io.Writer, eventType string, state State, reason string) {
	if writer == nil {
		return
	}
	event := lifecycleEvent{Type: eventType, State: state, Error: reason}
	if file, ok := writer.(*os.File); ok {
		// Notifications are an optimization over the durable receipt. A stalled
		// runtime reader must not prevent observing cancellation or group drain.
		var frame bytes.Buffer
		if runtimewire.WriteFrame(&frame, event) != nil {
			return
		}
		fd := int(file.Fd())
		if unix.SetNonblock(fd, true) != nil {
			return
		}
		if writeRelayBytes(fd, frame.Bytes(), time.Now().Add(outputWriteTimeout)) != nil {
			// Do not append another frame after an uncertain partial write. The
			// runtime reconciles the same committed receipt through its poller.
			_ = file.Close()
		}
		return
	}
	_ = runtimewire.WriteFrame(writer, event)
}

func exitSignal(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	waitStatus, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !waitStatus.Signaled() {
		return ""
	}
	return waitStatus.Signal().String()
}

// Launch performs the trusted move-before-exec sequence. User code cannot run
// before membership is verified and root credentials have been discarded.
func Launch(arguments []string) error {
	if len(arguments) != 3 || arguments[0] != launcherVerb {
		return errors.New("invalid trusted launcher invocation")
	}
	root, name := arguments[1], arguments[2]
	var err error
	specFile := os.NewFile(4, "launcher-process-spec")
	if specFile == nil {
		return errors.New("launcher process specification descriptor is unavailable")
	}
	var spec ProcessSpec
	if err := runtimewire.ReadFrame(specFile, &spec); err != nil {
		return fmt.Errorf("read launcher process spec: %w", err)
	}
	if err := specFile.Close(); err != nil {
		return fmt.Errorf("close launcher process spec: %w", err)
	}
	if err := spec.Validate(spec.Mode, spec.ResourceID); err != nil {
		return err
	}
	if err = resourcegroup.EnterCurrent(root, name); err != nil {
		return err
	}
	if err = verifyMembership(name); err != nil {
		return err
	}
	if err = unix.Setgroups([]int{}); err != nil {
		return fmt.Errorf("drop supplementary groups: %w", err)
	}
	if err = unix.Setgid(int(spec.GID)); err != nil {
		return fmt.Errorf("set payload gid: %w", err)
	}
	if err = unix.Setuid(int(spec.UID)); err != nil {
		return fmt.Errorf("set payload uid: %w", err)
	}
	if uint32(os.Geteuid()) != spec.UID || uint32(os.Getegid()) != spec.GID {
		return errors.New("payload credentials were not applied")
	}
	if err = os.Chdir(spec.Cwd); err != nil {
		return fmt.Errorf("change payload working directory: %w", err)
	}
	os.Clearenv()
	for _, entry := range spec.Environment {
		name, value, _ := strings.Cut(entry, "=")
		if err = os.Setenv(name, value); err != nil {
			return fmt.Errorf("apply payload environment: %w", err)
		}
	}
	path, err := exec.LookPath(spec.Argv[0])
	if err != nil {
		return fmt.Errorf("resolve payload executable: %w", err)
	}
	ready := os.NewFile(3, "launcher-ready")
	if ready == nil {
		return errors.New("launcher readiness descriptor is unavailable")
	}
	if _, err = ready.WriteString("ready\n"); err != nil {
		return fmt.Errorf("confirm launcher readiness: %w", err)
	}
	if err = ready.Close(); err != nil {
		return fmt.Errorf("close launcher readiness descriptor: %w", err)
	}
	return syscall.Exec(path, spec.Argv, os.Environ())
}

// The launcher blocks on this frame. Assign foreground before releasing it:
// an interactive shell started in the background can SIGTTIN itself, and a
// later TIOCSPGRP does not resume that stopped process.
func dispatchProcessSpec(cfg Config, payloadPID int, writer io.Writer, spec ProcessSpec) error {
	if cfg.Mode == ModeTerminal && cfg.Stdin != nil {
		if err := unix.IoctlSetPointerInt(int(cfg.Stdin.Fd()), unix.TIOCSPGRP, payloadPID); err != nil && !errors.Is(err, unix.ENOTTY) {
			return fmt.Errorf("assign foreground process group: %w", err)
		}
	}
	return WriteProcessSpec(writer, spec)
}

func IsLauncher(arguments []string) bool { return len(arguments) > 0 && arguments[0] == launcherVerb }

func validateConfig(ctx context.Context, cfg Config) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	if cfg.ResourceID == "" || strings.ContainsAny(cfg.ResourceID, "/\\\x00") {
		return errors.New("safe resource ID is required")
	}
	if cfg.Mode != ModeTerminal && cfg.Mode != ModeExecution && cfg.Mode != ModeInitializer {
		return errors.New("supervisor mode must be terminal, execution, or initializer")
	}
	if !filepath.IsAbs(cfg.StatePath) || !filepath.IsAbs(cfg.SpecSocket) {
		return errors.New("absolute state path and process spec socket are required")
	}
	return nil
}
func resourceGroupName(mode Mode, id string) string {
	sum := sha256.Sum256([]byte(string(mode) + "\x00" + id))
	return resourcegroup.Workloads + "/pandbox-" + string(mode) + "-" + hex.EncodeToString(sum[:16])
}
func awaitLauncherReady(reader *os.File) error {
	value := make([]byte, 6)
	if _, err := io.ReadFull(reader, value); err != nil {
		return fmt.Errorf("trusted launcher failed before payload acceptance: %w", err)
	}
	if string(value) != "ready\n" {
		return errors.New("trusted launcher returned invalid readiness proof")
	}
	return nil
}
func verifyMembership(name string) error {
	value, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return fmt.Errorf("verify launcher cgroup: %w", err)
	}
	want := "/" + strings.TrimPrefix(name, "/")
	for _, line := range strings.Split(strings.TrimSpace(string(value)), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 && parts[0] == "0" && parts[1] == "" && strings.HasSuffix(parts[2], want) {
			return nil
		}
	}
	return fmt.Errorf("launcher is not in expected cgroup %q", want)
}

// An accepted stop is lifecycle-owned, not request-context-owned. Keep the
// supervisor alive and retry a transient kernel/control-plane failure until
// cgroup.events proves that no owned process remains.
func ensureGroupStopped(group *resourcegroup.Group, _ time.Duration, poll time.Duration, unconfirmed func(error)) {
	for {
		populated, err := group.Populated()
		if err == nil && !populated {
			return
		}
		if err != nil {
			unconfirmed(err)
		} else if err = group.KillStrict(); err != nil {
			unconfirmed(err)
		}
		if poll < 250*time.Millisecond {
			poll = 250 * time.Millisecond
		}
		_ = waitPoll(context.Background(), poll)
	}
}
func waitForEmpty(ctx context.Context, group *resourcegroup.Group, poll time.Duration) error {
	for {
		populated, err := group.Populated()
		if err != nil {
			return err
		}
		if !populated {
			return nil
		}
		if err = waitPoll(ctx, poll); err != nil {
			return err
		}
	}
}
func readProcess(pid int) (processRef, error) {
	contents, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return processRef{}, err
	}
	end := strings.LastIndexByte(string(contents), ')')
	if end < 0 {
		return processRef{}, errors.New("invalid process stat")
	}
	fields := strings.Fields(string(contents[end+1:]))
	if len(fields) < 20 {
		return processRef{}, errors.New("short process stat")
	}
	started, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return processRef{}, err
	}
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return processRef{}, fmt.Errorf("open stable payload handle: %w", err)
	}
	return processRef{pid: pid, startTime: started, pidfd: pidfd}, nil
}
func (p processRef) signal(signal unix.Signal) error {
	if p.pidfd < 0 {
		return errors.New("pidfd process identity is required")
	}
	return unix.PidfdSendSignal(p.pidfd, signal, nil, 0)
}
func (p *processRef) close() {
	if p.pidfd >= 0 {
		_ = unix.Close(p.pidfd)
		p.pidfd = -1
	}
}
func waitPoll(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func writeState(filename string, state State) error {
	if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
		return fmt.Errorf("create supervisor state directory: %w", err)
	}
	value, err := json.Marshal(state)
	if err != nil {
		return err
	}
	temporary := filename + ".tmp"
	file, err := os.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open supervisor state temporary file: %w", err)
	}
	if _, err = file.Write(append(value, '\n')); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("write supervisor state: %w", err)
	}
	if err = os.Rename(temporary, filename); err != nil {
		return fmt.Errorf("commit supervisor state: %w", err)
	}
	directory, err := os.Open(filepath.Dir(filename))
	if err != nil {
		return fmt.Errorf("open supervisor state directory: %w", err)
	}
	err = directory.Sync()
	closeErr = directory.Close()
	if err != nil {
		return fmt.Errorf("sync supervisor state directory: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close supervisor state directory: %w", closeErr)
	}
	return nil
}
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		return exitError.ExitCode()
	}
	return -1
}
func intPointer(value int) *int { return &value }
