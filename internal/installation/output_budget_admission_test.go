package installation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// journalRuntime keeps output as a sandbox does: one running execution with
// whole segments, each with the order it was written in.
type journalRuntime struct {
	sandboxes map[string]*journalSandbox
	evicted   []int64  // the orders of the removed segments
	grants    []string // the confirmed allocations
	// before runs ahead of each allocation.
	before func(id string, s *journalSandbox)
}

type journalSandbox struct {
	limit     int64
	running   bool
	segments  []int64
	operation string
	gone      error // of every connection
	loseAck   bool
}

func (s *journalSandbox) retained() int64 {
	return s.journal() + int64(len(s.segments))*OutputSegmentCharge
}

// journal is the charge of the running execution, which a grant must cover.
func (s *journalSandbox) journal() int64 {
	if !s.running {
		return 0
	}
	return outputJournalCharge
}

func (s *journalSandbox) usage() OutputUsage {
	u := OutputUsage{OwnerID: "owner", OperationID: s.operation, Allocated: s.limit, Retained: s.retained(), Minimum: s.journal()}
	if len(s.segments) > 0 {
		u.Oldest, u.OldestExecution, u.OldestCursor = s.segments[0], "run", uint64(s.segments[0])
	}
	return u
}

func (r *journalRuntime) OpenAgent(ctx context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	sandbox := r.sandboxes[s.SessionID]
	if err := errors.Join(ctx.Err(), sandbox.gone); err != nil {
		return nil, err
	}
	return &journalBridge{budgetBridge: budgetBridge{s: s}, r: r, sandbox: sandbox}, nil
}

type journalBridge struct {
	budgetBridge
	r       *journalRuntime
	sandbox *journalSandbox
	reply   map[string]any
}

func (b *journalBridge) Send(_ context.Context, v any) error {
	request, s := v.(map[string]any), b.sandbox
	b.reply = map[string]any{"request_id": request["request_id"]}
	if request["type"] == "output.storage.allocate" {
		if b.r.before != nil {
			b.r.before(b.s.SessionID, s)
		}
		limit, operation := request["allocated_bytes"].(int64), request["operation_id"].(string)
		if s.operation != operation {
			if request["reclaim_execution_id"] != "" {
				if len(s.segments) == 0 || uint64(s.segments[0]) != request["reclaim_cursor"] {
					b.reply["code"] = "output_retention_changed"
					return nil
				}
				b.r.evict(s)
			}
			for s.retained() > limit {
				b.r.evict(s)
			}
			s.limit, s.operation = limit, operation
			b.r.grants = append(b.r.grants, fmt.Sprintf("%s=%d", b.s.SessionID, limit))
		}
		if s.loseAck {
			s.loseAck = false
			return io.ErrUnexpectedEOF
		}
	}
	b.reply["storage"] = s.usage()
	return nil
}

func (r *journalRuntime) evict(s *journalSandbox) {
	r.evicted = append(r.evicted, s.segments[0])
	s.segments = s.segments[1:]
}

func (b *journalBridge) Receive(_ context.Context, target any) error {
	data, err := json.Marshal(b.reply)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

const smallestGrant = OutputSegmentCharge + outputJournalCharge

// fullBudget has a limit that leaves free bytes beside what the sandboxes
// hold, and a "new" sandbox that was granted granted bytes.
func fullBudget(t *testing.T, free, granted int64, neighbors map[string]*journalSandbox) (*OutputBudget, *journalRuntime, *budgetRepository) {
	t.Helper()
	runtime := &journalRuntime{sandboxes: map[string]*journalSandbox{"new": {limit: granted}}}
	source := budgetSource{"new": {ID: "new", OwnerID: "owner", RuntimeIncarnation: "runtime"}}
	policy := OutputPolicy{OwnerID: "owner", Revision: 1, LedgerRevision: 1, Status: "applied", Grants: map[string]OutputGrant{}}
	if granted > 0 {
		policy.Grants["new"] = OutputGrant{Sandbox: source["new"].RuntimeIdentity(), Bytes: granted}
	}
	for id, neighbor := range neighbors {
		if neighbor.limit == 0 {
			neighbor.limit = outputJournalCharge + int64(len(neighbor.segments))*OutputSegmentCharge
		}
		runtime.sandboxes[id] = neighbor
		source[id] = session.Record{ID: id, OwnerID: "owner", RuntimeIncarnation: "runtime"}
		policy.Grants[id] = OutputGrant{Sandbox: source[id].RuntimeIdentity(), Bytes: neighbor.limit}
	}
	policy.Requested = charged(policy) + free
	policy.Effective = policy.Requested
	repository := &budgetRepository{policies: map[string]OutputPolicy{"owner": policy}}
	return &OutputBudget{authority: t.Context(), repository: repository, sessions: source, runtime: runtime, initial: policy.Requested}, runtime, repository
}

// segments is a sandbox whose output fills its grant.
func segments(orders ...int64) *journalSandbox { return granted(0, orders...) }

func granted(limit int64, orders ...int64) *journalSandbox {
	return &journalSandbox{running: true, limit: limit, segments: orders}
}

// A full limit must not refuse the first execution of a new sandbox while its
// neighbors hold output: one Ensure gets the smallest grant that admits it.
func TestFullOutputLimitAdmitsANewSandboxAtOnce(t *testing.T) {
	for _, c := range []struct {
		name          string
		free, granted int64
		neighbors     map[string]*journalSandbox
		evicted       []int64
		want          int64
	}{
		{"nothing is free, one donor", 0, 0, map[string]*journalSandbox{"a": segments(1, 2, 3)}, []int64{1, 2}, 2 * OutputSegmentCharge},
		{"the two oldest segments are in two sandboxes", 0, 0, map[string]*journalSandbox{"a": segments(5, 6), "b": segments(1, 9), "c": segments(3, 4)}, []int64{1, 3}, 2 * OutputSegmentCharge},
		{"the next oldest segment is in the same sandbox", 0, 0, map[string]*journalSandbox{"a": segments(1, 2, 8), "b": segments(3, 4)}, []int64{1, 2}, 2 * OutputSegmentCharge},
		{"a segment is free, its journal is not", OutputSegmentCharge, 0, map[string]*journalSandbox{"a": segments(1, 2)}, []int64{1}, 2 * OutputSegmentCharge},
		{"one byte is missing", smallestGrant - 1, 0, map[string]*journalSandbox{"a": segments(1, 2)}, []int64{1}, smallestGrant - 1 + OutputSegmentCharge},
		{"enough is free", smallestGrant, 0, map[string]*journalSandbox{"a": segments(1, 2)}, nil, smallestGrant},
		{"an earlier grant lacks the journal, which is free", outputJournalCharge, OutputSegmentCharge, map[string]*journalSandbox{"a": segments(1, 2)}, nil, smallestGrant},
		{"an earlier grant lacks the journal, nothing is free", 0, OutputSegmentCharge, map[string]*journalSandbox{"a": segments(1, 2)}, []int64{1}, 2 * OutputSegmentCharge},
		{"a neighbor never used its grant", 0, 0, map[string]*journalSandbox{"a": granted(OutputAllocationUnit), "b": segments(1, 2)}, nil, 2 * OutputSegmentCharge},
		{"a neighbor used little of its grant", 0, 0, map[string]*journalSandbox{"a": granted(OutputAllocationUnit, 1)}, nil, 2 * OutputSegmentCharge},
		{"the unused space is not beside the oldest output", 0, 0, map[string]*journalSandbox{"a": segments(1, 2), "b": granted(OutputAllocationUnit, 3)}, nil, 2 * OutputSegmentCharge},
		{"two neighbors have a part of it unused", 0, 0, map[string]*journalSandbox{"a": granted(2*OutputSegmentCharge, 1), "b": granted(2*OutputSegmentCharge, 2), "c": segments(0, 3)}, nil, 2 * (OutputSegmentCharge - outputJournalCharge)},
		{"the unused space is not enough", 0, 0, map[string]*journalSandbox{"a": granted(smallestGrant+OutputSegmentCharge-1, 4), "b": segments(1, 2)}, []int64{1}, 2*OutputSegmentCharge - 1},
		{"little is unused, and it is all that is missing", 0, 0, map[string]*journalSandbox{"a": segments(1, 2), "b": granted(smallestGrant+outputJournalCharge, 3)}, []int64{1}, smallestGrant},
		{"little is unused beside the oldest output", 0, 0, map[string]*journalSandbox{"a": granted(smallestGrant+outputJournalCharge, 1), "b": segments(2, 3)}, []int64{1}, smallestGrant},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, runtime, repository := fullBudget(t, c.free, c.granted, c.neighbors)
			if err := b.Ensure(t.Context(), "owner", "new"); err != nil {
				t.Fatalf("refused with %d of %d bytes: %v; allocations %v", repository.policies["owner"].Grants["new"].Bytes, smallestGrant, err, runtime.grants)
			}
			policy := repository.policies["owner"]
			if got := policy.Grants["new"].Bytes; got != c.want || runtime.sandboxes["new"].limit != got {
				t.Errorf("granted %d, the sandbox has %d, want %d", got, runtime.sandboxes["new"].limit, c.want)
			}
			if !slices.Equal(runtime.evicted, c.evicted) {
				t.Errorf("removed segments %v, want %v", runtime.evicted, c.evicted)
			}
			if charged(policy) > policy.Requested || policy.Status != "applied" {
				t.Errorf("charged %d of %d, status %s", charged(policy), policy.Requested, policy.Status)
			}
			last := fmt.Sprintf("new=%d", c.want)
			if n := len(runtime.grants); n == 0 || runtime.grants[n-1] != last || slices.ContainsFunc(runtime.grants[:n-1], func(g string) bool { return g[:3] == "new" }) {
				t.Errorf("allocations %v, want one of the new sandbox, last", runtime.grants)
			}
		})
	}
}

// What frees the space of one segment may fail. The donor then keeps its
// charge, and the space comes from the next one.
func TestAdmissionPassesAFailedDonor(t *testing.T) {
	for _, c := range []struct {
		name     string
		fail     func(*journalSandbox)
		evicted  []int64
		pending  bool
		occupied int64
	}{
		{"its answer was lost", func(s *journalSandbox) { s.loseAck = true }, []int64{1, 3, 4}, true, outputJournalCharge + 2*OutputSegmentCharge},
		{"its oldest output changed", func(s *journalSandbox) { s.segments = s.segments[1:] }, []int64{3, 4}, false, outputJournalCharge + 2*OutputSegmentCharge},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, runtime, repository := fullBudget(t, 0, 0, map[string]*journalSandbox{"a": segments(1, 2), "b": segments(3, 4, 5)})
			runtime.before = func(id string, s *journalSandbox) {
				if id == "a" {
					runtime.before = nil
					c.fail(s)
				}
			}
			if err := b.Ensure(t.Context(), "owner", "new"); err != nil {
				t.Fatal(err)
			}
			policy := repository.policies["owner"]
			donor := policy.Grants["a"]
			if (donor.Pending != nil) != c.pending || donor.Bytes != c.occupied || charged(policy) > policy.Requested || !slices.Equal(runtime.evicted, c.evicted) {
				t.Fatalf("donor %+v, charged %d of %d, removed %v", donor, charged(policy), policy.Requested, runtime.evicted)
			}
		})
	}
}

// Each step is two commands and two writes while an execution waits.
func TestAdmissionAsksFewDonors(t *testing.T) {
	for _, c := range []struct {
		name    string
		unused  int64 // of each of the 20 neighbors
		want    []string
		evicted []int64
	}{
		{"half a segment is worth a step", OutputSegmentCharge / 2, []string{"n00", "n01", "n02", "new"}, nil},
		{"small parts go only with the oldest output", outputJournalCharge, []string{"n00", "n00", "new"}, []int64{100}},
	} {
		t.Run(c.name, func(t *testing.T) {
			neighbors := map[string]*journalSandbox{}
			for i := range 20 {
				neighbors[fmt.Sprintf("n%02d", i)] = granted(smallestGrant+c.unused, int64(100+i))
			}
			b, runtime, _ := fullBudget(t, 0, 0, neighbors)
			if err := b.Ensure(t.Context(), "owner", "new"); err != nil {
				t.Fatal(err)
			}
			var asked []string
			for _, grant := range runtime.grants {
				id, _, _ := strings.Cut(grant, "=")
				asked = append(asked, id)
			}
			if !slices.Equal(asked, c.want) || !slices.Equal(runtime.evicted, c.evicted) {
				t.Fatalf("allocations %v, want of %v; removed %v, want %v", runtime.grants, c.want, runtime.evicted, c.evicted)
			}
		})
	}
}

// A donor may write after it was read. It then loses one segment at most, and
// the next one is again the oldest of all.
func TestAdmissionTakesOneSegmentFromAWritingDonor(t *testing.T) {
	b, runtime, repository := fullBudget(t, 0, 0, map[string]*journalSandbox{"a": granted(OutputAllocationUnit, 10, 11), "b": segments(1, 2, 3)})
	runtime.before = func(id string, s *journalSandbox) {
		if id == "a" {
			runtime.before = nil
			for order := int64(12); s.retained()+OutputSegmentCharge <= s.limit; order++ {
				s.segments = append(s.segments, order)
			}
		}
	}
	if err := b.Ensure(t.Context(), "owner", "new"); err != nil {
		t.Fatal(err)
	}
	if policy := repository.policies["owner"]; !slices.Equal(runtime.evicted, []int64{10, 1}) || charged(policy) > policy.Requested {
		t.Fatalf("removed %v, want [10 1]; charged %d of %d; allocations %v", runtime.evicted, charged(policy), policy.Requested, runtime.grants)
	}
}

// The log tells a full limit from a sandbox that cannot be read.
func TestOutputRefusalNamesItsReason(t *testing.T) {
	code := func(err error) string {
		for _, attr := range diagnostics.ErrorAttrs(err) {
			if attr.Key == "error_code" {
				return attr.Value.String()
			}
		}
		return ""
	}
	timeout := fmt.Errorf("receive: %w", context.DeadlineExceeded)
	for _, c := range []struct {
		name      string
		neighbor  *journalSandbox
		own       error
		want      string
		unwrapped error
	}{
		{"no neighbor has output", &journalSandbox{running: true}, nil, outputSpaceUnavailable, nil},
		{"a neighbor does not answer", &journalSandbox{running: true, segments: []int64{1, 2}, gone: timeout}, nil, outputSpaceUnavailable, nil},
		{"the sandbox does not answer", segments(1, 2), timeout, outputStateUnread, nil},
		{"the sandbox needs an upgrade", segments(1, 2), appRuntime.ErrRuntimeUpgradeRequired, outputStateUnread, appRuntime.ErrRuntimeUpgradeRequired},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, runtime, repository := fullBudget(t, 0, 0, map[string]*journalSandbox{"a": c.neighbor})
			runtime.sandboxes["new"].gone = c.own
			err := b.Ensure(t.Context(), "owner", "new")
			if code(err) != c.want || errors.Is(err, context.DeadlineExceeded) || c.unwrapped != nil && !errors.Is(err, c.unwrapped) {
				t.Fatalf("refusal = %v, code %q, want %q", err, code(err), c.want)
			}
			if got := repository.policies["owner"].Grants["new"].Bytes; got != 0 || len(runtime.evicted) != 0 {
				t.Fatalf("a refused sandbox got %d, removed %v", got, runtime.evicted)
			}
		})
	}
}

// The space was there, and the sandbox did not confirm that it got it. The
// repeat finds the same allocation done.
func TestUnconfirmedGrantIsNoFullLimit(t *testing.T) {
	b, runtime, repository := fullBudget(t, smallestGrant, 0, map[string]*journalSandbox{"a": segments(1, 2)})
	runtime.sandboxes["new"].loseAck = true
	err := b.Ensure(t.Context(), "owner", "new")
	var refusal interface{ DiagnosticReasonCode() string }
	if !errors.As(err, &refusal) || refusal.DiagnosticReasonCode() != outputStateUnread || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("refusal = %v", err)
	}
	if err := b.Ensure(t.Context(), "owner", "new"); err != nil {
		t.Fatal(err)
	}
	if got := repository.policies["owner"].Grants["new"]; got.Bytes != smallestGrant || got.Pending != nil || len(runtime.grants) != 1 || len(runtime.evicted) != 0 {
		t.Fatalf("grant %+v, allocations %v, removed %v", got, runtime.grants, runtime.evicted)
	}
}
