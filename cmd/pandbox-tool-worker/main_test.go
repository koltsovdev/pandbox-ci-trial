package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWorkerHeartbeatDistinguishesStartupFromReadiness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heartbeat")
	markReady, stop := startWorkerHeartbeat(t.Context(), path)
	defer stop()
	initial, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stamp, initializing := strings.CutPrefix(strings.TrimSpace(string(initial)), "initializing ")
	started, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || !initializing || started < time.Now().Add(-time.Second).Unix() {
		t.Fatalf("initial heartbeat %q, error %v", initial, err)
	}
	markReady()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		current, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if beat, err := strconv.ParseInt(strings.TrimSpace(string(current)), 10, 64); err == nil && beat >= started {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("worker did not publish a ready heartbeat after initialization")
}

func TestDeployHoldRequiresAnAbsentMarker(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "deploy-hold")
	if err := os.WriteFile(marker, []byte("test hold"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{marker, filepath.Join(marker, "unreadable")} {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		err := waitForDeployHold(ctx, path)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("worker accepted %s before release: %v", path, err)
		}
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := waitForDeployHold(t.Context(), marker); err != nil {
		t.Fatalf("worker stayed held after removal: %v", err)
	}
}

func TestRetiredArtifactCommandDoesNotStartWorker(t *testing.T) {
	heartbeat := filepath.Join(t.TempDir(), "heartbeat")
	t.Setenv("PANDBOX_TOOL_WORKER_HEARTBEAT_FILE", heartbeat)
	previous := os.Args
	t.Cleanup(func() { os.Args = previous })
	os.Args = []string{"pandbox-tool-worker", "local-artifact", "verify"}
	if code := mainExit(); code != 2 {
		t.Fatalf("retired command exited with %d, want 2", code)
	}
	if _, err := os.Stat(heartbeat); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired command started the Worker: %v", err)
	}
}

func TestBuildxBuilderReceivesConsumerResourceLabels(t *testing.T) {
	labels := map[string]string{
		"io.pandbox.resource.managed": "true",
		"io.pandbox.resource.owner":   "consumer-job",
		"io.pandbox.resource.fence":   "consumer-attempt",
	}
	t.Setenv("PANDBOX_MAC_PHYSICAL_CPUS", "8")
	builder := newBuildxBuilder("installation", labels)
	if builder.MacPhysicalCPUs != "8" || builder.OwnerScope != "installation" {
		t.Fatalf("builder identity = %#v", builder)
	}
	if builder.ImageLabels["io.pandbox.resource.owner"] != "consumer-job" || builder.ImageLabels["io.pandbox.resource.fence"] != "consumer-attempt" {
		t.Fatalf("builder resource labels = %#v", builder.ImageLabels)
	}
}
