package diagnostics

import (
	"context"
	"log/slog"
	"sync"
)

// Traffic counters only accept application-owned field names, never resource
// IDs, URLs, prompts, payloads or credentials. Memory is bounded by the schema.
var traffic = struct {
	sync.Mutex
	values map[string]map[string]int64
}{values: map[string]map[string]int64{}}

func CountTraffic(event, field string, amount int64) {
	traffic.Lock()
	defer traffic.Unlock()
	fields := traffic.values[event]
	if fields == nil {
		fields = map[string]int64{}
		traffic.values[event] = fields
	}
	if len(fields) < 128 || fields[field] != 0 {
		fields[field] += amount
	}
}

func MaximumTraffic(event, field string, value int64) {
	traffic.Lock()
	defer traffic.Unlock()
	if traffic.values[event] == nil {
		traffic.values[event] = map[string]int64{}
	}
	traffic.values[event][field] = max(traffic.values[event][field], value)
}

func FlushTraffic(gauges map[string]int64) {
	traffic.Lock()
	values := traffic.values
	traffic.values = map[string]map[string]int64{}
	traffic.Unlock()
	if values["workspace_stream_stats"] == nil {
		values["workspace_stream_stats"] = map[string]int64{}
	}
	for key, value := range gauges {
		values["workspace_stream_stats"][key] = value
	}
	for _, event := range []string{"workspace_stream_stats", "http_traffic_stats", "runtime_bridge_stats"} {
		attrs := []slog.Attr{slog.String("event", event)}
		for key, value := range values[event] {
			if value != 0 || key == "max_client_frames" || key == "max_client_bytes" || key == "subscribers" {
				attrs = append(attrs, slog.Int64(key, value))
			}
		}
		slog.Default().LogAttrs(context.Background(), slog.LevelInfo, "Application traffic totals", attrs...)
	}
}
