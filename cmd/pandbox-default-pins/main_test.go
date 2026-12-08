package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The digests are those of the fixture's frozen inputs, which the tools
// package asserts against the live freeze.
func TestDigestsPrintTheStoredDigestOfEachSelection(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"digests", "-dir", "../../internal/tools/testdata/defaultpins"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 8 {
		t.Fatalf("%d lines: %s", len(lines), stdout.String())
	}
	if lines[2] != `{"platform":"linux/amd64","tool":"github-cli","version":"2.106.1","frozen_digest":"28a7bf38b3ab73b47a159da18bb3fc6177d914d334e9814afa209a6b1082bfa0"}` {
		t.Fatalf("line %s", lines[2])
	}
}

func TestGenerateRunsOnlyThePinnedMise(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "mise")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "pins")
	var stdout, stderr bytes.Buffer
	err := run(t.Context(), []string{"generate", "-mise", binary, "-out", out}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "is not the pinned mise for linux/") {
		t.Fatalf("unpinned mise: %v", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatal("a refused generation wrote output")
	}
	if err := run(t.Context(), []string{"generate"}, &stdout, &stderr); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("missing -mise: %v", err)
	}
}
