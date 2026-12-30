//go:build e2e

package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	"github.com/koltsovdev/pandbox/internal/execution"
	"github.com/koltsovdev/pandbox/internal/observability"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// Like Collector.Run, resume at the last confirmed sequence. The outbox
// deadline has no dedicated error type, so match its exact wrapper as well
// as its cause. A timeout talking to the runtime must still fail the test.
func collectIncidentDiagnostics(ctx context.Context, collector *observability.Collector) error {
	for ctx.Err() == nil {
		err := collector.Collect(ctx)
		op, ok := err.(*diagnostics.OperationError)
		if !ok || op.Operation != "diagnostics_request" ||
			!errors.Is(op.Err, context.DeadlineExceeded) ||
			op.Err.Error() != "durable diagnostic acceptance: "+context.DeadlineExceeded.Error() {
			return err
		}
	}
	return ctx.Err()
}

func testReliableIncidentHTTP(t *testing.T, ctx context.Context, runtime *dockerRuntime.Runtime, sessions *session.Service, store *mongodb.Store, sandbox session.Record, installation string) {
	t.Helper()
	var acknowledged atomic.Bool
	var mu sync.Mutex
	events := map[string]map[string]any{}
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var event map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		id, _ := event["_event_id"].(string)
		mu.Lock()
		events[id] = event
		mu.Unlock()
		if !acknowledged.Load() {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(202)
	}))
	defer receiver.Close()
	cfg := observability.LoggingConfig{Transport: "http", Endpoint: receiver.URL + "/gelf", OutboxDir: filepath.Join(t.TempDir(), "outbox"), Component: "manager", Environment: "ci"}
	logger, exporter, err := observability.NewLogging(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	audit := observability.NewRecorder(logger, installation)
	service, err := execution.NewService(store, sessions, runtime, 2, logger)
	if err != nil {
		t.Fatal(err)
	}
	service.SetAuditRecorder(audit)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := service.Shutdown(cleanup); err != nil {
			t.Error(err)
		}
	}()
	var allocation map[string]any
	if err := appRuntime.CallAgent(ctx, runtime, sandbox.RuntimeIdentity(), map[string]any{"type": "output.storage.allocate", "request_id": "liveness-http-allocation", "runtime_incarnation": sandbox.RuntimeIncarnation, "owner_id": sandbox.OwnerID, "operation_id": "liveness-http-allocation", "sequence": 1, "allocated_bytes": 4 << 20}, &allocation); err != nil {
		t.Fatal(err)
	}
	// Controlled provider fixture: both nested commands complete; the outer
	// callback is deliberately absent. The separate pinned-provider suite proves
	// real emitted schema coverage. This proves containment, not historical RCA.
	payload := `const fs=require('node:fs'),path=require('node:path'),cp=require('node:child_process');const root=process.env.CODEX_ROLLOUT_TRACE_ROOT;fs.mkdirSync(path.join(root,'bundle'));let seq=0;const emit=(type,extra={})=>fs.appendFileSync(path.join(root,'bundle','trace.jsonl'),JSON.stringify({schema_version:1,seq:++seq,wall_time_unix_ms:Date.now(),thread_id:'liveness-thread-fixture',codex_turn_id:'liveness-turn-fixture',payload:{type,...extra}})+'\n');emit('code_cell_started',{runtime_cell_id:'liveness-cell-fixture',model_visible_call_id:'liveness-outer-fixture',source_js:'SOURCE_SECRET_CANARY'});for(let i=0;i<2;i++){emit('tool_call_started',{tool_call_id:'nested-'+i,requester:{type:'code_cell',runtime_cell_id:'liveness-cell-fixture'},summary:{command:'PROMPT_SECRET_CANARY'}});cp.execFileSync('/bin/true');emit('tool_call_ended',{tool_call_id:'nested-'+i,status:'completed',result_payload:{path:'AUTH_SECRET_CANARY'}});}fs.writeFileSync('/workspace/repo/liveness-workspace-retained','thread-preserved');setInterval(()=>{},1000);`
	accepted := time.Now().UTC().Truncate(time.Millisecond)
	deadline := accepted.Add(4 * time.Second)
	record, err := service.Create(ctx, execution.CreateRequest{OwnerID: sandbox.OwnerID, SessionID: sandbox.ID, IdempotencyKey: "liveness-http-fixture", Argv: []string{"/usr/local/bin/node", "-e", payload}, WorkingDir: "/workspace/repo", Environment: []string{"CODEX_ROLLOUT_TRACE_ROOT=pandbox-managed"}, AcceptedAt: &accepted, DeadlineAt: &deadline, PolicyRevision: "interactive-v1"})
	if err != nil {
		t.Fatal(err)
	}
	collector, err := observability.NewCollector(runtime, audit, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.SetSessions(store)
	if err = collectIncidentDiagnostics(ctx, collector); err != nil {
		t.Fatal(err)
	}
	// Lose the HTTP acceptance, restart the actual sender, and replay runtime pages.
	exporter.Close()
	acknowledged.Store(true)
	logger, restarted, err := observability.NewLogging(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	audit = observability.NewRecorder(logger, installation)
	collector, err = observability.NewCollector(runtime, audit, logger)
	if err != nil {
		t.Fatal(err)
	}
	collector.SetSessions(store)
	until := time.Now().Add(15 * time.Second)
	var final execution.Record
	for time.Now().Before(until) {
		if err = collectIncidentDiagnostics(ctx, collector); err != nil {
			t.Fatal(err)
		}
		current, err := service.Get(ctx, sandbox.OwnerID, record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == execution.StateFailed && current.Reason == "deadline_exceeded" && current.ResourceState == "drained" {
			final = current
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if final.ID != record.ID || final.DeadlineAt == nil || !final.DeadlineAt.Equal(deadline) || final.ExitCode == nil || *final.ExitCode == 0 {
		t.Fatal("fixture did not reach its original deadline with a confirmed failed root and drained group", final)
	}
	continuity, err := appRuntime.RunManaged(ctx, runtime, sandbox.RuntimeIdentity(), appRuntime.RunRequest{
		Argv: []string{"/bin/cat", "/workspace/repo/liveness-workspace-retained"}, WorkingDir: "/workspace/repo", Timeout: 10 * time.Second,
	})
	if err != nil || continuity.ExitCode != 0 || string(continuity.Stdout) != "thread-preserved" {
		t.Fatal("deadline cleanup lost the owned workspace/thread marker", continuity.ExitCode, err)
	}
	required := []string{"execution_accepted", "execution_started", "provider_code_cell_started", "provider_tool_call_started", "provider_tool_call_ended", "diagnostic_incident", "diagnostic_snapshot_part", "execution_root_completed", "execution_output_committed", "execution_resource_drained", "execution_ended"}
	until = time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if err = collectIncidentDiagnostics(ctx, collector); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		found := map[string]bool{}
		partCounts := map[string]int{}
		expectedParts := map[string]int{}
		for _, event := range events {
			if event["_execution_id"] == record.ID {
				name, _ := event["_event"].(string)
				found[name] = true
				if name == "diagnostic_snapshot_part" {
					id, _ := event["_snapshot_id"].(string)
					partCounts[id]++
					count, _ := event["_part_count"].(float64)
					expectedParts[id] = int(count)
				}
			}
		}
		complete := true
		for _, name := range required {
			complete = complete && found[name]
		}
		for id, count := range expectedParts {
			complete = complete && partCounts[id] == count
		}
		mu.Unlock()
		if complete {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	found := map[string]bool{}
	parts := 0
	serializedBytes := 0
	snapshots := map[string]map[int]map[string]any{}
	h := sha256.New()
	var first, last float64
	ids := make([]string, 0, len(events))
	for id := range events {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		event := events[id]
		wire, _ := json.Marshal(event)
		for _, secret := range []string{"SOURCE_SECRET_CANARY", "PROMPT_SECRET_CANARY", "AUTH_SECRET_CANARY"} {
			if strings.Contains(string(wire), secret) {
				t.Fatal("secret reached actual GELF receiver")
			}
		}
		if event["_execution_id"] != record.ID {
			continue
		}
		name, _ := event["_event"].(string)
		found[name] = true
		h.Write(wire)
		serializedBytes += len(wire)
		if seq, ok := event["_sequence"].(float64); ok {
			if first == 0 || seq < first {
				first = seq
			}
			if seq > last {
				last = seq
			}
		}
		if name == "provider_code_cell_initial_response" || name == "provider_code_cell_ended" {
			t.Fatal("fixture fabricated the withheld boundary")
		}
		if name == "diagnostic_snapshot_part" {
			parts++
			snapshotID, _ := event["_snapshot_id"].(string)
			index, ok := event["_part_index"].(float64)
			if !ok {
				t.Fatal("snapshot part lacks index")
			}
			if snapshots[snapshotID] == nil {
				snapshots[snapshotID] = map[int]map[string]any{}
			}
			snapshots[snapshotID][int(index)] = event
		}
	}
	for _, name := range required {
		if !found[name] {
			t.Fatal("receiver reconstruction missing lifecycle boundary", name)
		}
	}
	if parts == 0 {
		t.Fatal("incident resource metadata never reached receiver")
	}
	for id, snapshot := range snapshots {
		part := snapshot[0]
		if part == nil {
			t.Fatal("snapshot missing first part", id)
		}
		count := int(part["_part_count"].(float64))
		if len(snapshot) != count {
			t.Fatalf("incomplete receiver snapshot %s: %d/%d", id, len(snapshot), count)
		}
		var raw []byte
		for index := 0; index < count; index++ {
			data, err := base64.StdEncoding.DecodeString(snapshot[index]["_snapshot_data"].(string))
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, data...)
		}
		digest := sha256.Sum256(raw)
		if hex.EncodeToString(digest[:]) != part["_checksum"] || !json.Valid(raw) {
			t.Fatal("receiver snapshot checksum/JSON failed", id)
		}
		t.Logf("PANDBOX_LIVENESS_SNAPSHOT_RECEIPT snapshot_id=%s diagnostic_id=%v parts=%d bytes=%d sha256=%x", id, part["_diagnostic_id"], count, len(raw), digest)
	}
	t.Logf("PANDBOX_LIVENESS_GELF_HTTP_RECEIPT execution_id=%s sandbox_id=%s runtime_incarnation=%s outer_call_id=liveness-outer-fixture cell_id=liveness-cell-fixture first_sequence=%.0f last_sequence=%.0f snapshot_parts=%d received_bytes=%d accepted_at=%s deadline_at=%s receipt_at=%s received_sha256=%s missing_boundary=outer_result historical_rca=unproven", record.ID, sandbox.ID, sandbox.RuntimeIncarnation, first, last, parts, serializedBytes, accepted.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano), hex.EncodeToString(h.Sum(nil)))
}
