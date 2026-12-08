//go:build linux

package resourcegroup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLayoutRemovesOnlyLocalPIDBudgetsAndPreservesOwnership(t *testing.T) {
	for _, rootLimit := range []string{"max", "512", "0"} {
		t.Run(rootLimit, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{Control, Workloads, Workloads + "/pandbox-execution-neighbor"} {
				if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
					t.Fatal(err)
				}
			}
			write := func(name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(Control+"/cgroup.procs", "")
			write("pids.max", rootLimit)
			write("cgroup.procs", "123\n")
			write("cgroup.controllers", "pids memory cpu\n")
			write(Control+"/pids.max", "384")
			write(Workloads+"/pids.max", "128")
			write(Workloads+"/pandbox-execution-neighbor/cgroup.procs", "456\n")
			for range 2 {
				layout, err := PrepareLayout(root)
				if err != nil {
					t.Fatal(err)
				}
				if layout.PIDPolicy != "shared" || layout.WorkloadLimit != "max" || layout.AncestorVisibility != "namespace_root_only" {
					t.Fatalf("layout=%+v", layout)
				}
				if raw, _ := os.ReadFile(filepath.Join(root, "pids.max")); string(raw) != rootLimit {
					t.Fatal("bootstrap changed namespace-root policy")
				}
				if raw, _ := os.ReadFile(filepath.Join(root, Workloads, "pandbox-execution-neighbor", "cgroup.procs")); string(raw) != "456\n" {
					t.Fatal("neighbor ownership changed")
				}
				raw, _ := json.Marshal(layout)
				var observed map[string]any
				_ = json.Unmarshal(raw, &observed)
				if _, ok := observed["management_pids_reserve"]; ok {
					t.Fatal("fabricated PID reserve")
				}
			}
		})
	}
}

func TestLayoutDoesNotRequirePIDControllerForLifecycle(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{"cgroup.procs": "", "cgroup.controllers": "cpu memory\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	layout, err := PrepareLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(layout.Total)
	if string(raw) != `{"unavailable":"ENOENT"}` {
		t.Fatalf("unknown PID maximum became unlimited or zero: %s", raw)
	}
	if _, err := os.Stat(filepath.Join(root, Workloads, "pids.max")); !os.IsNotExist(err) {
		t.Fatal("invented PID control file")
	}
}
