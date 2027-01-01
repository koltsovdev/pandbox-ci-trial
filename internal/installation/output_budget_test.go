package installation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

func anyoneMayWrite(context.Context) error { return nil }

type budgetRepository struct {
	policies map[string]OutputPolicy
	failSave bool
}

func copyPolicy(p OutputPolicy) OutputPolicy {
	g := map[string]OutputGrant{}
	for id, v := range p.Grants {
		if v.Pending != nil {
			x := *v.Pending
			v.Pending = &x
		}
		if v.Observation != nil {
			v.Observation = new(*v.Observation)
		}
		g[id] = v
	}
	p.Grants = g
	return p
}
func (r *budgetRepository) LoadOutputPolicy(_ context.Context, owner string, initial int64) (OutputPolicy, error) {
	p, ok := r.policies[owner]
	if !ok {
		p = OutputPolicy{OwnerID: owner, Revision: 1, LedgerRevision: 1, Requested: initial, Effective: initial, Status: "applied", Grants: map[string]OutputGrant{}}
		r.policies[owner] = p
	}
	return copyPolicy(p), nil
}
func (r *budgetRepository) SaveOutputPolicy(_ context.Context, p OutputPolicy, revision int64) error {
	if r.failSave {
		return errors.New("store unavailable")
	}
	if r.policies[p.OwnerID].LedgerRevision != revision {
		return ErrOutputPolicyConflict
	}
	r.policies[p.OwnerID] = copyPolicy(p)
	return nil
}

type budgetSource map[string]session.Record

func (s budgetSource) Get(_ context.Context, owner, id string) (session.Record, error) {
	v, ok := s[id]
	if !ok || v.OwnerID != owner {
		return session.Record{}, session.ErrNotFound
	}
	return v, nil
}

type budgetRuntime struct {
	usages           map[string]OutputUsage
	sequences        map[string]int64
	owners           map[string]string
	commands         []string
	loseAck          bool
	rejectAllocation string
	unreachable      map[string]bool
	inspect          func(string, OutputUsage) (OutputUsage, error)
}

func (r *budgetRuntime) OpenAgent(_ context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.unreachable[s.SessionID] {
		return nil, io.EOF
	}
	return &budgetBridge{r: r, s: s}, nil
}

type budgetBridge struct {
	r       *budgetRuntime
	s       appRuntime.Sandbox
	request map[string]any
	lost    bool
}

func (b *budgetBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "installation", SessionID: b.s.SessionID, Role: b.s.Role, Incarnation: "runtime", Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: &appRuntime.ProcessProfile{Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin", Locale: "C.UTF-8"}}
}
func (b *budgetBridge) Close() error { return nil }
func (b *budgetBridge) Send(_ context.Context, v any) error {
	b.request = v.(map[string]any)
	if b.request["runtime_incarnation"] != b.Identity().Incarnation {
		return &appRuntime.AgentError{Code: "stale_runtime"}
	}
	id := b.s.SessionID
	if b.request["owner_id"] != b.r.owners[id] {
		return errors.New("owner mismatch")
	}
	if b.request["type"] == "output.storage.allocate" {
		if b.r.rejectAllocation != "" {
			code := b.r.rejectAllocation
			b.r.rejectAllocation = ""
			return &appRuntime.AgentError{Code: code}
		}
		op := b.request["operation_id"].(string)
		sequence := b.request["sequence"].(int64)
		u := b.r.usages[id]
		if sequence < b.r.sequences[id] {
			return errors.New("stale allocation")
		}
		if u.OperationID != op {
			b.r.commands = append(b.r.commands, id)
			u.Allocated = b.request["allocated_bytes"].(int64)
			u.Retained = min(u.Retained, u.Allocated)
			u.OperationID = op
			b.r.usages[id] = u
			b.r.sequences[id] = sequence
		}
		if b.r.loseAck {
			b.lost = true
			b.r.loseAck = false
		}
	}
	return nil
}
func (b *budgetBridge) Receive(_ context.Context, target any) error {
	if b.lost {
		return io.EOF
	}
	usage := b.r.usages[b.s.SessionID]
	if b.request["type"] == "output.storage.inspect" && b.r.inspect != nil {
		var err error
		usage, err = b.r.inspect(b.s.SessionID, usage)
		if err != nil {
			return err
		}
	}
	data, _ := json.Marshal(map[string]any{"request_id": b.request["request_id"], "storage": usage})
	return json.Unmarshal(data, target)
}
func budgetFixture(t *testing.T) (*OutputBudget, *budgetRepository, *budgetRuntime, budgetSource) {
	t.Helper()
	repo := &budgetRepository{policies: map[string]OutputPolicy{}}
	runtime := &budgetRuntime{usages: map[string]OutputUsage{}, sequences: map[string]int64{}, owners: map[string]string{}, unreachable: map[string]bool{}}
	source := budgetSource{}
	for _, id := range []string{"a", "b", "foreign"} {
		owner := "owner"
		if id == "foreign" {
			owner = "other"
		}
		source[id] = session.Record{ID: id, OwnerID: owner, RuntimeIncarnation: "runtime"}
		runtime.owners[id] = owner
		runtime.usages[id] = OutputUsage{OwnerID: owner}
	}
	return &OutputBudget{authority: t.Context(), repository: repo, sessions: source, runtime: runtime, initial: 2 * OutputAllocationUnit}, repo, runtime, source
}
func TestOutputBudgetSharedConcurrentWritersAndRestart(t *testing.T) {
	b, repo, runtime, _ := budgetFixture(t)
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := b.Ensure(t.Context(), "owner", id); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	p, _ := b.View(t.Context(), "owner")
	if charged(p) != p.Requested {
		t.Fatalf("aggregate grant=%d limit=%d", charged(p), p.Requested)
	}
	if !p.UsageKnown || p.Retained != 0 {
		t.Fatalf("expected the last observations to show empty grants: %+v", p)
	}
	for id, u := range runtime.usages {
		u.Retained = u.Allocated
		u.Oldest = 10
		if id == "a" {
			u.Oldest = 20
		}
		runtime.usages[id] = u
	}
	restarted := &OutputBudget{authority: t.Context(), repository: repo, sessions: b.sessions, runtime: runtime, initial: DefaultExecutionOutputStorageLimit}
	if err := restarted.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
	p, _ = restarted.View(t.Context(), "owner")
	if charged(p) > p.Requested || p.Requested != 2*OutputAllocationUnit {
		t.Fatal("restart enlarged aggregate quota")
	}
	if len(runtime.commands) < 4 || runtime.commands[len(runtime.commands)-2] != "b" {
		t.Fatalf("oldest retained output was not reclaimed first: %v", runtime.commands)
	}
	if err := b.Ensure(t.Context(), "owner", "foreign"); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("foreign allocation: %v", err)
	}
}
func TestOutputBudgetLostAcknowledgementRemainsCharged(t *testing.T) {
	b, repo, runtime, _ := budgetFixture(t)
	runtime.loseAck = true
	if err := b.Ensure(t.Context(), "owner", "a"); err == nil {
		t.Fatal("lost grant acknowledgement was accepted")
	}
	p, _ := b.View(t.Context(), "owner")
	if charged(p) != OutputAllocationUnit || p.Grants["a"].Pending == nil {
		t.Fatal("uncertain allocation was not charged")
	}
	b = &OutputBudget{authority: t.Context(), repository: repo, sessions: b.sessions, runtime: runtime, initial: b.initial}
	if err := b.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
	if len(runtime.commands) != 1 {
		t.Fatal("lost acknowledgement allocated twice")
	}
	runtime.unreachable["a"] = true
	p, _ = b.View(t.Context(), "owner")
	if _, err := b.Update(t.Context(), "owner", p.Revision, MinimumExecutionOutputStorageLimit, anyoneMayWrite); err != nil {
		t.Fatal(err)
	}
	if err := b.Reconcile(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	p, _ = b.View(t.Context(), "owner")
	if charged(p) != OutputAllocationUnit || p.Status != "blocked" || !p.UsageKnown || p.Retained != 0 {
		t.Fatal("unreachable allocation lost its charge or its last observation")
	}
}
func TestOutputBudgetSaveFailurePreventsCommandsAndCASProtectsPolicy(t *testing.T) {
	b, repo, runtime, _ := budgetFixture(t)
	repo.failSave = true
	if err := b.Ensure(t.Context(), "owner", "a"); err == nil || len(runtime.commands) != 0 {
		t.Fatal("runtime command preceded durable allocation")
	}
	repo.failSave = false
	p, _ := b.View(t.Context(), "owner")
	p, err := b.Update(t.Context(), "owner", p.Revision, 3*OutputAllocationUnit, anyoneMayWrite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Update(t.Context(), "owner", p.Revision-1, OutputAllocationUnit, anyoneMayWrite); !errors.Is(err, ErrOutputPolicyConflict) {
		t.Fatal("stale setting overwrote saved policy")
	}
	if err = b.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
}

// Whoever asked for the change may lose the right to it while the change waits
// for the ledger.
func TestOutputPolicyAsksRightBeforeTheWrite(t *testing.T) {
	b, repository, _, _ := budgetFixture(t)
	p, err := b.View(t.Context(), "owner")
	if err != nil {
		t.Fatal(err)
	}
	refused, asked := errors.New("revoked"), 0
	refuse := func(context.Context) error {
		if asked++; len(b.gate) != 1 {
			t.Error("asked before the change had the ledger")
		}
		return refused
	}
	if _, err := b.Update(t.Context(), "owner", p.Revision, OutputAllocationUnit, refuse); !errors.Is(err, refused) || asked != 1 {
		t.Fatalf("refused change = %v, asked %d times", err, asked)
	}
	if saved := repository.policies["owner"]; saved.Revision != p.Revision || saved.Requested != p.Requested {
		t.Fatalf("a refused change was saved: %+v", saved)
	}
}

func TestTwentySandboxesShareOneDefaultGiB(t *testing.T) {
	b, _, runtime, source := budgetFixture(t)
	b.initial = DefaultExecutionOutputStorageLimit
	for i := range 20 {
		id := fmt.Sprintf("sandbox-%02d", i)
		source[id] = session.Record{ID: id, OwnerID: "owner", RuntimeIncarnation: "runtime"}
		runtime.owners[id] = "owner"
		runtime.usages[id] = OutputUsage{OwnerID: "owner"}
		if err := b.Ensure(t.Context(), "owner", id); err != nil {
			t.Fatal(err)
		}
	}
	for range 20 {
		for id := range source {
			if !strings.HasPrefix(id, "sandbox-") {
				continue
			}
			usage := runtime.usages[id]
			usage.Retained = usage.Allocated
			usage.Oldest = 10
			runtime.usages[id] = usage
			if err := b.Ensure(t.Context(), "owner", id); err != nil {
				t.Fatal(err)
			}
			p, _ := b.View(t.Context(), "owner")
			if p.Requested != 1<<30 || charged(p) > 1<<30 {
				t.Fatalf("default quota multiplied across Sandboxes: %d", charged(p))
			}
		}
	}
}
func TestQuotaContractionCannotReassignUnreachableRetainedGrant(t *testing.T) {
	b, _, runtime, _ := budgetFixture(t)
	applied := 0
	b.OnApplied(func(string) { applied++ })
	for _, id := range []string{"a", "b"} {
		if err := b.Ensure(t.Context(), "owner", id); err != nil {
			t.Fatal(err)
		}
		runtime.unreachable[id] = true
	}
	p, _ := b.View(t.Context(), "owner")
	if !p.UsageKnown || p.Retained != 0 {
		t.Fatalf("expected observations of empty grants before contraction: %+v", p)
	}
	if _, err := b.Update(t.Context(), "owner", p.Revision, OutputAllocationUnit, anyoneMayWrite); err != nil {
		t.Fatal(err)
	}
	if err := b.Reconcile(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	p, _ = b.View(t.Context(), "owner")
	if p.Requested != OutputAllocationUnit || p.Effective != 2*OutputAllocationUnit || charged(p) != p.Effective || p.Status != "blocked" {
		t.Fatalf("unreachable contraction falsely applied: %+v", p)
	}
	runtime.unreachable["a"] = false
	runtime.unreachable["b"] = false
	if err := b.Reconcile(t.Context(), "owner"); err != nil {
		t.Fatal(err)
	}
	p, _ = b.View(t.Context(), "owner")
	if p.Effective != p.Requested || charged(p) > p.Requested || p.Status != "applied" {
		t.Fatalf("contraction did not recover: %+v", p)
	}
	if err := b.Reconcile(t.Context(), "owner"); err != nil || applied != 2 {
		t.Fatalf("blocked, applied and unchanged told %d times (%v)", applied, err)
	}
}

func TestOutputStorageChargesMatchCurrentRuntimeContract(t *testing.T) {
	data, err := os.ReadFile("../runtime/current-contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Storage struct {
			Segment int64 `json:"segment_charge"`
			Journal int64 `json:"journal_charge"`
		} `json:"storage"`
	}
	if err = json.Unmarshal(data, &contract); err != nil {
		t.Fatal(err)
	}
	if contract.Storage.Segment != OutputSegmentCharge || contract.Storage.Journal != outputJournalCharge {
		t.Fatal("manager and runtime allocation representation bounds differ")
	}
}

func TestCaptureFailureRejectsNewAdmissionWithoutReleasingItsGrant(t *testing.T) {
	b, _, runtime, _ := budgetFixture(t)
	if err := b.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
	usage := runtime.usages["a"]
	usage.Failure = "EIO"
	runtime.usages["a"] = usage
	if err := b.Ensure(t.Context(), "owner", "a"); err == nil {
		t.Fatal("known capture failure admitted new work")
	}
	policy, _ := b.View(t.Context(), "owner")
	if charged(policy) != OutputAllocationUnit || !policy.UsageKnown || policy.Retained != 0 || policy.Status != "blocked" {
		t.Fatalf("failed capture changed the grant, its last observation, or blocked status: %+v", policy)
	}
}

func TestChangedMetadataFloorDoesNotStrandAnUnattemptedAllocation(t *testing.T) {
	b, _, runtime, _ := budgetFixture(t)
	runtime.rejectAllocation = "output_metadata_allocation_required"
	if err := b.Ensure(t.Context(), "owner", "a"); err == nil {
		t.Fatal("rejected allocation admitted work")
	}
	p, _ := b.View(t.Context(), "owner")
	if p.Grants["a"].Pending != nil || charged(p) != 0 {
		t.Fatal("definitively rejected allocation remained uncertain")
	}
	if err := b.Ensure(t.Context(), "owner", "a"); err != nil {
		t.Fatal(err)
	}
	if len(runtime.commands) != 1 {
		t.Fatal("allocation replayed")
	}
}

type blockedPolicyRepository struct {
	OutputPolicyRepository
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockedPolicyRepository) LoadOutputPolicy(ctx context.Context, owner string, initial int64) (OutputPolicy, error) {
	r.once.Do(func() { close(r.entered); <-r.release })
	return r.OutputPolicyRepository.LoadOutputPolicy(ctx, owner, initial)
}
func TestOutputPolicyWaitRespectsCancellationWhileStoreIsBlocked(t *testing.T) {
	for _, operation := range []string{"view", "update", "ensure", "reconcile"} {
		t.Run(operation, func(t *testing.T) {
			budget, _, _, _ := budgetFixture(t)
			blocked := &blockedPolicyRepository{OutputPolicyRepository: budget.repository, entered: make(chan struct{}), release: make(chan struct{})}
			budget.repository = blocked
			first := make(chan struct{})
			go func() { defer close(first); _, _ = budget.View(t.Context(), "owner") }()
			<-blocked.entered
			defer func() { close(blocked.release); <-first }()
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() {
				var err error
				switch operation {
				case "view":
					_, err = budget.View(ctx, "owner")
				case "update":
					_, err = budget.Update(ctx, "owner", 1, OutputAllocationUnit, anyoneMayWrite)
				case "ensure":
					err = budget.Ensure(ctx, "owner", "a")
				case "reconcile":
					err = budget.Reconcile(ctx, "owner")
				}
				result <- err
			}()
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("waiting request = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("canceled quota request waited behind blocked storage")
			}
		})
	}
}
