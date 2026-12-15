package resources

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"math"
	"sort"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const (
	resourceRankLimit    = 5
	resourceRankMaxBytes = 2 << 10
	topCPUField          = "top_cpu"
	topMemoryField       = "top_memory"
)

type resourceRanks struct {
	cpu, memory        []rankedContainer
	started, completed time.Time
	manager            []slog.Attr
}

type rankedContainer struct {
	container       appRuntime.ResourceContainer
	cpuAt, memoryAt time.Time
	cpu             float64
	memory          uint64
}

func (r *resourceRanks) add(entry *containerReading, cpuKnown, memoryKnown bool) {
	row := rankedContainer{container: entry.container, cpu: entry.cpu, memory: entry.memory}
	if cpuKnown {
		row.cpuAt = entry.cpuAt
	}
	if memoryKnown {
		row.memoryAt = entry.memoryAt
		r.memory = retainRank(r.memory, row, func(a, b rankedContainer) int { return cmp.Compare(b.memory, a.memory) })
	}
	if cpuKnown {
		r.cpu = retainRank(r.cpu, row, func(a, b rankedContainer) int { return cmp.Compare(b.cpu, a.cpu) })
	}
}

// Retain only the values that can appear in the next event, even on large Engines.
func retainRank(rows []rankedContainer, row rankedContainer, compare func(rankedContainer, rankedContainer) int) []rankedContainer {
	index := sort.Search(len(rows), func(i int) bool {
		order := compare(row, rows[i])
		return order < 0 || order == 0 && row.container.ID < rows[i].container.ID
	})
	if index == resourceRankLimit {
		return rows
	}
	if len(rows) < resourceRankLimit {
		rows = append(rows, rankedContainer{})
	}
	copy(rows[index+1:], rows[index:])
	rows[index] = row
	return rows
}

func (r *resourceRanks) logAttrs(attrs []slog.Attr, at time.Time) []slog.Attr {
	attrs = append(attrs, slog.Time("collection_started_at", r.started), slog.Time("collection_completed_at", r.completed),
		slog.Int("top_cpu_count", len(r.cpu)), slog.Int("top_memory_count", len(r.memory)))
	cpu := make([]rankedLogRow, 0, len(r.cpu))
	for _, container := range r.cpu {
		row := container.logRow(at, container.cpuAt)
		if !math.IsNaN(container.cpu) && !math.IsInf(container.cpu, 0) {
			row.Percent = &container.cpu
		}
		cpu = append(cpu, row)
	}
	memory := make([]rankedLogRow, 0, len(r.memory))
	for _, container := range r.memory {
		row := container.logRow(at, container.memoryAt)
		row.Bytes = &container.memory
		memory = append(memory, row)
	}
	attrs = append(attrs, slog.Any(topCPUField, packRankedRows(cpu)), slog.Any(topMemoryField, packRankedRows(memory)))
	return append(attrs, r.manager...)
}

// Trim whole rows from the bottom so the result is always valid JSON.
// The separate count fields report the number of rows before byte trimming.
func packRankedRows(rows []rankedLogRow) diagnostics.PackedLogJSON {
	for n := len(rows); n > 0; n-- {
		encoded, err := json.Marshal(rows[:n])
		if err == nil && len(encoded) <= resourceRankMaxBytes {
			return diagnostics.PackedLogJSON(encoded)
		}
	}
	return "[]"
}

type rankedLogRow struct {
	Name        string   `json:"name"`
	ObservedAt  string   `json:"observed_at"`
	AgeSeconds  int64    `json:"age_seconds"`
	CPUKnown    bool     `json:"cpu_known"`
	MemoryKnown bool     `json:"memory_known"`
	Kind        string   `json:"kind,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
	Percent     *float64 `json:"percent,omitempty"`
	Bytes       *uint64  `json:"bytes,omitempty"`
}

func (row rankedContainer) logRow(at, observedAt time.Time) rankedLogRow {
	result := rankedLogRow{
		Name:        safeContainerName(row.container.ID),
		ObservedAt:  observedAt.UTC().Format(time.RFC3339Nano),
		AgeSeconds:  int64(max(0, at.Sub(observedAt)/time.Second)),
		CPUKnown:    !row.cpuAt.IsZero(),
		MemoryKnown: !row.memoryAt.IsZero(),
	}
	switch kind := row.container.Kind; kind {
	case appRuntime.ResourceManager, appRuntime.ResourceMongo, appRuntime.ResourceBuildKit, appRuntime.ResourceSandbox:
		result.Kind = string(kind)
	}
	if id := row.container.SessionID; isHexID(id, 24) {
		result.SessionID = id
	}
	return result
}

// Docker names can contain user data. An Engine ID prefix can identify the
// container without exporting its name, image reference or arbitrary labels.
func safeContainerName(id string) string {
	if isHexID(id, 64) {
		return "container-" + id[:12]
	}
	digest := sha256.Sum256([]byte(id))
	return "container-" + hex.EncodeToString(digest[:6])
}

func isHexID(id string, size int) bool {
	if len(id) != size {
		return false
	}
	for _, r := range id {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
