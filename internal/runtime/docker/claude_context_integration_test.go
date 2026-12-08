//go:build dockerintegration

package docker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"strings"
	"testing"
	"time"
)

// Exercise the actual root runtime and UID 1000 payload. The socket directory
// must remain outside directories that the workload can replace or restrict.
func verifyClaudeContextChannel(t *testing.T, ctx context.Context, bridge appRuntime.AgentBridge) {
	t.Helper()
	script := `
import assert from 'node:assert/strict';
import {lstat,rename} from 'node:fs/promises';
import {dirname} from 'node:path';
import {sendClaudeContextEvent} from '/opt/pandbox/runtime/claude-context-channel.mjs';
assert.equal(process.getuid(),1000);
const socket=process.env.PANDBOX_CLAUDE_CONTEXT_SOCKET;
assert.match(socket,/^\/run\/pandbox-provider-traces\/context-[a-f0-9]{24}\/events.sock$/);
const directory=dirname(socket),parent=dirname(directory);
for(const path of [directory,parent]) {
 const info=await lstat(path);
 assert.equal(info.uid,0);assert.equal(info.isSymbolicLink(),false);
 assert.equal(info.mode&0o022,0);
}
await assert.rejects(rename(directory,directory+'.moved'),{code:'EACCES'});
await sendClaudeContextEvent({type:'context',context:{used:100000,window:1000000,threshold:400000,percentage_base:'threshold',limit:400000,percentage:25}});
await sendClaudeContextEvent({type:'compact',occurrence_id:'12345678-1234-1234-1234-123456789abc',trigger:'auto',threshold:400000,before_tokens:410000});
process.stdout.write('claude-context-ok');
`
	requestAgent(t, ctx, bridge, map[string]any{"type": "execution.start", "request_id": "context-start", "execution_id": "context-channel", "spec_fingerprint": strings.Repeat("c", 64), "argv": []string{"node", "--input-type=module", "-e", script}, "working_dir": "/workspace/repo"})
	var record map[string]any
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		reply := requestAgent(t, ctx, bridge, map[string]any{"type": "execution.inspect", "request_id": "context-inspect", "execution_id": "context-channel"})
		record, _ = reply["execution"].(map[string]any)
		if record["output_complete"] == true {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	replay := requestAgent(t, ctx, bridge, map[string]any{"type": "execution.subscribe", "request_id": "context-replay", "execution_id": "context-channel", "after_cursor": 0})
	output, _ := replay["output"].(map[string]any)
	chunks, _ := output["chunks"].([]any)
	var stdout, stderr strings.Builder
	var kinds []string
	for _, raw := range chunks {
		chunk, _ := raw.(map[string]any)
		encoded, _ := chunk["data"].(string)
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		switch chunk["stream"] {
		case "stdout":
			stdout.Write(data)
		case "stderr":
			stderr.Write(data)
		case "claude":
			var event struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(data, &event); err != nil {
				t.Fatal(err)
			}
			kinds = append(kinds, event.Type)
		}
	}
	usage, _ := record["claude_context"].(map[string]any)
	if record["status"] != "succeeded" || usage["percentage"] != float64(25) || stdout.String() != "claude-context-ok" || strings.Join(kinds, ",") != "context,compact" {
		t.Fatalf("context IPC failed: state=%+v kinds=%v stdout=%q stderr=%q", record, kinds, stdout.String(), stderr.String())
	}
}
