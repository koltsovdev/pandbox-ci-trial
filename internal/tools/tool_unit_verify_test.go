package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

func TestClaudeProbeHomeCleanupReachesTheWorkerLog(t *testing.T) {
	artifact := Artifact{BuildKey: strings.Repeat("a", 64), Generation: 3, Claimant: "worker-1", Image: "sha256:" + strings.Repeat("b", 64), Platform: "linux/amd64", Version: "2.1.337"}
	for _, tc := range []struct {
		name                 string
		check                string
		level, cleanup, code string
		outcome              string
		stopped              float64
	}{
		{"failed", `"probe_home_cleanup":"failed","probe_home_cleanup_code":"ENOTEMPTY","probe_home_stopped_processes":2`, "WARN", "failed", "ENOTEMPTY", "failed", 2},
		{"removed", `"probe_home_cleanup":"removed","probe_home_stopped_processes":1`, "INFO", "removed", "", "completed", 1},
		{"unreported", `"probe_home_cleanup":""`, "INFO", "unreported", "", "unknown", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			output := `[{"id":"process-profile","component":"Process profile","status":"verified"},` +
				`{"id":"installed:claude","component":"claude","version":"2.1.337","command":"claude","backend":"npm","status":"verified",` + tc.check + `}]`
			logClaudeProbeHomeCleanup(t.Context(), artifact, []byte(output))
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(lines) != 1 {
				t.Fatalf("want one cleanup record, got %q", logs.String())
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
				t.Fatal(err)
			}
			if record["level"] != tc.level || record["event"] != "claude_probe_home_cleanup" || record["outcome"] != tc.outcome ||
				record["probe_home_cleanup"] != tc.cleanup || record["probe_home_stopped_processes"] != tc.stopped ||
				record["artifact_key"] != artifact.BuildKey || record["claude_version"] != "2.1.337" {
				t.Fatalf("unexpected record %v", record)
			}
			if code, present := record["reason_code"]; (tc.code == "" && present) || (tc.code != "" && code != tc.code) {
				t.Fatalf("unexpected reason_code in %v", record)
			}
		})
	}
}

func TestClaudeProbeHomeCleanupIgnoresOtherChecks(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	// A failed Claude check reports its own cause; there is no accepted verdict to annotate.
	logClaudeProbeHomeCleanup(t.Context(), Artifact{}, []byte(`[{"id":"installed:claude","status":"failed","probe_home_cleanup":"failed"},{"id":"installed:codex","status":"verified"}]`))
	logClaudeProbeHomeCleanup(t.Context(), Artifact{}, []byte(`not json`))
	if logs.Len() != 0 {
		t.Fatalf("unexpected records %q", logs.String())
	}
}

func TestToolUnitRunsOnlyBelowAConfirmedPoolParent(t *testing.T) {
	directory := t.TempDir()
	parent := strings.Repeat("c", 64)
	// 10 CPUs and 20 GiB: the Manager's budget is 7.5 CPUs and 16 GiB.
	script := `#!/bin/sh
dir="$(dirname "$0")"
case "$1" in
info) cat "$dir/info" ;;
container) cat "$dir/parent" ;;
exec) cat "$dir/limits" ;;
run) echo "$@" > "$dir/run"; printf '%064d\n' 1 ;;
*) exit 2 ;;
esac
`
	write := func(name, value string) {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(value), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("docker", script)
	record := appRuntime.ResourcePoolRecord{Revision: 1, ContainerID: parent}
	builder := BuildxBuilder{DockerBinary: filepath.Join(directory, "docker"), OwnerScope: "installation", PoolRecord: func(context.Context) (appRuntime.ResourcePoolRecord, error) { return record, nil }}
	job := ToolUnitJob{Attempt: &ToolUnitAttempt{ID: strings.Repeat("a", 64)}}
	job.Verification.Base.ImageID = "sha256:" + strings.Repeat("b", 64)
	const cgroupfs = `{"ID":"engine","OSType":"linux","Architecture":"aarch64","CgroupDriver":"cgroupfs","CgroupVersion":"2","NCPU":10,"MemTotal":21474836480}`
	const budget = "cpu memory pids\n750000 100000\n17179869184\n0\n"
	run := func(info, state, limits string) (string, error) {
		_ = os.Remove(filepath.Join(directory, "run"))
		write("info", info)
		write("parent", state+"\n")
		write("limits", limits)
		err := builder.startUnitContainer(t.Context(), job, []string{"--cpus", "1"}, "unit", "none")
		args, _ := os.ReadFile(filepath.Join(directory, "run"))
		return string(args), err
	}
	if args, err := run(cgroupfs, "true pool-parent installation", budget); err != nil || !strings.Contains(args, "--cgroup-parent /docker/"+parent) {
		t.Fatalf("args = %q, err = %v", args, err)
	}
	builder.MacPhysicalCPUs = "8"
	desktop := strings.Replace(cgroupfs, `"OSType"`, `"OperatingSystem":"Docker Desktop","OSType"`, 1)
	const desktopBudget = "cpu memory pids\n600000 100000\n17179869184\n0\n"
	if args, err := run(desktop, "true pool-parent installation", desktopBudget+"0-5\n"); err != nil || !strings.Contains(args, "--cgroup-parent /docker/"+parent) {
		t.Fatalf("desktop args = %q, err = %v", args, err)
	}
	for _, limits := range []string{budget, desktopBudget, desktopBudget + "0-9\n"} {
		if args, err := run(desktop, "true pool-parent installation", limits); err == nil || args != "" {
			t.Fatalf("prepared with unexpected desktop limits %q: %q, %v", limits, args, err)
		}
	}
	for name, test := range map[string][2]string{
		"stopped":           {"false pool-parent installation", budget},
		"foreign":           {"true pool-parent another", budget},
		"not-a-parent":      {"true workspace installation", budget},
		"other-limits":      {"true pool-parent installation", "cpu memory pids\n1000000 100000\n17179869184\n0\n"},
		"no-memory-limit":   {"true pool-parent installation", "cpu memory pids\n750000 100000\nmax\n0\n"},
		"controllers-later": {"true pool-parent installation", "cpu pids\n750000 100000\n17179869184\n0\n"},
	} {
		var classified *ClassifiedError
		if args, err := run(cgroupfs, test[0], test[1]); args != "" || !errors.As(err, &classified) || classified.Code != "resource_pool_unavailable" {
			t.Fatalf("%s: args = %q, err = %v", name, args, err)
		}
	}
	// Before the Manager records a parent on an Engine that supports the
	// pool, preparation waits; on one that does not, it runs as before.
	record = appRuntime.ResourcePoolRecord{}
	if args, err := run(cgroupfs, "unused", ""); args != "" || err == nil {
		t.Fatalf("without a recorded parent: args = %q, err = %v", args, err)
	}
	for name, info := range map[string]string{"systemd": strings.Replace(cgroupfs, `"cgroupfs"`, `"systemd"`, 1),
		"small Engine": strings.Replace(cgroupfs, `21474836480`, `1073741824`, 1)} {
		if args, err := run(info, "unused", ""); err != nil || args == "" || strings.Contains(args, "--cgroup-parent") {
			t.Fatalf("%s: args = %q, err = %v", name, args, err)
		}
	}
	// An unknown capacity is no proof that the Engine cannot hold the pool.
	if args, err := run(strings.Replace(cgroupfs, `"NCPU":10`, `"NCPU":0`, 1), "unused", ""); args != "" || err == nil {
		t.Fatalf("unknown capacity: args = %q, err = %v", args, err)
	}
	record.ContainerID = "../" + parent[3:]
	if args, err := run(cgroupfs, "true pool-parent installation", budget); args != "" || err == nil {
		t.Fatalf("invalid parent ID: args = %q, err = %v", args, err)
	}

	driver := strings.Replace(cgroupfs, `"cgroupfs"`, `"systemd"`, 1)
	builder.OwnerScope = strings.Repeat("e", 32)
	builder.PoolSlice = os.DirFS(directory)
	write("cgroup.controllers", "cpu memory pids")
	write("cpu.max", "750000 100000")
	write("memory.max", "17179869184")
	write("memory.swap.max", "0")
	record = appRuntime.ResourcePoolRecord{}
	if args, err := run(driver, "", ""); args != "" || err == nil {
		t.Fatal("preparation started before the Manager verified the slice")
	}
	record = appRuntime.ResourcePoolRecord{Revision: 1, SystemdSlice: appRuntime.PoolSliceName(builder.OwnerScope)}
	if args, err := run(driver, "", ""); args != "" || err == nil {
		t.Fatal("preparation started without cgroup.kill")
	}
	write("cgroup.kill", "")
	if args, err := run(driver, "", ""); err != nil || !strings.Contains(args, "--cgroup-parent "+record.SystemdSlice) {
		t.Fatalf("slice args = %q, err = %v", args, err)
	}
	write("cpu.max", "max 100000")
	if args, err := run(driver, "", ""); args != "" || err == nil {
		t.Fatal("preparation started after the slice lost its quota")
	}
}
