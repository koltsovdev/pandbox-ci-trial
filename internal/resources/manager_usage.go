package resources

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type managerUsage struct {
	at                    time.Time
	cpu                   int64
	hasCPU                bool
	readBytes, writeBytes *uint64
}

func readManagerUsage() managerUsage {
	usage := managerUsage{at: time.Now()}
	var ru unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &ru) == nil {
		usage.cpu, usage.hasCPU = ru.Utime.Nano()+ru.Stime.Nano(), true
	}
	if raw, err := os.ReadFile("/proc/self/io"); err == nil {
		for line := range strings.SplitSeq(string(raw), "\n") {
			key, value, _ := strings.Cut(line, ":")
			switch key {
			case "read_bytes":
				usage.readBytes = ioCounter(value)
			case "write_bytes":
				usage.writeBytes = ioCounter(value)
			}
		}
	}
	return usage
}

func ioCounter(value string) *uint64 {
	n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func (current managerUsage) deltaAttrs(previous managerUsage) []slog.Attr {
	if previous.at.IsZero() || !current.at.After(previous.at) {
		return nil
	}
	attrs := []slog.Attr{slog.Time("manager_usage_sampled_at", current.at),
		slog.Int64("manager_usage_interval_ms", current.at.Sub(previous.at).Milliseconds())}
	if current.hasCPU && previous.hasCPU && current.cpu >= previous.cpu {
		attrs = append(attrs, slog.Int64("manager_cpu_ns_delta", current.cpu-previous.cpu))
	}
	if current.readBytes != nil && previous.readBytes != nil && *current.readBytes >= *previous.readBytes {
		attrs = append(attrs, slog.Uint64("manager_read_bytes_delta", *current.readBytes-*previous.readBytes))
	}
	if current.writeBytes != nil && previous.writeBytes != nil && *current.writeBytes >= *previous.writeBytes {
		attrs = append(attrs, slog.Uint64("manager_write_bytes_delta", *current.writeBytes-*previous.writeBytes))
	}
	return attrs
}
