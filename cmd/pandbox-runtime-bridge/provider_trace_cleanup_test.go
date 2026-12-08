//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProviderTraceCleanupCannotFollowPayloadSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret-canary")
	if err := os.WriteFile(outside, []byte("PRIVATE_CANARY"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "bundle", "escape")); err != nil {
		t.Fatal(err)
	}
	if err := cleanupProviderTrace(root); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(outside); err != nil || string(raw) != "PRIVATE_CANARY" {
		t.Fatal("raw trace cleanup escaped ownership")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("raw staging was not drained")
	}
}
