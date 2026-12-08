package tools

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
)

// miseInvocation keeps the command metadata with its optional frozen config;
// every run owns one private workspace and releases it after reading results.
type miseInvocation struct {
	Stage, Backend string
	Arguments      []string
	Config         []byte
}

func (i miseInvocation) launchFailure(err error, dependency string) error {
	return &MiseCommandError{Stage: i.Stage, Backend: i.Backend, Kind: miseFailureLaunch, Dependency: dependency, Err: err}
}

func (i miseInvocation) command(m LocalMiseCommand, w *miseWorkspace) *exec.Cmd {
	command := exec.Command(m.Binary, i.Arguments...)
	command.Dir = w.directory
	command.Env = w.environment(m.searchPath(), i.Config != nil)
	return command
}

func (i miseInvocation) execute(ctx context.Context, m LocalMiseCommand, w *miseWorkspace) ([]byte, error) {
	output := boundedMiseOutput{limit: 16 << 20}
	stderr := boundedMiseOutput{limit: 64 << 10}
	started := time.Now()
	if err := runOwnedCommandStreams(ctx, i.command(m, w), &output, &stderr); err != nil {
		return nil, i.processFailure(ctx, started, err, stderr.snapshot())
	}
	if output.overflow || stderr.overflow {
		return nil, invalidMiseResponse(i.Stage, i.Backend, errors.New("mise output exceeded its limit"))
	}
	return output.snapshot(), nil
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
