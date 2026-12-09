// Package preparationlimits defines the release-owned resource envelope for
// short-lived verification containers.
package preparationlimits

import (
	"errors"
	"strconv"
)

const (
	// Sized against the Chromium and Codex preparation workloads.
	MaxNanoCPUs = 1_500_000_000
	CPUShares   = 256
	Memory      = 1536 << 20
	PIDs        = 512
)

func NanoCPUs(engineCPUs int) (int64, error) {
	const perCPU = 1_000_000_000
	if engineCPUs < 1 {
		return 0, errors.New("could not determine a positive Docker Engine CPU count")
	}
	if engineCPUs >= (MaxNanoCPUs+perCPU-1)/perCPU {
		return MaxNanoCPUs, nil
	}
	return int64(engineCPUs) * perCPU, nil
}

// DockerArgs applies the envelope at Docker CLI create or run time.
func DockerArgs(nanoCPUs int64) []string {
	memory := strconv.Itoa(Memory)
	return []string{
		"--cpus", strconv.FormatFloat(float64(nanoCPUs)/1e9, 'f', -1, 64),
		"--cpu-shares", strconv.Itoa(CPUShares),
		"--memory", memory, "--memory-swap", memory,
		"--pids-limit", strconv.Itoa(PIDs), "--cgroupns", "private",
	}
}
