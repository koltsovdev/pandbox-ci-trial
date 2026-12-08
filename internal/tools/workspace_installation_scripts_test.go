package tools

import (
	"os/exec"
	"testing"
)

func TestWorkspaceInstallationScripts(t *testing.T) {
	cmd := exec.Command("node", "--test", "workspace_installation.test.mjs")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("workspace installation scripts: %v\n%s", err, output)
	}
}
