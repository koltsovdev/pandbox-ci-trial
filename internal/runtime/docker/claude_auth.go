package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"log/slog"
	"time"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	containertypes "github.com/moby/moby/api/types/container"
	mounttypes "github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

func claudeAuthVolume(installation, owner string) string {
	return "pandbox-" + installation + "-claude-" + projectsetup.CacheOwnerID(owner)[:24]
}

func (r *Runtime) ensureClaudeAuthVolume(ctx context.Context, owner string) error {
	if owner == "" {
		return errors.New("claude projection owner is required")
	}
	labels := map[string]string{managedLabel: "true", installationLabel: r.installationID, roleLabel: "claude-auth", "io.pandbox.auth-owner": projectsetup.CacheOwnerID(owner)}
	r.decorateResourceLabels(labels)
	return r.ensureOwnedVolume(ctx, claudeAuthVolume(r.installationID, owner), labels, func(actual map[string]string) error {
		for k, v := range labels {
			if actual[k] != v {
				return appRuntime.ErrSandboxIdentityMismatch
			}
		}
		if actual[sessionLabel] != "" {
			return appRuntime.ErrSandboxIdentityMismatch
		}
		return nil
	})
}

// A single atomic pointer publishes token and revision together. A disconnected
// generation contains no token but retains its revision, fencing delayed writes.
const claudePublishScript = `
const fs = require('node:fs');
// A parse error would print the input, and with it the token.
let input;
try { input = JSON.parse(fs.readFileSync(0, 'utf8')); } catch { process.exit(2); }
if (!input || !Number.isSafeInteger(input.revision) || input.revision < 1 || typeof input.token !== 'string' || input.token.length > 16384 || !input.settings || typeof input.settings !== 'object') process.exit(2);
const root='/projection';
fs.chmodSync(root+'/.lock',0o644);
function currentDirectory() {
  let target;
  try { target=fs.readlinkSync(root+'/current'); }
  catch(e) { if (e.code==='ENOENT') return null; throw e; }
  if (!/^generation-[a-zA-Z0-9]+$/.test(target) || !fs.lstatSync(root+'/'+target).isDirectory()) process.exit(3);
  return root+'/'+target;
}
function read(dir, name, limit) {
  try {
    const file=dir+'/'+name;
    const stat=fs.lstatSync(file);
    if (!stat.isFile() || stat.size>limit) process.exit(3);
    return fs.readFileSync(file,'utf8');
  } catch(e) { if (e.code==='ENOENT') return null; throw e; }
}
function verify() {
  const current=currentDirectory();
  if (!current || read(current,'revision',32)!==String(input.revision) ||
      read(current,'context.json',4096)!==JSON.stringify(input.settings) ||
      read(current,'token',16384)!==(input.token || null)) process.exit(3);
}
let old=0;
if (input.verify) {
  const current=currentDirectory();
  if (current) {
    const revision=read(current,'revision',32);
    if (revision===null || !/^[1-9][0-9]*$/.test(revision)) process.exit(3);
    old=Number(revision);
  }
} else {
  try { old=Number(fs.readFileSync(root+'/current/revision','utf8')); } catch(e) { if(e.code!=='ENOENT') throw e; }
}
if (!Number.isSafeInteger(old)) process.exit(2);
if (input.revision<=old) {
  if (input.verify) verify();
  process.exit(0);
}
const dir=fs.mkdtempSync(root+'/generation-');
fs.chmodSync(dir,0o755);
function write(name,value,mode) { const fd=fs.openSync(dir+'/'+name,'wx',mode); try { fs.writeFileSync(fd,value); fs.fsyncSync(fd); } finally { fs.closeSync(fd); } }
write('revision',String(input.revision),0o444);
write('context.json',JSON.stringify(input.settings),0o444);
if(input.token) { write('token',input.token,0o600); fs.chownSync(dir+'/token',1000,1000); }
const generationFD=fs.openSync(dir,'r');fs.fsyncSync(generationFD);fs.closeSync(generationFD);
const target=dir.slice(root.length+1), link=root+'/next-'+process.pid;
fs.symlinkSync(target,link); fs.renameSync(link,root+'/current');
const fd=fs.openSync(root,'r'); fs.fsyncSync(fd); fs.closeSync(fd);
if (input.verify) verify();
for(const name of fs.readdirSync(root)) { if(name.startsWith('generation-') && name!==target) fs.rmSync(root+'/'+name,{recursive:true,force:true}); }
`

func (r *Runtime) PublishClaudeAuth(ctx context.Context, image, owner string, revision int64, token []byte, settings appRuntime.ClaudeContextSettings) error {
	return r.publishClaudeAuth(ctx, image, owner, revision, token, settings, false)
}

// PublishRestoredClaudeAuth uses the usual owned, serialized publisher and
// requires a matching readback before the restored Manager can use the state.
func (r *Runtime) PublishRestoredClaudeAuth(ctx context.Context, image, owner string, revision int64, token []byte, settings appRuntime.ClaudeContextSettings) error {
	return r.publishClaudeAuth(ctx, image, owner, revision, token, settings, true)
}

func (r *Runtime) publishClaudeAuth(ctx context.Context, image, owner string, revision int64, token []byte, settings appRuntime.ClaudeContextSettings, verify bool) error {
	if err := r.checkMutation(ctx); err != nil {
		return err
	}
	if !settings.Valid() || image == "" || revision < 1 || revision > appRuntime.ClaudeMaxProjectionRevision || len(token) > 16384 {
		return errors.New("invalid Claude publication")
	}
	if err := r.ensureClaudeAuthVolume(ctx, owner); err != nil {
		return err
	}
	engine, ok := r.engine.(interface {
		ContainerAttach(context.Context, string, client.ContainerAttachOptions) (client.ContainerAttachResult, error)
	})
	if !ok {
		return errors.New("claude publication transport unavailable")
	}
	name := fmt.Sprintf("claude-auth-%d", time.Now().UnixNano())
	capabilities := []string{"CHOWN"}
	if verify {
		// Verification reads the token after ownership passes to the sandbox UID.
		capabilities = append(capabilities, "DAC_READ_SEARCH")
	}
	options := client.ContainerCreateOptions{Name: "pandbox-" + name, Config: &containertypes.Config{
		Image: image, User: "root", OpenStdin: true, StdinOnce: true, AttachStdin: true,
		Cmd:    []string{"flock", "-x", "/projection/.lock", trustedNode, "-e", claudePublishScript},
		Labels: map[string]string{managedLabel: "true", installationLabel: r.installationID, sessionLabel: name, roleLabel: toolInstallerRole},
	}, HostConfig: &containertypes.HostConfig{NetworkMode: "none", ReadonlyRootfs: true, CapDrop: []string{"ALL"}, CapAdd: capabilities, SecurityOpt: []string{"no-new-privileges:true"}, Mounts: []mounttypes.Mount{{Type: mounttypes.TypeVolume, Source: claudeAuthVolume(r.installationID, owner), Target: "/projection"}}}}
	r.decorateResourceLabels(options.Config.Labels)
	created, err := r.engine.ContainerCreate(ctx, options)
	if err != nil {
		return &claudePublicationError{stage: "create", cause: err}
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(r.mutationContext(), 30*time.Second)
		defer cancel()
		_ = r.removeOwnedContainer(cleanup, appRuntime.Sandbox{ContainerID: created.ID, SessionID: name, Role: toolInstallerRole}, "claude_auth_publication")
	}()
	attached, err := engine.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{Stream: true, Stdin: true})
	if err != nil {
		return &claudePublicationError{stage: "attach", cause: err}
	}
	defer attached.Close()
	if _, err = r.engine.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return &claudePublicationError{stage: "start", cause: err}
	}
	stop := context.AfterFunc(ctx, func() { attached.Close() })
	defer stop()
	if err = json.NewEncoder(attached.Conn).Encode(struct {
		Revision int64                            `json:"revision"`
		Token    string                           `json:"token"`
		Settings appRuntime.ClaudeContextSettings `json:"settings"`
		Verify   bool                             `json:"verify,omitempty"`
	}{revision, string(token), settings, verify}); err != nil {
		return &claudePublicationError{stage: "write", cause: err}
	}
	if err = attached.CloseWrite(); err != nil {
		return &claudePublicationError{stage: "close", cause: err}
	}
	wait := r.engine.ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: containertypes.WaitConditionNotRunning})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-wait.Error:
		if err != nil {
			return &claudePublicationError{stage: "wait", cause: err}
		}
		return errors.New("missing Claude publication result")
	case result := <-wait.Result:
		if result.StatusCode != 0 {
			return diagnostics.At("claude_publish", "publication_helper_failed", time.Now(), &claudePublicationError{stage: "helper"}, slog.Int64("exit_code", result.StatusCode))
		}
	}
	return nil
}

// Preserve typed causes for metadata-only diagnostics, never helper output/token.
type claudePublicationError struct {
	stage string
	cause error
}

func (e *claudePublicationError) Error() string               { return e.DiagnosticCode() }
func (e *claudePublicationError) Unwrap() error               { return e.cause }
func (e *claudePublicationError) DiagnosticCode() string      { return "publication_" + e.stage + "_failed" }
func (e *claudePublicationError) DiagnosticParameter() string { return "claude_auth_projection" }
