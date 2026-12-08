package preparationlimits

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerificationLauncherReportsCounterDeltasAndPreservesExit(t *testing.T) {
	dir := t.TempDir()
	pids := filepath.Join(dir, "pids.events")
	memory := filepath.Join(dir, "memory.events")
	cpu := filepath.Join(dir, "cpu.stat")
	for path, initial := range map[string]string{
		pids: "max 3\n", memory: "oom 9\noom_kill 0\n",
		cpu: "usage_usec 10\nnr_periods 3\nnr_throttled 0\nthrottled_usec 0\n",
	} {
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.ReplaceAll(ObserveCPUCommand, "/sys/fs/cgroup", dir)
	payload := `test -z "${PANDBOX_PREPARATION_EVIDENCE_NONCE-}" || exit 8
printf 'max 5\n' > "$1"
printf 'oom 10\noom_kill 0\n' > "$2"
printf 'usage_usec 25\nnr_periods 5\nnr_throttled 1\nthrottled_usec 7\n' > "$3"
exit 17`
	command := exec.Command("/bin/sh", "-c", script, "launcher", "/bin/sh", "-c", payload, "payload", pids, memory, cpu)
	command.Env = append(os.Environ(), EvidenceNonceEnv+"=test-nonce")
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 17 {
		t.Fatalf("launch exit = %v, output %q", err, output)
	}
	events := ReadEvidence(string(output), "test-nonce")
	if events != (Events{PIDDenials: 2}) {
		t.Fatalf("resource events = %+v", events)
	}
	if code, _ := events.Failure(); code != "preparation_pid_limit" {
		t.Fatalf("resource reason = %q", code)
	}
	if unbound := ReadEvidence(string(output), "another-nonce"); unbound != (Events{}) {
		t.Fatalf("unbound resource events = %+v", unbound)
	}
	before, after, found := ReadCPUEvidence(string(output), "test-nonce")
	delta, monotonic := after.Since(before)
	if !found || !monotonic || delta != (CPUCounters{Usage: 15, Periods: 2, ThrottledPeriods: 1, Throttled: 7}) {
		t.Fatalf("CPU evidence is missing or incorrect: %+v", delta)
	}
	if _, _, found := ReadCPUEvidence(string(output), "another-nonce"); found {
		t.Fatal("unexpected CPU evidence with wrong nonce")
	}
	if _, _, found := ReadCPUEvidence(cpuEvidencePrefix+"test-nonce 1 2 3 4 5 6 7", "test-nonce"); found {
		t.Fatal("incomplete CPU evidence was accepted")
	}
	if _, monotonic := before.Since(after); monotonic {
		t.Fatal("reset counters were accepted")
	}
}

func TestVerificationMemoryEvidenceRequiresAnOOMKill(t *testing.T) {
	for _, fixture := range []struct {
		name string
		data string
		oom  bool
		code string
	}{
		{"kill delta", "4 1 5 2", false, "preparation_memory_limit"},
		{"engine OOM state", "", true, "preparation_memory_limit"},
		{"unchanged counters", "4 1 4 1", false, ""},
		{"counter reset", "5 6 4 1", false, ""},
		{"invalid counter", "4 x 5 2", false, ""},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			events := ReadEvidence(evidencePrefix+"test-nonce "+fixture.data, "test-nonce")
			events.OOMKilled = fixture.oom
			if code, _ := events.Failure(); code != fixture.code {
				t.Fatalf("resource reason = %q, want %q (events %+v)", code, fixture.code, events)
			}
		})
	}
}
