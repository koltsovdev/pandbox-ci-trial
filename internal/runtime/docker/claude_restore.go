package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/moby/moby/api/pkg/stdcopy"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

const claudeRevisionScript = `
const fs=require('node:fs');
const root='/projection';
let generation;
try { generation=fs.readlinkSync(root+'/current'); }
catch(e) { if (e.code==='ENOENT') { process.stdout.write('0'); process.exit(0); } throw e; }
if(!/^generation-[a-zA-Z0-9]+$/.test(generation) || !fs.lstatSync(root+'/'+generation).isDirectory()) process.exit(3);
const path=root+'/'+generation+'/revision';
const stat=fs.lstatSync(path);
if(!stat.isFile() || stat.size>32) process.exit(3);
const revision=fs.readFileSync(path,'utf8');
if(!/^[1-9][0-9]*$/.test(revision) || !Number.isSafeInteger(Number(revision))) process.exit(3);
process.stdout.write(revision);
`

// ReadClaudeProjectionRevision observes only the current generation number.
// Offline maintenance holds the same installation authority as the publisher.
func (r *Runtime) ReadClaudeProjectionRevision(ctx context.Context, image, owner string) (int64, error) {
	if err := r.checkMutation(ctx); err != nil {
		return 0, err
	}
	if image == "" || owner == "" {
		return 0, errors.New("missing trusted Claude projection identity")
	}
	if err := r.ensureClaudeAuthVolume(ctx, owner); err != nil {
		return 0, err
	}
	session := fmt.Sprintf("claude-restore-probe-%d", time.Now().UnixNano())
	options := client.ContainerCreateOptions{Name: "pandbox-" + session, Config: &containertypes.Config{
		Image: image, User: "root", Cmd: []string{trustedNode, "-e", claudeRevisionScript},
		Labels: map[string]string{managedLabel: "true", installationLabel: r.installationID, sessionLabel: session, roleLabel: toolInstallerRole},
	}, HostConfig: &containertypes.HostConfig{NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"},
		SecurityOpt: []string{"no-new-privileges:true"}, Mounts: []mounttypes.Mount{{
			Type: mounttypes.TypeVolume, Source: claudeAuthVolume(r.installationID, owner), Target: "/projection", ReadOnly: true,
		}}}}
	r.decorateResourceLabels(options.Config.Labels)
	created, err := r.engine.ContainerCreate(ctx, options)
	if err != nil {
		return 0, errors.New("cannot create the Claude projection observation")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(r.mutationContext(), 10*time.Second)
		defer cancel()
		_ = r.removeOwnedContainer(cleanup, appRuntime.Sandbox{ContainerID: created.ID, SessionID: session, Role: toolInstallerRole}, "claude_restore_probe")
	}()
	if _, err := r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return 0, errors.New("cannot start the Claude projection observation")
	}
	wait := r.engine.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-wait.Error:
		return 0, errors.New("could not confirm the Claude projection observation")
	case result := <-wait.Result:
		if result.StatusCode != 0 {
			return 0, errors.New("invalid Claude projection revision")
		}
	}
	logs, err := r.engine.ContainerLogs(ctx, created.ID, client.ContainerLogsOptions{ShowStdout: true})
	if err != nil {
		return 0, errors.New("could not read the Claude projection revision")
	}
	defer logs.Close()
	var out bytes.Buffer
	if _, err := stdcopy.StdCopy(&out, io.Discard, io.LimitReader(logs, 256)); err != nil {
		return 0, errors.New("invalid Claude revision observation")
	}
	value, err := strconv.ParseInt(strings.TrimSpace(out.String()), 10, 64)
	if err != nil || value < 0 || value > appRuntime.ClaudeMaxProjectionRevision {
		return 0, errors.New("invalid Claude projection revision")
	}
	return value, nil
}
