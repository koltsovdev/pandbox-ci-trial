package installation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// recoveredRuntime is one sandbox's runtime after a restart: a new
// incarnation over the allocation file the previous one left.
type recoveredRuntime struct {
	incarnation string
	allocation  OutputAllocation
	retained    int64
	commands    []map[string]any
	unreachable bool
	// refuse: the next allocation is refused with this code before it applies.
	refuse string
	// failure: the runtime reports its output storage failed (its journal
	// did not load), with its allocation kept.
	failure string
	// refuseInspect: the next inspection is refused with this code.
	refuseInspect string
}

func (r *recoveredRuntime) OpenAgent(_ context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.unreachable {
		return nil, io.EOF
	}
	if s.RuntimeIncarnation != "" && s.RuntimeIncarnation != r.incarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	return &recoveredBridge{r: r, s: s}, nil
}

type recoveredBridge struct {
	r     *recoveredRuntime
	s     appRuntime.Sandbox
	reply map[string]any
}

func (b *recoveredBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "installation", SessionID: b.s.SessionID, Role: b.s.Role, Incarnation: b.r.incarnation,
		Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: (&budgetBridge{}).Identity().ProcessProfile}
}
func (*recoveredBridge) Close() error { return nil }

// Send applies the runtime agent's allocation rule: a repeat of the same
// operation must match it whole; an older sequence is stale.
func (b *recoveredBridge) Send(_ context.Context, v any) error {
	m := v.(map[string]any)
	b.r.commands = append(b.r.commands, m)
	current := &b.r.allocation
	if code := b.r.refuseInspect; code != "" && m["type"] == "output.storage.inspect" {
		b.r.refuseInspect = ""
		b.reply = map[string]any{"request_id": m["request_id"], "code": code, "error": "refused"}
		return nil
	}
	if m["type"] == "output.storage.allocate" {
		op, sequence, bytes := m["operation_id"].(string), m["sequence"].(int64), m["allocated_bytes"].(int64)
		reclaim, _ := m["reclaim_execution_id"].(string)
		cursor, _ := m["reclaim_cursor"].(uint64)
		if code := b.r.refuse; code != "" {
			b.r.refuse = ""
			b.reply = map[string]any{"request_id": m["request_id"], "code": code, "error": "refused"}
			return nil
		}
		if sequence < current.Sequence || (sequence == current.Sequence && op != current.ID) {
			b.reply = map[string]any{"request_id": m["request_id"], "code": "stale_output_allocation", "error": "stale"}
			return nil
		}
		if op == current.ID && (bytes != current.Bytes || sequence != current.Sequence || reclaim != current.ReclaimExecution || cursor != current.ReclaimCursor) {
			b.reply = map[string]any{"request_id": m["request_id"], "code": "output_allocation_conflict", "error": "conflict"}
			return nil
		}
		*current = OutputAllocation{ID: op, Sequence: sequence, Bytes: bytes, ReclaimExecution: reclaim, ReclaimCursor: cursor}
	}
	b.reply = map[string]any{"request_id": m["request_id"], "storage": OutputUsage{OwnerID: "owner", OperationID: current.ID, Allocated: current.Bytes, Retained: b.r.retained, Failure: b.r.failure}}
	return nil
}
func (b *recoveredBridge) Receive(_ context.Context, target any) error {
	data, _ := json.Marshal(b.reply)
	return json.Unmarshal(data, target)
}

func recoveredSandbox(incarnation string) session.Record {
	return session.Record{ID: "sandbox", OwnerID: "owner", ContainerID: "workspace", RuntimeIncarnation: incarnation,
		Lifecycle: session.Lifecycle{Provision: session.ProvisionLifecycle{OperationID: "operation", Spec: session.FrozenProvisionSpec{Fingerprint: "fingerprint", BaseImage: "image"}}}}
}

func recoveryBudget(t *testing.T, grant OutputGrant, runtime *recoveredRuntime) (*OutputBudget, *budgetRepository) {
	t.Helper()
	repo := &budgetRepository{policies: map[string]OutputPolicy{"owner": {OwnerID: "owner", Revision: 1, LedgerRevision: 7, Requested: 2 * OutputAllocationUnit, Effective: 2 * OutputAllocationUnit, Status: "applied",
		Grants: map[string]OutputGrant{"sandbox": grant}}}}
	return &OutputBudget{authority: t.Context(), repository: repo, sessions: budgetSource{"sandbox": recoveredSandbox("new")}, runtime: runtime, initial: 2 * OutputAllocationUnit}, repo
}

func TestRecoverOutputGrantRebindsAConfirmedGrant(t *testing.T) {
	old := recoveredSandbox("old").RuntimeIdentity()
	runtime := &recoveredRuntime{incarnation: "new", allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}, retained: 25}
	oldObservation := &OutputObservation{Retained: 100, ObservedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	b, repo := recoveryBudget(t, OutputGrant{Sandbox: old, Bytes: OutputAllocationUnit, Observation: oldObservation}, runtime)
	if err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new")); err != nil {
		t.Fatal(err)
	}
	p := repo.policies["owner"]
	g := p.Grants["sandbox"]
	if g.Sandbox.RuntimeIncarnation != "new" || g.Bytes != OutputAllocationUnit || g.Pending != nil || len(p.Grants) != 1 || p.Requested != 2*OutputAllocationUnit || p.LedgerRevision != 8 {
		t.Fatalf("policy after recovery=%+v", p)
	}
	if g.Observation == nil || g.Observation.Retained != 25 || !g.Observation.ObservedAt.After(oldObservation.ObservedAt) || !p.UsageKnown || p.Retained != 25 {
		t.Fatalf("rebind did not record the new runtime's usage: %+v", p)
	}
	for _, command := range runtime.commands {
		if command["runtime_incarnation"] != "new" || command["type"] != "output.storage.inspect" {
			t.Fatalf("command to the old runtime or a mutation: %v", command)
		}
	}
}

func TestRecoverOutputGrantReplayKeepsLedgerUnchanged(t *testing.T) {
	record := recoveredSandbox("new")
	runtime := &recoveredRuntime{incarnation: "new", allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}, retained: 25}
	b, repo := recoveryBudget(t, OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit}, runtime)
	if err := b.RecoverOutputGrant(t.Context(), record); err != nil {
		t.Fatalf("rebind output grant: %v", err)
	}
	before := repo.policies["owner"]
	repo.failSave = true
	runtime.retained = 42
	if err := b.RecoverOutputGrant(t.Context(), record); err != nil {
		t.Fatalf("recovery replay tried to write the ledger: %v", err)
	}
	after := repo.policies["owner"]
	previous, current := before.Grants["sandbox"].Observation, after.Grants["sandbox"].Observation
	if after.LedgerRevision != before.LedgerRevision || previous == nil || current == nil || *current != *previous {
		t.Fatalf("recovery replay changed the persisted measurement: %+v", after)
	}
	if len(runtime.commands) != 2 || runtime.commands[1]["type"] != "output.storage.inspect" {
		t.Fatalf("expected replay to inspect the current runtime: %v", runtime.commands)
	}
}

// A pending allocation survives the recovery whole, applied or not.
func TestRecoverOutputGrantRepeatsAPendingAllocationWhole(t *testing.T) {
	pending := &OutputAllocation{ID: "op-2", Sequence: 8, Bytes: 2 * OutputAllocationUnit, ReclaimExecution: "oldest", ReclaimCursor: 41}
	for _, applied := range []bool{false, true} {
		t.Run(map[bool]string{false: "not-applied", true: "applied-answer-lost"}[applied], func(t *testing.T) {
			runtime := &recoveredRuntime{incarnation: "new", allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}, retained: 25}
			if applied {
				runtime.allocation = *pending
			}
			value := *pending
			b, repo := recoveryBudget(t, OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit, Pending: &value}, runtime)
			if err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new")); err != nil {
				t.Fatal(err)
			}
			g := repo.policies["owner"].Grants["sandbox"]
			if g.Sandbox.RuntimeIncarnation != "new" || g.Bytes != pending.Bytes || g.Pending != nil || runtime.allocation != *pending {
				t.Fatalf("grant=%+v runtime=%+v", g, runtime.allocation)
			}
			if g.Observation != nil || repo.policies["owner"].UsageKnown {
				t.Fatal("recovery recorded usage before the pending allocation was confirmed")
			}
			allocations := 0
			for _, command := range runtime.commands {
				if command["type"] == "output.storage.allocate" {
					allocations++
					if command["operation_id"] != "op-2" || command["sequence"] != int64(8) || command["reclaim_execution_id"] != "oldest" || command["reclaim_cursor"] != uint64(41) {
						t.Fatalf("pending allocation was not repeated whole: %v", command)
					}
				}
			}
			if allocations != 1 {
				t.Fatalf("allocations=%d", allocations)
			}
		})
	}
}

func TestRecoverOutputGrantStopsOnAContradiction(t *testing.T) {
	for _, test := range []struct {
		name    string
		grant   func() OutputGrant
		runtime OutputAllocation
	}{
		{"size-differs", func() OutputGrant {
			return OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit}
		}, OutputAllocation{ID: "op-9", Sequence: 9, Bytes: 3 * OutputAllocationUnit}},
		{"pending-operation-with-another-size", func() OutputGrant {
			return OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit, Pending: &OutputAllocation{ID: "op-2", Sequence: 8, Bytes: 2 * OutputAllocationUnit}}
		}, OutputAllocation{ID: "op-2", Sequence: 8, Bytes: 3 * OutputAllocationUnit}},
		{"another-container", func() OutputGrant {
			sandbox := recoveredSandbox("old").RuntimeIdentity()
			sandbox.ContainerID = "replacement"
			return OutputGrant{Sandbox: sandbox, Bytes: OutputAllocationUnit}
		}, OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}},
	} {
		t.Run(test.name, func(t *testing.T) {
			grant := test.grant()
			runtime := &recoveredRuntime{incarnation: "new", allocation: test.runtime}
			b, repo := recoveryBudget(t, grant, runtime)
			err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new"))
			var required *session.RecoveryRequiredError
			if !errors.As(err, &required) || required.Reason != session.RecoveryOutputUnconfirmed {
				t.Fatalf("err=%v", err)
			}
			g := repo.policies["owner"].Grants["sandbox"]
			if g.Sandbox.RuntimeIncarnation != "old" || g.Bytes != grant.Bytes || (grant.Pending != nil && (g.Pending == nil || *g.Pending != *grant.Pending)) {
				t.Fatalf("the grant changed on a contradiction: %+v", g)
			}
		})
	}
}

func TestRecoverOutputGrantRetriesAnUnreachableRuntime(t *testing.T) {
	runtime := &recoveredRuntime{incarnation: "new", unreachable: true, allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}}
	b, repo := recoveryBudget(t, OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit}, runtime)
	err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new"))
	var required *session.RecoveryRequiredError
	if err == nil || errors.As(err, &required) {
		t.Fatalf("an unreachable runtime became a verdict: %v", err)
	}
	if g := repo.policies["owner"].Grants["sandbox"]; g.Sandbox.RuntimeIncarnation != "old" {
		t.Fatalf("rebound without confirmation: %+v", g)
	}
	repo.failSave = true
	runtime.unreachable = false
	if err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new")); err == nil || errors.As(err, &required) {
		t.Fatalf("a store failure became a verdict: %v", err)
	}
}

// A pending allocation the runtime refuses before applying it because its
// retained output changed is no contradiction: the pending operation is
// dropped and the next step checks the confirmed grant, without new bytes.
func TestRecoverOutputGrantRetriesAPendingAllocationRefusedBeforeItApplied(t *testing.T) {
	for _, code := range []string{"output_retention_changed", "output_metadata_allocation_required"} {
		t.Run(code, func(t *testing.T) {
			runtime := &recoveredRuntime{incarnation: "new", refuse: code, allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}}
			pending := &OutputAllocation{ID: "op-2", Sequence: 8, Bytes: 2 * OutputAllocationUnit}
			b, repo := recoveryBudget(t, OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit, Pending: pending}, runtime)
			err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new"))
			var required *session.RecoveryRequiredError
			if err == nil || errors.As(err, &required) {
				t.Fatalf("a refusal before it applied became %v", err)
			}
			g := repo.policies["owner"].Grants["sandbox"]
			if g.Pending != nil || g.Bytes != OutputAllocationUnit || runtime.allocation.Bytes != OutputAllocationUnit {
				t.Fatalf("after the refusal: grant=%+v runtime=%+v", g, runtime.allocation)
			}
			before := len(runtime.commands)
			if err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new")); err != nil {
				t.Fatalf("next step: %v", err)
			}
			for _, command := range runtime.commands[before:] {
				if command["type"] == "output.storage.allocate" {
					t.Fatalf("the refused operation was repeated: %v", command)
				}
			}
			if g := repo.policies["owner"].Grants["sandbox"]; g.Sandbox.RuntimeIncarnation != "new" || g.Bytes != OutputAllocationUnit || g.Pending != nil {
				t.Fatalf("grant after the next step: %+v", g)
			}
		})
	}
}

// A runtime whose allocation matches the grant but that reports its output
// storage failed is not recovered: the step fails with that reason and is
// retried (no recovery verdict), the grant keeps its identity, size and
// pending allocation, and nothing is allocated or released. Once storage
// works, the same step recovers the grant.
func TestRecoverOutputGrantRefusesAFailedOutputStorage(t *testing.T) {
	pending := OutputAllocation{ID: "op-2", Sequence: 8, Bytes: 2 * OutputAllocationUnit}
	for _, c := range []struct {
		name    string
		pending *OutputAllocation
		applied bool
	}{{"confirmed", nil, false}, {"pending-not-applied", &pending, false}, {"pending-applied", &pending, true}} {
		t.Run(c.name, func(t *testing.T) {
			runtime := &recoveredRuntime{incarnation: "new", allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}, failure: "output_storage_failed"}
			if c.applied {
				runtime.allocation = pending
			}
			grant := OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit}
			if c.pending != nil {
				value := *c.pending
				grant.Pending = &value
			}
			b, repo := recoveryBudget(t, grant, runtime)
			before := repo.policies["owner"]
			err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new"))
			var required *session.RecoveryRequiredError
			if !errors.Is(err, session.ErrOutputStorageUnavailable) || errors.As(err, &required) || !strings.Contains(err.Error(), "output_storage_failed") {
				t.Fatalf("err=%v", err)
			}
			after := repo.policies["owner"]
			g := after.Grants["sandbox"]
			if g.Sandbox.RuntimeIncarnation != "old" || g.Bytes != grant.Bytes || (g.Pending == nil) != (grant.Pending == nil) || after.LedgerRevision != before.LedgerRevision || after.Requested != before.Requested {
				t.Fatalf("policy changed: %+v", after)
			}
			for _, command := range runtime.commands {
				if command["type"] != "output.storage.inspect" {
					t.Fatalf("mutation while storage failed: %v", command)
				}
			}
			runtime.failure = ""
			if err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new")); err != nil {
				t.Fatalf("after storage works: %v", err)
			}
			if g := repo.policies["owner"].Grants["sandbox"]; g.Sandbox.RuntimeIncarnation != "new" || g.Pending != nil {
				t.Fatalf("grant after storage works: %+v", g)
			}
		})
	}
}

// Only a refusal that proves a contradiction (another owner, a stale,
// conflicting or invalid allocation) stops the recovery; an authority or
// runtime refusal of the inspection or of the pending replay is retried,
// keeps the grant and its pending allocation, and the next step recovers.
func TestRecoverOutputGrantStopsOnlyOnARefusalThatProvesAContradiction(t *testing.T) {
	pending := OutputAllocation{ID: "op-2", Sequence: 8, Bytes: 2 * OutputAllocationUnit}
	for _, step := range []string{"inspect", "allocate"} {
		for _, c := range []struct {
			code     string
			required bool
		}{
			{"stale_manager", false}, {"runtime_error", false},
			{"output_storage_owner_mismatch", true}, {"output_allocation_conflict", true},
		} {
			t.Run(step+"/"+c.code, func(t *testing.T) {
				runtime := &recoveredRuntime{incarnation: "new", allocation: OutputAllocation{ID: "op-1", Sequence: 3, Bytes: OutputAllocationUnit}}
				value := pending
				grant := OutputGrant{Sandbox: recoveredSandbox("old").RuntimeIdentity(), Bytes: OutputAllocationUnit, Pending: &value}
				if step == "inspect" {
					runtime.refuseInspect = c.code
				} else {
					runtime.refuse = c.code
				}
				b, repo := recoveryBudget(t, grant, runtime)
				err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new"))
				var required *session.RecoveryRequiredError
				if err == nil || errors.As(err, &required) != c.required {
					t.Fatalf("err=%v required=%v", err, required)
				}
				if c.required {
					return
				}
				if g := repo.policies["owner"].Grants["sandbox"]; g.Pending == nil || g.Pending.ID != "op-2" || g.Bytes != OutputAllocationUnit {
					t.Fatalf("grant after a retried refusal: %+v", g)
				}
				if err := b.RecoverOutputGrant(t.Context(), recoveredSandbox("new")); err != nil {
					t.Fatalf("next step: %v", err)
				}
				if g := repo.policies["owner"].Grants["sandbox"]; g.Sandbox.RuntimeIncarnation != "new" || g.Pending != nil || g.Bytes != pending.Bytes {
					t.Fatalf("grant after recovery: %+v", g)
				}
			})
		}
	}
}
