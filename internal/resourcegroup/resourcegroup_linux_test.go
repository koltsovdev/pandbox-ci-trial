//go:build linux

package resourcegroup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProbeDistinguishesMissingKillInterface(t *testing.T) {
	group := t.TempDir()
	for _, file := range []string{"cgroup.events", "cgroup.procs", "cgroup.kill"} {
		err := checkInterfaces(group)
		if err == nil || errors.Is(err, ErrKillMissing) != (file == "cgroup.kill") {
			t.Fatalf("missing %s: %v", file, err)
		}
		if err := os.WriteFile(filepath.Join(group, file), nil, 0200); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkInterfaces(group); err != nil {
		t.Fatal(err)
	}
}

func TestValidNameRejectsPathsOutsideDelegatedRoot(t *testing.T) {
	tests := []struct {
		name  string
		value string
		valid bool
	}{
		{name: "resource", value: "pandbox/session-1/execution_a", valid: true},
		{name: "empty", value: "", valid: false},
		{name: "absolute", value: "/host.slice", valid: false},
		{name: "parent", value: "pandbox/../host.slice", valid: false},
		{name: "dot", value: "pandbox/./execution", valid: false},
		{name: "separator", value: "pandbox/execution:1", valid: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validName(test.value); got != test.valid {
				t.Fatalf("validName(%q) = %v, want %v", test.value, got, test.valid)
			}
		})
	}
}
