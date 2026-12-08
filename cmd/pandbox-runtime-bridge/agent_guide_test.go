//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgentGuidePrecedencePreservesUserContentAndRejectsSymlinks(t *testing.T) {
	for _, files := range [][]string{{"AGENTS.override.md", "AGENTS.md"}, {"CLAUDE.md"}} {
		t.Run(files[len(files)-1], func(t *testing.T) {
			home := t.TempDir()
			directory := filepath.Join(home, "config", "instructions")
			block := guideStart + "\nFactual fixture\n" + guideEnd + "\n"
			write := func() error { return maintainAgentGuide(home, "config/instructions", files, strings.NewReader(block)) }
			if err := write(); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(directory)
			if err != nil || info.Mode().Perm() != 0700 {
				t.Fatalf("missing private directory: %v %v", info, err)
			}
			for selected := range files {
				for i, file := range files {
					content := ""
					if i >= selected {
						content = "User sentinel: " + file + "\n"
					}
					if err := os.WriteFile(filepath.Join(directory, file), []byte(content), 0600); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 {
					if err := write(); err != nil {
						t.Fatal(err)
					}
				}
				for i, file := range files {
					data, err := os.ReadFile(filepath.Join(directory, file))
					if err != nil {
						t.Fatal(err)
					}
					if i == selected {
						if strings.Count(string(data), guideStart) != 1 || !strings.Contains(string(data), "User sentinel: "+file) {
							t.Fatalf("lost or duplicate instructions: %q", data)
						}
					} else if strings.Contains(string(data), guideStart) {
						t.Fatal("ignored instruction file changed")
					}
				}
			}
			outside := filepath.Join(home, "private")
			os.WriteFile(outside, []byte("Private sentinel"), 0600)
			os.Remove(filepath.Join(directory, files[0]))
			if err := os.Symlink(outside, filepath.Join(directory, files[0])); err != nil {
				t.Fatal(err)
			}
			if err := write(); err == nil {
				t.Fatal("symlink instruction was accepted")
			}
			data, _ := os.ReadFile(outside)
			if string(data) != "Private sentinel" {
				t.Fatal("symlink target changed")
			}
			if err := os.Symlink(home, filepath.Join(home, "linked")); err != nil {
				t.Fatal(err)
			}
			if err := maintainAgentGuide(home, "linked/config", files, strings.NewReader(block)); err == nil {
				t.Fatal("symlink directory was accepted")
			}
		})
	}
}

func TestAgentGuideLeavesUnchangedInstructionsUntouched(t *testing.T) {
	home := t.TempDir()
	directory := filepath.Join(home, "instructions")
	block := guideStart + "\nFactual fixture\n" + guideEnd + "\n"
	write := func() {
		t.Helper()
		if err := maintainAgentGuide(home, "instructions", []string{"AGENTS.md"}, strings.NewReader(block)); err != nil {
			t.Fatal(err)
		}
	}
	write()
	target := filepath.Join(directory, "AGENTS.md")
	if err := os.WriteFile(target, []byte("User sentinel\n\n"+block+"Trailing user rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A fixed past mtime makes a rewrite observable regardless of clock resolution.
	past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(target, past, past); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	write()
	after, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !after.ModTime().Equal(past) {
		t.Fatalf("unchanged instructions were rewritten: same inode=%v mtime=%v", os.SameFile(before, after), after.ModTime())
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "AGENTS.md" {
		t.Fatalf("temporary guide files remained: %v", entries)
	}
}

func TestAgentGuideRejectsMalformedPrecedenceAndBlocks(t *testing.T) {
	block := guideStart + "\nFacts\n" + guideEnd + "\n"
	for _, files := range [][]string{nil, {""}, {".."}, {"../AGENTS.md"}, {"same", "same"}} {
		if err := maintainAgentGuide(t.TempDir(), ".config", files, strings.NewReader(block)); err == nil {
			t.Fatalf("invalid files accepted: %v", files)
		}
	}
	home := t.TempDir()
	if err := maintainAgentGuide(home, ".config", []string{"instructions"}, strings.NewReader(block)); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{guideStart, guideEnd, guideStart + guideEnd + guideStart + guideEnd, strings.Repeat("x", 32769)} {
		os.WriteFile(filepath.Join(home, ".config", "instructions"), []byte(content), 0600)
		if err := maintainAgentGuide(home, ".config", []string{"instructions"}, strings.NewReader(block)); err == nil {
			t.Fatal("malformed user block accepted")
		}
	}
}
