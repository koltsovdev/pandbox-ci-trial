//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/resourcegroup"
	"golang.org/x/sys/unix"
)

type result struct {
	resourcegroup.Layout
	CgroupVersion string   `json:"cgroup_version"`
	CgroupType    string   `json:"cgroup_type"`
	CgroupKill    bool     `json:"cgroup_kill"`
	AtomicLaunch  bool     `json:"atomic_launch"`
	InitReaping   bool     `json:"container_init_reaping"`
	PayloadUID    uint32   `json:"payload_uid"`
	PayloadGID    uint32   `json:"payload_gid"`
	Groups        []string `json:"groups"`
	Kernel        string   `json:"kernel"`
}

type payload struct {
	command *exec.Cmd
	group   *resourcegroup.Group
	ready   *bufio.Reader
	done    chan error
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "__payload" {
		if err := runPayload(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "cgroup probe payload failed:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "cgroup v2 delegation probe failed:", err)
		if errors.Is(err, resourcegroup.ErrKillMissing) {
			os.Exit(resourcegroup.ProbeKillMissing)
		}
		os.Exit(1)
	}
}

func run() error {
	if os.Geteuid() != 0 {
		return errors.New("trusted probe must run as root; payloads are dropped to the sandbox account")
	}
	account, err := user.Lookup("sandbox")
	if err != nil {
		return fmt.Errorf("lookup sandbox account: %w", err)
	}
	uid64, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return fmt.Errorf("parse sandbox uid: %w", err)
	}
	gid64, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		return fmt.Errorf("parse sandbox gid: %w", err)
	}
	uid, gid := uint32(uid64), uint32(gid64)
	identifier, err := randomID()
	if err != nil {
		return err
	}
	layout, err := resourcegroup.PrepareLayout(resourcegroup.DefaultMountpoint)
	if err != nil {
		return err
	}
	parent := resourcegroup.Workloads + "/pandbox-probe-" + identifier
	names := []string{parent + "/terminal-1", parent + "/execution-a", parent + "/execution-b"}
	groups := make([]*resourcegroup.Group, 0, len(names))
	defer func() {
		for index := len(groups) - 1; index >= 0; index-- {
			_ = groups[index].KillStrict()
			_ = groups[index].WaitEmpty(time.Second)
			_ = groups[index].Delete()
		}
		_ = os.Remove(filepath.Join(resourcegroup.DefaultMountpoint, parent))
	}()
	for _, name := range names {
		group, err := resourcegroup.Create(resourcegroup.DefaultMountpoint, name)
		if err != nil {
			return err
		}
		groups = append(groups, group)
	}

	payloads := make([]*payload, 0, len(groups))
	for index, group := range groups {
		entry, err := startPayload(group, names, index, uid, gid)
		if err != nil {
			return err
		}
		payloads = append(payloads, entry)
	}
	defer func() {
		for _, entry := range payloads {
			_ = entry.command.Process.Kill()
		}
	}()

	for index, entry := range payloads {
		if err := waitReady(entry, names[index]); err != nil {
			return err
		}
		populated, err := entry.group.Populated()
		if err != nil {
			return fmt.Errorf("inspect resource group %s: %w", names[index], err)
		}
		if !populated {
			return fmt.Errorf("resource group %s is not populated", names[index])
		}
	}

	// Kill only execution A. The terminal and execution B must remain alive.
	if err := groups[1].KillStrict(); err != nil {
		return err
	}
	if err := groups[1].WaitEmpty(2 * time.Second); err != nil {
		return err
	}
	select {
	case <-payloads[1].done:
	case <-time.After(2 * time.Second):
		return errors.New("killed execution was not reaped")
	}
	for _, index := range []int{0, 2} {
		populated, err := groups[index].Populated()
		if err != nil {
			return fmt.Errorf("inspect neighbor group %s: %w", names[index], err)
		}
		if !populated {
			return fmt.Errorf("neighbor group %s was affected by scoped kill", names[index])
		}
	}

	for _, index := range []int{0, 2} {
		if err := groups[index].KillStrict(); err != nil {
			return err
		}
		if err := groups[index].WaitEmpty(2 * time.Second); err != nil {
			return err
		}
		select {
		case <-payloads[index].done:
		case <-time.After(2 * time.Second):
			return fmt.Errorf("resource %s was not reaped", names[index])
		}
	}
	for index := len(groups) - 1; index >= 0; index-- {
		if err := groups[index].Delete(); err != nil {
			return err
		}
	}
	groups = nil
	if err := os.Remove(filepath.Join(resourcegroup.DefaultMountpoint, parent)); err != nil {
		return fmt.Errorf("delete probe cgroup parent: %w", err)
	}
	initReaping, err := verifyContainerInitReaping()
	if err != nil {
		return fmt.Errorf("verify container init reaping: %w", err)
	}

	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return fmt.Errorf("read kernel version: %w", err)
	}
	value := result{Layout: layout, CgroupVersion: "v2", CgroupType: "domain", CgroupKill: true, AtomicLaunch: true, InitReaping: initReaping, PayloadUID: uid, PayloadGID: gid, Groups: names, Kernel: chars(uts.Release[:])}
	return json.NewEncoder(os.Stdout).Encode(value)
}

// verifyContainerInitReaping creates one bounded double-fork fixture. The
// direct child is always owned by Cmd.Wait; its short-lived descendant is
// deliberately orphaned, must be adopted by container PID 1, and must then
// disappear after exit. PID plus start ticks distinguish collection from PID
// reuse. This is a behavioural check: process names do not prove init semantics.
func verifyContainerInitReaping() (bool, error) {
	directory, err := os.MkdirTemp("", "pandbox-init-probe-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(directory)
	ready := filepath.Join(directory, "ready")
	release := filepath.Join(directory, "release")
	script := `(/bin/sh -ceu '
ready="$1"; release="$2"
start=$(awk "{print \$22}" /proc/$$/stat)
printf "%s %s\n" "$$" "$start" > "$ready.tmp"
mv "$ready.tmp" "$ready"
while [ ! -e "$release" ]; do sleep 0.01; done
' child "$1" "$2") &`
	command := exec.Command("/bin/sh", "-ceu", script, "probe", ready, release)
	if err = command.Start(); err != nil {
		return false, err
	}
	if err = command.Wait(); err != nil {
		return false, fmt.Errorf("wait orphan fixture parent: %w", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	var pid int
	var started uint64
	for time.Now().Before(deadline) {
		value, readErr := os.ReadFile(ready)
		if readErr == nil {
			if _, scanErr := fmt.Sscanf(string(value), "%d %d", &pid, &started); scanErr != nil {
				return false, fmt.Errorf("parse orphan identity: %w", scanErr)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 1 || started == 0 {
		return false, errors.New("orphan fixture did not publish a stable identity")
	}
	defer func() {
		if sameProcess(pid, started) {
			_ = unix.Kill(pid, unix.SIGKILL)
		}
	}()
	for time.Now().Before(deadline) {
		parent, currentStart, _, readErr := processIdentity(pid)
		if readErr == nil && currentStart == started && parent == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	parent, currentStart, _, err := processIdentity(pid)
	if err != nil || currentStart != started || parent != 1 {
		return false, fmt.Errorf("orphan was not adopted by container init: parent=%d error=%v", parent, err)
	}
	if err = os.WriteFile(release, []byte("release\n"), 0o600); err != nil {
		return false, err
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !sameProcess(pid, started) {
			return true, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, _, state, _ := processIdentity(pid)
	return false, fmt.Errorf("container init did not reap orphan %d (state %q)", pid, state)
}

func sameProcess(pid int, started uint64) bool {
	_, current, _, err := processIdentity(pid)
	return err == nil && current == started
}

func processIdentity(pid int) (int, uint64, byte, error) {
	value, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, err
	}
	end := strings.LastIndexByte(string(value), ')')
	if end < 0 {
		return 0, 0, 0, errors.New("invalid process stat")
	}
	fields := strings.Fields(string(value[end+1:]))
	if len(fields) < 20 || len(fields[0]) != 1 {
		return 0, 0, 0, errors.New("short process stat")
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, 0, err
	}
	started, err := strconv.ParseUint(fields[19], 10, 64)
	return parent, started, fields[0][0], err
}

func startPayload(group *resourcegroup.Group, allGroups []string, ownIndex int, uid, gid uint32) (*payload, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve trusted probe launcher: %w", err)
	}
	root := resourcegroup.DefaultMountpoint
	ownPath := "/" + allGroups[ownIndex]
	forbidden := []string{filepath.Join(root, "cgroup.procs")}
	for index, name := range allGroups {
		if index != ownIndex {
			forbidden = append(forbidden, filepath.Join(root, name, "cgroup.procs"))
		}
	}
	arguments := []string{"__payload", allGroups[ownIndex], ownPath, strconv.FormatUint(uint64(uid), 10), strconv.FormatUint(uint64(gid), 10)}
	arguments = append(arguments, forbidden...)
	command := exec.Command(executable, arguments...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start trusted payload launcher for %s: %w", group.Name(), err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return &payload{command: command, group: group, ready: bufio.NewReader(stdout), done: done}, nil
}

func runPayload(arguments []string) error {
	if len(arguments) < 5 {
		return errors.New("trusted payload launcher arguments are incomplete")
	}
	groupName, expectedPath := arguments[0], arguments[1]
	uid64, err := strconv.ParseUint(arguments[2], 10, 32)
	if err != nil {
		return fmt.Errorf("parse payload uid: %w", err)
	}
	gid64, err := strconv.ParseUint(arguments[3], 10, 32)
	if err != nil {
		return fmt.Errorf("parse payload gid: %w", err)
	}
	if err := resourcegroup.EnterCurrent(resourcegroup.DefaultMountpoint, groupName); err != nil {
		return err
	}
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return fmt.Errorf("verify launcher membership: %w", err)
	}
	if strings.TrimSpace(string(membership)) != "0::"+expectedPath {
		return fmt.Errorf("launcher membership is %q, want %q", strings.TrimSpace(string(membership)), "0::"+expectedPath)
	}
	if err := unix.Setgroups(nil); err != nil {
		return fmt.Errorf("drop supplementary groups: %w", err)
	}
	if err := unix.Setgid(int(gid64)); err != nil {
		return fmt.Errorf("drop payload gid: %w", err)
	}
	if err := unix.Setuid(int(uid64)); err != nil {
		return fmt.Errorf("drop payload uid: %w", err)
	}
	if os.Geteuid() != int(uid64) || os.Getegid() != int(gid64) {
		return errors.New("payload privilege drop was not applied")
	}
	script := `set -eu
test "$(cat /proc/self/cgroup)" = "$1"
shift
for target do
  if sh -c 'echo $$ > "$1"' sh "$target" 2>/dev/null; then exit 70; fi
done
printf 'READY\n'
trap '' TERM
while :; do sleep 1; done
`
	shellArguments := []string{"sh", "-ceu", script, "probe", "0::" + expectedPath}
	shellArguments = append(shellArguments, arguments[4:]...)
	return syscall.Exec("/bin/sh", shellArguments, os.Environ())
}

func waitReady(entry *payload, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	line := make(chan struct {
		value string
		err   error
	}, 1)
	go func() {
		value, err := entry.ready.ReadString('\n')
		line <- struct {
			value string
			err   error
		}{value, err}
	}()
	select {
	case result := <-line:
		if result.err != nil || result.value != "READY\n" {
			return fmt.Errorf("payload in %s failed membership/isolation check: output=%q error=%v", name, result.value, result.err)
		}
		return nil
	case err := <-entry.done:
		return fmt.Errorf("payload in %s exited before readiness: %w", name, err)
	case <-ctx.Done():
		return fmt.Errorf("payload in %s did not become ready: %w", name, ctx.Err())
	}
}

func randomID() (string, error) {
	value := make([]byte, 8)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("generate probe identity: %w", err)
	}
	return hex.EncodeToString(value), nil
}

func chars(value []byte) string {
	result := make([]byte, 0, len(value))
	for _, character := range value {
		if character == 0 {
			break
		}
		result = append(result, character)
	}
	return string(result)
}
