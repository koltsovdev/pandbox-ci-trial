//go:build linux && dockerintegration

package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestSystemdPoolWorkerLive(t *testing.T) {
	installation := os.Getenv("PANDBOX_TEST_SLICE_INSTALLATION")
	if installation == "" {
		t.Skip("requires a dedicated systemd test host")
	}
	record := appRuntime.ResourcePoolRecord{Revision: 1, SystemdSlice: appRuntime.PoolSliceName(installation)}
	name, err := record.CgroupParent()
	if err != nil {
		t.Fatal(err)
	}
	builder := BuildxBuilder{OwnerScope: installation, PoolSlice: os.DirFS("/sys/fs/cgroup/" + name),
		PoolRecord: func(context.Context) (appRuntime.ResourcePoolRecord, error) { return record, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	args, err := builder.poolCgroupArgs(ctx)
	if os.Getenv("PANDBOX_TEST_SLICE_INVALID") == "1" {
		var refusal *ClassifiedError
		if !errors.As(err, &refusal) || refusal.Code != "resource_pool_unavailable" || args != nil {
			t.Fatalf("expected a pool refusal, got %v, %v", args, err)
		}
		return
	}
	if err != nil || strings.Join(args, " ") != "--cgroup-parent "+name {
		t.Fatalf("worker parent %v: %v", args, err)
	}
	job := ToolUnitJob{Attempt: &ToolUnitAttempt{ID: strings.Repeat("a", 64)}}
	job.Verification.Base.ImageID = os.Getenv("PANDBOX_TEST_SANDBOX_IMAGE")
	unit := "pandbox-lab-" + installation
	if err := builder.startUnitContainer(ctx, job, []string{"--cpus", "1"}, unit, "none"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := exec.CommandContext(ctx, "docker", "rm", "-f", unit).Run(); err != nil {
			t.Error(err)
		}
	})
	id, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.Id}}", unit).Output()
	if err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile("/sys/fs/cgroup/" + name + "/docker-" + strings.TrimSpace(string(id)) + ".scope/cgroup.events")
	if err != nil || !strings.Contains(string(events), "populated 1") {
		t.Fatalf("preparation outside live scope: %q %v", events, err)
	}
}
