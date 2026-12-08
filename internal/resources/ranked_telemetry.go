package resources

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"sort"
	"strconv"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

const resourceRankLimit = 5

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
	for index, row := range r.cpu {
		key := "top_cpu_" + strconv.Itoa(index+1)
		attrs = row.logAttrs(attrs, key, at, row.cpuAt)
		attrs = append(attrs, slog.Float64(key+"_percent", row.cpu))
	}
	for index, row := range r.memory {
		key := "top_memory_" + strconv.Itoa(index+1)
		attrs = row.logAttrs(attrs, key, at, row.memoryAt)
		attrs = append(attrs, slog.Uint64(key+"_bytes", row.memory))
	}
	return append(attrs, r.manager...)
}

func (row rankedContainer) logAttrs(attrs []slog.Attr, key string, at, observedAt time.Time) []slog.Attr {
	attrs = append(attrs, slog.String(key+"_name", safeContainerName(row.container.ID)),
		slog.Time(key+"_observed_at", observedAt), slog.Int64(key+"_age_seconds", int64(max(0, at.Sub(observedAt)/time.Second))),
		slog.Bool(key+"_cpu_known", !row.cpuAt.IsZero()), slog.Bool(key+"_memory_known", !row.memoryAt.IsZero()))
	switch kind := row.container.Kind; kind {
	case appRuntime.ResourceManager, appRuntime.ResourceMongo, appRuntime.ResourceBuildKit, appRuntime.ResourceSandbox:
		attrs = append(attrs, slog.String(key+"_kind", string(kind)))
	}
	if id := row.container.SessionID; isHexID(id, 24) {
		attrs = append(attrs, slog.String(key+"_session_id", id))
	}
	return attrs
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
