//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

type reviewerShutdownGroup struct {
	blocked string
	kills   int
	checks  int
}

func (g *reviewerShutdownGroup) KillStrict() error {
	g.kills++
	if err := os.Remove(g.blocked); err != nil {
		return err
	}
	return os.Mkdir(g.blocked, 0700)
}

func (g *reviewerShutdownGroup) Populated() (bool, error) {
	// Kernel kill is asynchronous: drain is not yet visible in this sample.
	g.checks++
	return g.checks == 1, nil
}

func TestReviewerInitializerShutdownDuringReceiptRecovery(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ended := time.Now().UTC()
	state := State{ResourceID: "turn", RuntimeIncarnation: "runtime", Mode: ModeInitializer,
		Status: "running", RootExited: true, ExitCode: intPointer(0), RootEndedAt: &ended, Reason: "payload_exited"}
	g := &reviewerShutdownGroup{blocked: blocked}
	err := persistRootResult(ctx, Config{Mode: ModeInitializer, StatePath: filepath.Join(blocked, "state.json")}, g, &state)
	if err != nil {
		t.Fatal(err)
	}
	if g.kills != 1 {
		t.Fatalf("expected resource stop, got %d", g.kills)
	}
	if populated, _ := g.Populated(); populated {
		t.Fatal("resource drain did not finish before the initializer's next group observation")
	}
	if state.OperationReason != "runtime_stopped" {
		t.Fatalf("forced initializer shutdown can be projected as success after storage recovers: operation_reason=%q root_reason=%q exit_code=%d status=%q", state.OperationReason, state.Reason, *state.ExitCode, state.Status)
	}
}

func TestInitializerShutdownRecoveredReceiptProjectsLost(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ended := time.Now().UTC()
	state := State{ResourceID: "turn", RuntimeIncarnation: "runtime", Mode: ModeInitializer, Status: "running", RootExited: true, ExitCode: intPointer(0), RootEndedAt: &ended, Reason: "payload_exited"}
	path := filepath.Join(blocked, "state.json")
	group := &reviewerShutdownGroup{blocked: blocked}
	if err := persistRootResult(ctx, Config{Mode: ModeInitializer, StatePath: path}, group, &state); err != nil {
		t.Fatal(err)
	}
	stopping, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if populated, err := group.Populated(); err != nil || populated {
		t.Fatalf("drain=%t %v", populated, err)
	}
	state.Status, state.EndedAt = "ended", &ended
	if err := writeState(path, state); err != nil {
		t.Fatal(err)
	}
	module, err := filepath.Abs("../../runtime-agent/src/execution-lifecycle.mjs")
	if err != nil {
		t.Fatal(err)
	}
	script := `import {readFileSync} from 'node:fs'; import {pathToFileURL} from 'node:url';
 const {createExecutionLifecycle}=await import(pathToFileURL(process.argv[1]));
 const initial=JSON.parse(process.argv[2]), ended=JSON.parse(readFileSync(process.argv[3],'utf8'));
 const execution={id:initial.resource_id,runtime_incarnation:initial.runtime_incarnation,process_mode:'initializer',status:'running',output_complete:false};
 const owner=createExecutionLifecycle({execution,persist:async()=>{},publish:()=>{},seal:async()=>{},audit:async()=>{},scheduleBarrier:()=>{}});
 await owner.applyState(initial); await owner.applyState(ended); console.log(JSON.stringify(execution));`
	raw, err := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", script, module, string(stopping), path).CombinedOutput()
	if err != nil {
		t.Fatalf("production runtime projection: %s %v", raw, err)
	}
	var result struct {
		Status         string `json:"status"`
		Reason         string `json:"reason"`
		ExitCode       int    `json:"exit_code"`
		ResourceState  string `json:"resource_state"`
		OutputComplete bool   `json:"output_complete"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != "lost" || result.Reason != "runtime_lost" || result.ExitCode != 0 || result.ResourceState != "drained" || result.OutputComplete {
		t.Fatalf("initializer stop was confused with root success/output: %s", raw)
	}
}
