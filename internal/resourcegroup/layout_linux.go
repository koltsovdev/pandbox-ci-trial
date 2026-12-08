//go:build linux

package resourcegroup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const Workloads = "workloads"
const Control = "control"
const MaxResourceOwners = 16

type Layout struct {
	PIDPolicy          string `json:"pid_policy"`
	Total              any    `json:"sandbox_pids_limit"`
	WorkloadLimit      any    `json:"workload_pids_limit"`
	AncestorVisibility string `json:"ancestor_visibility"`
}

// PrepareLayout runs at trusted bootstrap, before user launches. Recorded group
// paths are never reinterpreted. PID delegation is optional observation support,
// independent of the cgroup.kill/placement capabilities tested by the probe.
func PrepareLayout(root string) (Layout, error) {
	if root == "" {
		root = DefaultMountpoint
	}
	for _, name := range []string{Control, Workloads} {
		if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil && !os.IsExist(err) {
			return Layout{}, err
		}
	}
	members, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err != nil {
		return Layout{}, err
	}
	for _, pid := range strings.Fields(string(members)) {
		if err := os.WriteFile(filepath.Join(root, Control, "cgroup.procs"), []byte(pid), 0); err != nil && !errors.Is(err, syscall.ESRCH) {
			return Layout{}, fmt.Errorf("place management process: %w", err)
		}
	}
	controllers, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil {
		return Layout{}, err
	}
	if strings.Contains(" "+strings.TrimSpace(string(controllers))+" ", " pids ") {
		_ = os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("+pids"), 0)
		_ = os.WriteFile(filepath.Join(root, Workloads, "cgroup.subtree_control"), []byte("+pids"), 0)
	}
	// Apply the current policy to both local groups. The namespace root may
	// reflect an external limit and is observed without modification.
	for _, name := range []string{Control, Workloads} {
		path := filepath.Join(root, name, "pids.max")
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return Layout{}, err
		}
		if err := os.WriteFile(path, []byte("max"), 0); err != nil {
			return Layout{}, fmt.Errorf("clear local PID limit: %w", err)
		}
	}
	return Layout{PIDPolicy: "shared", Total: observedPIDLimit(root), WorkloadLimit: observedPIDLimit(filepath.Join(root, Workloads)), AncestorVisibility: "namespace_root_only"}, nil
}

func observedPIDLimit(root string) any {
	raw, err := os.ReadFile(filepath.Join(root, "pids.max"))
	if err != nil {
		reason := "read_failed"
		if errors.Is(err, os.ErrNotExist) {
			reason = "ENOENT"
		} else if errors.Is(err, os.ErrPermission) {
			reason = "EACCES"
		}
		return map[string]string{"unavailable": reason}
	}
	value := strings.TrimSpace(string(raw))
	if value == "max" {
		return value
	}
	limit, err := strconv.ParseInt(value, 10, 64)
	if err != nil || limit < 0 {
		return map[string]string{"unavailable": "invalid_value"}
	}
	return limit
}
