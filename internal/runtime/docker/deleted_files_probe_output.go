package docker

import (
	"bytes"
	"context"
	"errors"
	"io"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

func (p *retainedProbe) capacity(ctx context.Context) (bool, error) {
	if err := p.runtime.checkMutation(ctx); err != nil {
		return false, err
	}
	execution, err := p.runtime.engine.ExecCreate(ctx, p.containerID, client.ExecCreateOptions{
		User: "1000:1000", AttachStdout: true, AttachStderr: true,
		Cmd: []string{"/usr/bin/timeout", "--signal=KILL", retainedDiskProbeTimeout.String(), "/bin/df", "-Pk", "/retained"}})
	if err != nil {
		return false, err
	}
	stdout, err := p.readCapacity(ctx, execution.ID)
	if err != nil {
		return false, err
	}
	observed, err := p.runtime.engine.ExecInspect(ctx, execution.ID, client.ExecInspectOptions{})
	if err != nil {
		return false, err
	}
	if observed.Running || observed.ExitCode != 0 {
		return false, errors.New("retained volume capacity probe failed")
	}
	return diskPressure(stdout)
}

func (p *retainedProbe) readCapacity(ctx context.Context, executionID string) (string, error) {
	attached, err := p.runtime.engine.ExecAttach(ctx, executionID, client.ExecAttachOptions{})
	if err != nil {
		return "", err
	}
	defer attached.Close()
	stop := context.AfterFunc(ctx, func() { attached.Close() })
	defer stop()
	var stdout bytes.Buffer
	_, err = stdcopy.StdCopy(&stdout, io.Discard, io.LimitReader(attached.Reader, maxDiskProbeOutput))
	return stdout.String(), err
}
