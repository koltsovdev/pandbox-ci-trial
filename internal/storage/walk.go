package storage

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// walkEntryLimit bounds one directory walk; a larger tree is reported as
// partial instead of holding the measurement.
const walkEntryLimit = 2_000_000

type walkResult struct {
	bytes   int64
	entries int
	partial string
}

// walkAllocated sums the space allocated to everything under root that lives
// on root's own filesystem, like du -x: symbolic links are not followed,
// another mounted filesystem is skipped, and a file with several hard links
// is counted once. It stops at the context or the entry limit and then
// reports the measured part with the reason.
func walkAllocated(ctx context.Context, root string) (walkResult, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return walkResult{}, err
	}
	rootStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return walkResult{}, errors.New("file metadata is unavailable")
	}
	device := rootStat.Dev
	seen := map[uint64]bool{}
	var result walkResult
	stop := errors.New("stop")
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if result.partial == "" {
				result.partial = ReasonUnreadableEntries
			}
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if result.entries%1024 == 0 && ctx.Err() != nil {
			result.partial = ReasonTimeBudget
			return stop
		}
		if result.entries >= walkEntryLimit {
			result.partial = ReasonEntryLimit
			return stop
		}
		result.entries++
		info, err := entry.Info()
		if err != nil {
			if result.partial == "" {
				result.partial = ReasonUnreadableEntries
			}
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if st.Dev != device {
			// Another filesystem mounted inside the tree is not this one's space.
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.IsDir() && st.Nlink > 1 {
			if seen[st.Ino] {
				return nil
			}
			seen[st.Ino] = true
		}
		result.bytes += st.Blocks * 512
		return nil
	})
	if err != nil && !errors.Is(err, stop) {
		return result, err
	}
	return result, nil
}
