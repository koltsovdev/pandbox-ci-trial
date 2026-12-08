package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestWalkCountsAllocatedSpaceOnce: a symbolic link is not followed and a
// file with two hard links is counted once; a stopped walk reports the
// measured part with its reason.
func TestWalkCountsAllocatedSpaceOnce(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	data := make([]byte, 256<<10)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "big"), append(data, data...), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err := walkAllocated(t.Context(), root)
	if err != nil || base.partial != "" || base.bytes < int64(len(data)) {
		t.Fatalf("base %+v %v", base, err)
	}
	if err := os.Link(filepath.Join(root, "file"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	linked, err := walkAllocated(t.Context(), root)
	if err != nil || linked.partial != "" || linked.bytes-base.bytes > 4096 || linked.entries != base.entries+2 {
		t.Fatalf("hard and symbolic links changed the total: %+v against %+v %v", linked, base, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if stopped, err := walkAllocated(ctx, root); err != nil || stopped.partial != "time_budget" {
		t.Fatalf("a stopped walk %+v %v", stopped, err)
	}
	if _, err := walkAllocated(t.Context(), filepath.Join(root, "absent")); err == nil {
		t.Fatal("an absent root measured")
	}
}
