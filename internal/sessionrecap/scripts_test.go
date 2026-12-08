package sessionrecap

import (
	"os/exec"
	"testing"
)

func TestHistoryReader(t *testing.T) {
	cmd := exec.Command("node", "--test", "history.test.mjs", "claude_history.test.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
