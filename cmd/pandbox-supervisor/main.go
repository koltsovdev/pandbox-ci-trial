//go:build linux

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/koltsovdev/pandbox/internal/supervisor"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == supervisor.ShellOwnerVerb {
		code, err := supervisor.RunShellOwner(os.Args[2:])
		shellExit(code, err)
	}
	if filepath.Base(os.Args[0]) == "bash" {
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer cancel()
		code, err := supervisor.RunShell(ctx, os.Args[1:])
		shellExit(code, err)
	}
	if supervisor.IsLauncher(os.Args[1:]) {
		if err := supervisor.Launch(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(126)
		}
		return
	}
	mode := flag.String("mode", "", "terminal or execution")
	resourceID := flag.String("resource-id", "", "immutable terminal/execution ID")
	runtimeIncarnation := flag.String("runtime-incarnation", "", "runtime incarnation that owns this resource")
	statePath := flag.String("state", "", "absolute runtime state path")
	specSocket := flag.String("spec-socket", "", "one-shot private process specification socket")
	deadlineArg := flag.String("deadline-at", "", "frozen UTC execution deadline")
	acceptedArg := flag.String("accepted-at", "", "original acceptance time")
	grace := flag.Duration("grace", 2*time.Second, "graceful process-tree termination window")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "payload command must be supplied through the process specification channel")
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	cancelSignals := make(chan os.Signal, 1)
	signal.Notify(cancelSignals, syscall.SIGUSR1)
	defer signal.Stop(cancelSignals)
	control := os.NewFile(3, "pandbox-runtime-control")
	if control != nil {
		if _, err := control.Stat(); err != nil {
			_ = control.Close()
			control = nil
		}
	}
	var deadline, accepted time.Time
	for value, target := range map[string]*time.Time{*deadlineArg: &deadline, *acceptedArg: &accepted} {
		if value == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			fmt.Fprintln(os.Stderr, "invalid execution budget timestamp")
			os.Exit(2)
		}
		*target = parsed
	}
	result, err := supervisor.Run(ctx, supervisor.Config{
		DeadlineAt: deadline, AcceptedAt: accepted,
		ResourceID:         *resourceID,
		RuntimeIncarnation: *runtimeIncarnation,
		Mode:               supervisor.Mode(*mode),
		StatePath:          *statePath,
		SpecSocket:         *specSocket,
		Grace:              *grace,
		Control:            control,
		Cancel:             cancelSignals,
		Stdin:              os.Stdin,
		Stdout:             os.Stdout,
		Stderr:             os.Stderr,
	})
	if control != nil {
		_ = control.Close()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(125)
	}
	if result.ExitCode < 0 {
		os.Exit(125)
	}
	os.Exit(result.ExitCode)
}

func shellExit(code int, err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 125
	}
	os.Exit(code)
}
