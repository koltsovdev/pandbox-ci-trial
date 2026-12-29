//go:build linux

// Package resourcegroup owns the cgroup v2 boundary used by the sandbox
// runtime. Process discovery under /proc is deliberately not part of this
// package: membership and forced termination are kernel-owned invariants.
package resourcegroup

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/cgroups/v3/cgroup2"
	"golang.org/x/sys/unix"
)

const DefaultMountpoint = "/sys/fs/cgroup"

// Group is a resource-owned cgroup. The path is always below the private
// cgroup namespace root exposed to one sandbox container.
type Group struct {
	mountpoint string
	name       string
	path       string
	manager    *cgroup2.Manager
}

func Create(mountpoint, name string) (*Group, error) {
	if cgroups.Mode() != cgroups.Unified {
		return nil, errors.New("cgroup v2 unified hierarchy is required")
	}
	if mountpoint == "" {
		mountpoint = DefaultMountpoint
	}
	if !validName(name) {
		return nil, errors.New("resource cgroup name must contain only safe path components")
	}
	groupName := "/" + name
	manager, err := cgroup2.NewManager(mountpoint, groupName, &cgroup2.Resources{})
	if err != nil {
		return nil, fmt.Errorf("create resource cgroup %q: %w", name, err)
	}
	group := &Group{mountpoint: mountpoint, name: groupName, path: filepath.Join(mountpoint, groupName), manager: manager}
	if err := group.checkKernelFiles(); err != nil {
		_ = manager.Delete()
		return nil, err
	}
	return group, nil
}

func (g *Group) Name() string { return g.name }

func (g *Group) Populated() (bool, error) {
	file, err := os.Open(filepath.Join(g.path, "cgroup.events"))
	if err != nil {
		return false, fmt.Errorf("open cgroup.events: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 2 && fields[0] == "populated" {
			value, err := strconv.Atoi(fields[1])
			if err != nil {
				return false, fmt.Errorf("parse cgroup populated value: %w", err)
			}
			return value != 0, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return false, fmt.Errorf("read cgroup.events: %w", err)
	}
	return false, errors.New("cgroup.events does not contain populated")
}

// KillStrict intentionally does not call cgroup2.Manager.Kill. Upstream falls
// back to enumerating PIDs when cgroup.kill is unavailable, which would weaken
// the lifecycle contract without making that change visible to callers.
func (g *Group) KillStrict() error {
	if err := os.WriteFile(filepath.Join(g.path, "cgroup.kill"), []byte("1"), 0); err != nil {
		return fmt.Errorf("write kernel cgroup.kill: %w", err)
	}
	return nil
}

func (g *Group) WaitEmpty(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		populated, err := g.Populated()
		if err != nil {
			return err
		}
		if !populated {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("resource cgroup remained populated")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (g *Group) Delete() error {
	if err := g.manager.Delete(); err != nil {
		return fmt.Errorf("delete resource cgroup: %w", err)
	}
	return nil
}

func (g *Group) checkKernelFiles() error {
	var stat unix.Statfs_t
	if err := unix.Statfs(g.mountpoint, &stat); err != nil {
		return fmt.Errorf("inspect cgroup filesystem: %w", err)
	}
	if stat.Type != unix.CGROUP2_SUPER_MAGIC {
		return errors.New("cgroup mount is not a cgroup v2 filesystem")
	}
	typeValue, err := g.manager.GetType()
	if err != nil {
		return fmt.Errorf("read cgroup type: %w", err)
	}
	if typeValue != cgroup2.Domain {
		return fmt.Errorf("resource cgroup type is %q, want domain", typeValue)
	}
	return checkInterfaces(g.path)
}

func checkInterfaces(path string) error {
	for _, name := range []string{"cgroup.events", "cgroup.procs", "cgroup.kill"} {
		if _, err := os.Stat(filepath.Join(path, name)); err != nil {
			if name == "cgroup.kill" && errors.Is(err, os.ErrNotExist) {
				return ErrKillMissing
			}
			return fmt.Errorf("required kernel cgroup interface %s: %w", name, err)
		}
	}
	return nil
}

// EnterCurrent moves the trusted launcher into a resource group. The launcher
// must call this before dropping privileges and execing any user-controlled
// program. This avoids Docker's default-seccomp rejection of clone3 without
// weakening seccomp or creating a fork-after-user-code window.
func EnterCurrent(mountpoint, name string) error {
	if mountpoint == "" {
		mountpoint = DefaultMountpoint
	}
	if !validName(name) {
		return errors.New("resource cgroup name must contain only safe path components")
	}
	target := filepath.Join(mountpoint, name, "cgroup.procs")
	if err := os.WriteFile(target, []byte(strconv.Itoa(os.Getpid())), 0); err != nil {
		return fmt.Errorf("place trusted launcher in resource cgroup: %w", err)
	}
	return nil
}

func validName(value string) bool {
	if value == "" || filepath.IsAbs(value) || filepath.Clean(value) != value {
		return false
	}
	for _, component := range strings.Split(value, "/") {
		if component == "" || component == "." || component == ".." || len(component) > 128 {
			return false
		}
		for _, character := range component {
			if !((character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9') || character == '-' || character == '_' || character == '.') {
				return false
			}
		}
	}
	return true
}
