package runtime

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/resourcegroup"
)

// The installer mounts only this installation's slice read-only into the
// Manager and worker. No host cgroup namespace or system bus is required.
func MountedPoolSlice() fs.FS {
	const root = "/run/pandbox-slice"
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return os.DirFS(root)
}

// A dash would introduce another parent in the systemd hierarchy.
var poolSliceName = regexp.MustCompile(`^pandbox[0-9a-f]{32}\.slice$`)

func PoolSliceName(installation string) string {
	return "pandbox" + installation + ".slice"
}

// The slice may have no children yet. Its controllers are available even
// then. The Manager also verifies delegation in an actual Docker scope.
func ReadPoolSlice(slice fs.FS, budget ResourcePoolBudget) (ResourceAmount, error) {
	var values []string
	for _, name := range []string{"cgroup.controllers", "cpu.max", "memory.max", "memory.swap.max"} {
		data, err := fs.ReadFile(slice, name)
		if err != nil {
			return ResourceAmount{}, err
		}
		values = append(values, strings.TrimSpace(string(data)))
	}
	// This non-root group has the same kernel interface as the scopes
	// below it. Check existence only. The file is write-only.
	if _, err := fs.Stat(slice, "cgroup.kill"); errors.Is(err, fs.ErrNotExist) {
		return ResourceAmount{}, resourcegroup.ErrKillMissing
	} else if err != nil {
		return ResourceAmount{}, err
	}
	applied, err := ParseResourcePoolLimits(strings.Join(values, "\n"))
	// A larger Engine can keep its previous, tighter slice until setup
	// runs again. Never spend any of the current installation reserve.
	if err != nil || applied.NanoCPUs < ResourcePoolMinNanoCPUs || applied.MemoryBytes < ResourcePoolMinMemoryBytes ||
		applied.NanoCPUs > budget.Budget.NanoCPUs || applied.MemoryBytes > budget.Budget.MemoryBytes {
		return ResourceAmount{}, errors.New("systemd slice is outside the sandbox budget")
	}
	return applied, nil
}

// poolSliceUsageInterval separates the two CPU samples of PoolSliceUsage.
const poolSliceUsageInterval = 200 * time.Millisecond

// Slice CPU usage is cumulative in microseconds. Like Docker stats, show
// the rate over a short interval and omit usage if either sample is lost.
func PoolSliceUsage(ctx context.Context, slice fs.FS) *ResourceAmount {
	read := func() (int64, error) {
		data, err := fs.ReadFile(slice, "cpu.stat")
		if err != nil {
			return 0, err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if value, ok := strings.CutPrefix(line, "usage_usec "); ok {
				return strconv.ParseInt(value, 10, 64)
			}
		}
		return 0, errors.New("slice CPU usage is unavailable")
	}
	before, err := read()
	if err != nil {
		return nil
	}
	start := time.Now()
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(poolSliceUsageInterval):
	}
	after, err := read()
	elapsed := time.Since(start).Microseconds()
	if err != nil || after < before {
		return nil
	}
	data, err := fs.ReadFile(slice, "memory.current")
	if err != nil {
		return nil
	}
	memory, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || memory < 0 {
		return nil
	}
	return &ResourceAmount{NanoCPUs: (after - before) * nanoCPUsPerCPU / elapsed, MemoryBytes: memory}
}
