package observability

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"slices"
	"strings"
)

// projectionFields is the fixed allowlist of flat numeric resource fields a
// runtime may attach to part 0 of a diagnostic snapshot (runtime-agent
// resource-diagnostics.mjs snapshotProjection). The value tells whether the
// field is a ratio (float, e.g. PSI avg10 percent, load average) or a count
// in the unit its name carries (_bytes, _usec, _ms, _pages_total).
//
// A metric the runtime could not read is never sent as 0: its numeric field is
// absent and its name is listed in projection_unavailable. Graylog therefore
// distinguishes "unavailable" (`_exists_` false, name listed) from a real 0.
// Engine-host fields describe the whole engine (the Docker VM on a Mac) and
// repeat identically in every Sandbox; they must not be summed across Sandboxes.
var projectionFields = func() map[string]bool {
	fields := map[string]bool{}
	pressure := func(prefix string, kinds, windows []string) {
		for _, kind := range kinds {
			for _, window := range windows {
				if window == "total" {
					fields[prefix+"_"+kind+"_total_usec"] = false
				} else {
					fields[prefix+"_"+kind+"_"+window] = true
				}
			}
		}
	}
	for _, group := range []string{"sandbox", "control", "workloads"} {
		for _, resource := range []string{"cpu", "memory", "io"} {
			pressure(group+"_"+resource+"_pressure", []string{"some", "full"}, []string{"avg10", "total"})
		}
		for _, name := range []string{"memory_current_bytes", "pids_current", "cpu_usage_usec", "cpu_throttled_usec"} {
			fields[group+"_"+name] = false
		}
	}
	// System-level CPU "full" is undefined by the kernel and is not projected.
	pressure("engine_host_cpu_pressure", []string{"some"}, []string{"avg10", "avg60", "total"})
	pressure("engine_host_memory_pressure", []string{"some", "full"}, []string{"avg10", "avg60", "total"})
	pressure("engine_host_io_pressure", []string{"some", "full"}, []string{"avg10", "avg60", "total"})
	for _, name := range []string{
		"engine_host_memory_total_bytes", "engine_host_memory_available_bytes", "engine_host_swap_total_bytes", "engine_host_swap_free_bytes",
		"engine_host_swap_in_pages_total", "engine_host_swap_out_pages_total", "engine_host_pgscan_kswapd_pages_total", "engine_host_pgscan_direct_pages_total",
		"engine_host_pgsteal_kswapd_pages_total", "engine_host_pgsteal_direct_pages_total", "engine_host_oom_kill_total", "engine_host_cpu_count",
		"runtime_state_volume_available_bytes", "runtime_state_volume_total_bytes", "runtime_state_volume_available_inodes", "runtime_state_volume_total_inodes",
		"sample_interval_ms", "sample_expected_interval_ms", "tick_lag_ms", "sample_duration_ms", "skipped_ticks", "tick_busy_ms", "previous_emit_duration_ms", "sample_complete",
	} {
		fields[name] = false
	}
	for _, name := range []string{"engine_host_load1", "engine_host_load5", "engine_host_load15"} {
		fields[name] = true
	}
	return fields
}()

// projectionAttrs validates the projection: known keys only, finite and
// non-negative numbers; counts are clamped to int64. Anything else becomes
// unavailable rather than a number.
func projectionAttrs(values map[string]json.RawMessage, unavailable []string) []slog.Attr {
	if len(values) == 0 && len(unavailable) == 0 {
		return nil
	}
	attrs := []slog.Attr{}
	missing := map[string]struct{}{}
	for _, name := range unavailable {
		if _, known := projectionFields[name]; known {
			missing[name] = struct{}{}
		}
	}
	for name, raw := range values {
		ratio, known := projectionFields[name]
		if !known {
			continue
		}
		var value float64
		if json.Unmarshal(raw, &value) != nil || string(bytes.TrimSpace(raw)) == "null" || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			missing[name] = struct{}{}
			continue
		}
		delete(missing, name)
		if ratio {
			attrs = append(attrs, slog.Float64(name, value))
		} else {
			count := int64(math.MaxInt64)
			if value < math.MaxInt64 {
				count = int64(math.Round(value))
			}
			attrs = append(attrs, slog.Int64(name, count))
		}
	}
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for name := range missing {
			names = append(names, name)
		}
		slices.Sort(names)
		attrs = append(attrs, slog.String("projection_unavailable", strings.Join(names, ",")))
	}
	return attrs
}
