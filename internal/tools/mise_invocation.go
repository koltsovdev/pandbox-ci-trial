package tools

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// miseInvocation keeps the command metadata with its optional frozen config;
// every run owns one private workspace and releases it after reading results.
type miseInvocation struct {
	Stage, Backend string
	Arguments      []string
	Config         []byte
	// Diagnostics runs mise with its debug log on stderr and keeps it, for a
	// command that reports a needed fact only there.
	Diagnostics bool
}

func (i miseInvocation) launchFailure(err error, dependency string) error {
	return &MiseCommandError{Stage: i.Stage, Backend: i.Backend, Kind: miseFailureLaunch, Dependency: dependency, Err: err}
}

func (i miseInvocation) command(m LocalMiseCommand, w *miseWorkspace) *exec.Cmd {
	command := exec.Command(m.Binary, i.Arguments...)
	command.Dir = w.directory
	command.Env = w.environment(m.searchPath(), i.Config != nil)
	if i.Diagnostics {
		command.Env = append(command.Env, "MISE_LOG_LEVEL=debug")
	}
	return command
}

func (i miseInvocation) execute(ctx context.Context, m LocalMiseCommand, w *miseWorkspace) (stdout, stderr []byte, err error) {
	output := boundedMiseOutput{limit: 16 << 20}
	diagnostics := boundedMiseOutput{limit: 64 << 10}
	started := time.Now()
	if err := runOwnedCommandStreams(ctx, i.command(m, w), &output, &diagnostics); err != nil {
		stderr := diagnostics.snapshot()
		if i.Diagnostics {
			stderr = withoutMiseDebug(stderr)
		}
		return nil, nil, i.processFailure(ctx, started, err, stderr)
	}
	if output.overflow || diagnostics.overflow {
		return nil, nil, invalidMiseResponse(i.Stage, i.Backend, errors.New("mise output exceeded its limit"))
	}
	return output.snapshot(), diagnostics.snapshot(), nil
}

func (i miseInvocation) operation() string {
	for _, argument := range i.Arguments {
		if !strings.HasPrefix(argument, "-") {
			return argument
		}
	}
	return i.Stage
}

func (i miseInvocation) processFailure(ctx context.Context, started time.Time, err error, stderr []byte) error {
	diagnostic := commandDiscoveryError(ctx, i.operation(), started, err, stderr)
	if ctx.Err() != nil {
		return miseContextError(i.Stage, i.Backend, diagnostic)
	}
	failure := classifyMiseProcessError(i.Stage, i.Backend, err, stderr)
	failure.Err = diagnostic
	return failure
}

// miseLogRecord starts a record of mise's log, or a line of its own output.
var miseLogRecord = regexp.MustCompile(`^(?:DEBUG|TRACE|INFO|WARN|ERROR)\b|^mise\b`)

// withoutMiseDebug drops mise's debug and trace records, each with its
// continuation lines. A failed command is then classified by the error mise
// reported, not by the requests it logged on the way.
func withoutMiseDebug(stderr []byte) []byte {
	var kept []byte
	debug := false
	for line := range bytes.Lines(stderr) {
		if level := miseLogRecord.Find(line); level != nil {
			debug = string(level) == "DEBUG" || string(level) == "TRACE"
		}
		if !debug {
			kept = append(kept, line...)
		}
	}
	return kept
}
