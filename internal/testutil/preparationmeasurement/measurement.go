// Package preparationmeasurement records Docker verification envelopes in CI.
package preparationmeasurement

import (
	"bufio"
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/preparationlimits"
)

//go:embed docker.bash
var dockerWrapper string

//go:embed cgroup.sh
var snapshot string

//go:embed run-and-sample.sh
var wrappedEntrypoint string

type Observer struct {
	Docker   string
	NanoCPUs int64
	dir      string
}

type Sample struct {
	Quota, Period, Memory, PIDs, MemoryPeak, PIDsPeak, CPUUsec int64
	ThrottledUsec                                              int64
	Swap, PIDsSource, host                                     string
}

const hostConfigFormat = "{{.HostConfig.NanoCpus}} {{.HostConfig.CpuShares}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}} {{.HostConfig.PidsLimit}}"

func New(t *testing.T) Observer {
	t.Helper()
	dir := t.TempDir()
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.CommandContext(t.Context(), docker, "info", "--format", "{{.NCPU}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	cpus, err := strconv.Atoi(strings.TrimSpace(string(output)))
	if err != nil {
		t.Fatal(err)
	}
	nanoCPUs, err := preparationlimits.NanoCPUs(cpus)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"docker": dockerWrapper, "docker-path": docker + "\n", "sample": snapshot, "run-and-sample": wrappedEntrypoint,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return Observer{Docker: filepath.Join(dir, "docker"), NanoCPUs: nanoCPUs, dir: dir}
}

// NewSingleCPUFixture changes only the Engine CPU count seen by the worker.
// Creation and cgroup read-back still run on the CI job's real Docker daemon.
func NewSingleCPUFixture(t *testing.T) Observer {
	t.Helper()
	observer := New(t)
	var err error
	observer.NanoCPUs, err = preparationlimits.NanoCPUs(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(observer.dir, "one-cpu"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	return observer
}

// AssertWorker checks every tool-worker receipt of the selected kind. The
// wrapper reads HostConfig after exit, before the worker's usual cleanup.
func (o Observer) AssertWorker(t *testing.T, kind string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(o.dir, "receipts"))
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, line := range strings.Split(string(raw), "\n") {
		host, sample, _ := strings.Cut(line, " | ")
		name, host, _ := strings.Cut(host, " ")
		if name != kind {
			continue
		}
		seen = true
		if err := checkHost(host, o.NanoCPUs, preparationlimits.Memory); err != nil {
			t.Fatal(err)
		}
		result, err := parseSample(sample)
		if err != nil {
			t.Fatal(err)
		}
		if err := result.Check(o.NanoCPUs, preparationlimits.Memory); err != nil {
			t.Fatal(err)
		}
		result.host = strings.TrimSpace(host)
		result.Log(t, kind)
	}
	if !seen {
		t.Fatalf("no Docker preparation measurement for %s", kind)
	}
}

func ConfirmationSnapshot(ctx context.Context, id string, nanoCPUs, memory int64) (Sample, error) {
	host, err := exec.CommandContext(ctx, "docker", "inspect", "--format", hostConfigFormat, id).Output()
	if err != nil {
		return Sample{}, fmt.Errorf("read confirmation HostConfig: %w", err)
	}
	if err := checkHost(string(host), nanoCPUs, memory); err != nil {
		return Sample{}, err
	}
	value, err := exec.CommandContext(ctx, "docker", "exec", id, "/bin/sh", "-ceu", snapshot+"\nread_cgroup_sample").Output()
	if err != nil {
		return Sample{}, fmt.Errorf("read confirmation cgroup: %w", err)
	}
	result, err := parseSample(string(value))
	if err != nil {
		return Sample{}, err
	}
	result.host = strings.TrimSpace(string(host))
	return result, result.Check(nanoCPUs, memory)
}

// TrackPIDs is needed only on kernels without pids.peak. Docker cleans the
// bounded sampling process with the isolated confirmation container.
func TrackPIDs(ctx context.Context, id string) (func() int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	const command = `i=0; while [ "$i" -lt 3600 ]; do read -r pids < /sys/fs/cgroup/pids.current; printf '%s\n' "$pids"; sleep 0.05; i=$((i+1)); done`
	cmd := exec.CommandContext(ctx, "docker", "exec", id, "/bin/sh", "-ceu", command)
	output, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	done := make(chan int64, 1)
	go func() {
		var peak int64
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			if pids, err := strconv.ParseInt(scanner.Text(), 10, 64); err == nil {
				peak = max(peak, pids)
			}
		}
		_ = cmd.Wait()
		done <- peak
	}()
	return func() int64 { cancel(); return <-done }, nil
}

func checkHost(raw string, nanoCPUs, memory int64) error {
	want := fmt.Sprintf("%d %d %d %d %d", nanoCPUs, preparationlimits.CPUShares, memory, memory, preparationlimits.PIDs)
	if strings.TrimSpace(raw) != want {
		return fmt.Errorf("unexpected Docker HostConfig NanoCpus/CpuShares/Memory/MemorySwap/PidsLimit %q, want %q", strings.TrimSpace(raw), want)
	}
	return nil
}

func parseSample(raw string) (Sample, error) {
	var s Sample
	if _, err := fmt.Sscan(raw, &s.Quota, &s.Period, &s.Memory, &s.Swap, &s.PIDs, &s.MemoryPeak, &s.PIDsPeak, &s.CPUUsec, &s.PIDsSource, &s.ThrottledUsec); err != nil {
		return Sample{}, fmt.Errorf("invalid cgroup resource sample %q: %w", raw, err)
	}
	return s, nil
}

func (s Sample) Check(nanoCPUs, memory int64) error {
	if s.Period <= 0 || s.Quota != nanoCPUs*s.Period/1e9 || s.Memory != memory ||
		(s.Swap != "0" && s.Swap != "unavailable") || s.PIDs != preparationlimits.PIDs ||
		(s.PIDsSource != "kernel" && s.PIDsSource != "sampled") ||
		s.MemoryPeak <= 0 || s.PIDsPeak <= 0 || s.CPUUsec <= 0 {
		return fmt.Errorf("unexpected preparation cgroup limits or peaks: %+v", s)
	}
	return nil
}

func (s Sample) Log(t *testing.T, kind string) {
	t.Helper()
	t.Logf("PANDBOX_PREPARATION_RESOURCES path=%s HostConfig[nanocpus/shares/memory/swap/pids]=%q cpu.max=%d/%d memory.max=%d memory.swap.max=%s pids.max=%d memory.peak=%d pids.peak=%d pids.peak_source=%s cpu.usage_usec=%d cpu.throttled_usec=%d",
		kind, s.host, s.Quota, s.Period, s.Memory, s.Swap, s.PIDs, s.MemoryPeak, s.PIDsPeak, s.PIDsSource, s.CPUUsec, s.ThrottledUsec)
}
