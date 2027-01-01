package installation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/koltsovdev/pandbox/internal/diagnostics"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/writeoutcome"
)

const DefaultExecutionOutputStorageLimit int64 = 1 << 30
const OutputAllocationUnit int64 = 4 << 20
const OutputSegmentCharge int64 = (256 << 10) + (16 << 10)
const outputJournalCharge int64 = 16 << 10

// minimumOutputGrant admits an execution: its journal and one segment.
const minimumOutputGrant = OutputSegmentCharge + outputJournalCharge
const MinimumExecutionOutputStorageLimit int64 = OutputAllocationUnit
const MaximumExecutionOutputStorageLimit int64 = (1 << 53) - 1

var ErrOutputPolicyConflict = errors.New("output storage policy revision conflict")
var ErrOutputPolicyInvalid = errors.New("invalid execution output storage limit")

func ValidateOutputStorageLimit(value int64) error {
	if value < MinimumExecutionOutputStorageLimit || value > MaximumExecutionOutputStorageLimit {
		return ErrOutputPolicyInvalid
	}
	return nil
}

type OutputGrant struct {
	Sandbox     appRuntime.Sandbox `json:"-" bson:"sandbox"`
	Bytes       int64              `json:"-" bson:"bytes"`
	Pending     *OutputAllocation  `json:"-" bson:"pending,omitempty"`
	Observation *OutputObservation `json:"-" bson:"observed,omitempty"`
}
type OutputObservation struct {
	Retained   int64     `bson:"retained"`
	ObservedAt time.Time `bson:"observed_at"`
}
type OutputAllocation struct {
	ReclaimExecution string `json:"reclaim_execution_id,omitempty" bson:"reclaim_execution_id,omitempty"`
	ReclaimCursor    uint64 `json:"reclaim_cursor,omitempty" bson:"reclaim_cursor,omitempty"`
	ID               string `json:"operation_id" bson:"operation_id"`
	Sequence         int64  `json:"sequence" bson:"sequence"`
	Bytes            int64  `json:"allocated_bytes" bson:"allocated_bytes"`
}
type OutputPolicy struct {
	UsageKnown      bool                   `json:"usage_known" bson:"usage_known"`
	UsageObservedAt *time.Time             `json:"usage_observed_at,omitempty" bson:"-"`
	OwnerID         string                 `json:"-" bson:"owner_id"`
	Revision        int64                  `json:"revision" bson:"revision"`
	LedgerRevision  int64                  `json:"-" bson:"ledger_revision"`
	Requested       int64                  `json:"execution_output_storage_limit_bytes" bson:"requested"`
	Effective       int64                  `json:"effective_limit_bytes" bson:"effective"`
	Retained        int64                  `json:"retained_bytes" bson:"retained"`
	Status          string                 `json:"status" bson:"status"`
	Reason          string                 `json:"reason,omitempty" bson:"reason,omitempty"`
	Grants          map[string]OutputGrant `json:"-" bson:"grants"`
}
type OutputPolicyRepository interface {
	LoadOutputPolicy(context.Context, string, int64) (OutputPolicy, error)
	SaveOutputPolicy(context.Context, OutputPolicy, int64) error
}
type OutputSandboxSource interface {
	Get(context.Context, string, string) (session.Record, error)
}

type OutputUsage struct {
	OldestExecution string `json:"oldest_execution_id"`
	OldestCursor    uint64 `json:"oldest_cursor"`
	Minimum         int64  `json:"minimum_bytes"`
	OwnerID         string `json:"owner_id"`
	OperationID     string `json:"operation_id"`
	Allocated       int64  `json:"allocated_bytes"`
	Retained        int64  `json:"retained_bytes"`
	Oldest          int64  `json:"oldest_order"`
	Failure         string `json:"failure,omitempty"`
}

// OutputBudget is the installation manager's serialized allocation ledger.
// It stores grants and caches their last validated usage for display.
// Every uncertain command remains charged until its same operation is confirmed.
type OutputBudget struct {
	gateOnce   sync.Once
	gate       chan struct{}
	logger     *slog.Logger
	authority  context.Context
	repository OutputPolicyRepository
	sessions   OutputSandboxSource
	runtime    appRuntime.AgentRuntime
	initial    int64
	scanAfter  map[string]string
	applied    func(ownerID string)
}

// OnApplied sets who is told that a limit saved before is applied, or why it
// is not. Set it before the first reconciliation.
func (b *OutputBudget) OnApplied(applied func(ownerID string)) { b.applied = applied }

func (m *Manager) OutputBudget(repository OutputPolicyRepository, sessions OutputSandboxSource, runtime appRuntime.AgentRuntime, initial int64) (*OutputBudget, error) {
	if err := ValidateOutputStorageLimit(initial); err != nil {
		return nil, err
	}
	return &OutputBudget{logger: m.logger, authority: m.MutationContext(), repository: repository, sessions: sessions, runtime: runtime, initial: initial}, nil
}

// Waiting for the single ledger owner is part of the request's deadline.
func (b *OutputBudget) lock(ctx context.Context) error {
	b.gateOnce.Do(func() { b.gate = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.authority.Done():
		return b.authority.Err()
	case b.gate <- struct{}{}:
	}
	if err := ctx.Err(); err != nil {
		b.unlock()
		return err
	}
	if err := b.authority.Err(); err != nil {
		b.unlock()
		return err
	}
	return nil
}
func (b *OutputBudget) unlock() { <-b.gate }

func (b *OutputBudget) load(ctx context.Context, owner string) (OutputPolicy, error) {
	if owner == "" {
		return OutputPolicy{}, ErrOutputPolicyInvalid
	}
	p, err := b.repository.LoadOutputPolicy(ctx, owner, b.initial)
	if err == nil && p.OwnerID != owner {
		return OutputPolicy{}, errors.New("output quota owner mismatch")
	}
	if p.Grants == nil {
		p.Grants = map[string]OutputGrant{}
	}
	p.deriveUsage()
	return p, err
}
func (b *OutputBudget) save(ctx context.Context, p *OutputPolicy) error {
	if err := b.authority.Err(); err != nil {
		return err
	}
	p.deriveUsage()
	previous := p.LedgerRevision
	p.LedgerRevision++
	if err := b.repository.SaveOutputPolicy(ctx, *p, previous); err != nil {
		p.LedgerRevision = previous
		return err
	}
	return nil
}

func (p *OutputPolicy) deriveUsage() {
	p.Retained, p.UsageKnown, p.UsageObservedAt = 0, true, nil
	var oldest time.Time
	for _, grant := range p.Grants {
		observation := grant.Observation
		if grant.Pending != nil || observation == nil || observation.ObservedAt.IsZero() {
			p.UsageKnown = false
			continue
		}
		p.Retained += observation.Retained
		if oldest.IsZero() || observation.ObservedAt.Before(oldest) {
			oldest = observation.ObservedAt
		}
	}
	if p.UsageKnown && !oldest.IsZero() {
		p.UsageObservedAt = &oldest
	}
}

func (b *OutputBudget) View(ctx context.Context, owner string) (OutputPolicy, error) {
	if err := b.lock(ctx); err != nil {
		return OutputPolicy{}, err
	}
	defer b.unlock()
	return b.load(ctx, owner)
}

// Update asks mayWrite right before the write, and returns its error as it is.
func (b *OutputBudget) Update(ctx context.Context, owner string, revision, limit int64, mayWrite func(context.Context) error) (OutputPolicy, error) {
	if err := ValidateOutputStorageLimit(limit); err != nil {
		return OutputPolicy{}, err
	}
	if err := b.lock(ctx); err != nil {
		return OutputPolicy{}, err
	}
	defer b.unlock()
	p, err := b.load(ctx, owner)
	if err != nil {
		return p, err
	}
	if p.Revision != revision {
		return p, ErrOutputPolicyConflict
	}
	if err := mayWrite(ctx); err != nil {
		return p, err
	}
	p.Revision++
	p.Requested = limit
	p.Status = "applying"
	p.Reason = ""
	p.Effective = max(limit, charged(p))
	err = b.save(ctx, &p)
	if err == nil && b.logger != nil {
		b.logger.InfoContext(ctx, "execution_output_policy_saved", "owner_id", owner, "policy_revision", p.Revision, "requested_bytes", limit, "effective_bytes", p.Effective)
	}
	return p, err
}
func charged(p OutputPolicy) int64 {
	var n int64
	for _, g := range p.Grants {
		v := g.Bytes
		if g.Pending != nil {
			v = max(v, g.Pending.Bytes)
		}
		n += v
	}
	return n
}

func (b *OutputBudget) command(ctx context.Context, owner string, g OutputGrant, allocation *OutputAllocation) (OutputUsage, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	bridge, err := b.runtime.OpenAgent(appRuntime.ControlContext(ctx), g.Sandbox)
	if err != nil {
		return OutputUsage{}, err
	}
	defer bridge.Close()
	identity := bridge.Identity()
	if !identity.MatchesOwnership(g.Sandbox, identity.InstallationID) || !identity.SupportsCurrentContract() {
		return OutputUsage{}, appRuntime.ErrUnsupportedRuntime
	}
	id, err := randomID()
	if err != nil {
		return OutputUsage{}, err
	}
	if allocation == nil {
		diagnostics.CountTraffic("runtime_bridge_stats", "output_storage_inspects", 1)
	}
	request := map[string]any{"type": "output.storage.inspect", "request_id": id, "owner_id": owner, "runtime_incarnation": identity.Incarnation}
	if allocation != nil {
		request["type"] = "output.storage.allocate"
		request["operation_id"] = allocation.ID
		request["sequence"] = allocation.Sequence
		request["reclaim_execution_id"] = allocation.ReclaimExecution
		request["reclaim_cursor"] = allocation.ReclaimCursor
		request["allocated_bytes"] = allocation.Bytes
	}
	if err = bridge.Send(ctx, request); err != nil {
		return OutputUsage{}, err
	}
	for {
		var response struct {
			RequestID string      `json:"request_id"`
			Error     string      `json:"error"`
			Code      string      `json:"code"`
			Storage   OutputUsage `json:"storage"`
		}
		if err = bridge.Receive(ctx, &response); err != nil {
			return OutputUsage{}, err
		}
		if response.RequestID != id {
			continue
		}
		if response.Error != "" || response.Code != "" {
			return OutputUsage{}, &appRuntime.AgentError{Code: response.Code}
		}
		if response.Storage.OwnerID != owner {
			return OutputUsage{}, errors.New("output storage owner mismatch")
		}
		if allocation != nil && (response.Storage.OperationID != allocation.ID || response.Storage.Allocated != allocation.Bytes) {
			return OutputUsage{}, errors.New("output allocation acknowledgement mismatch")
		}
		return response.Storage, nil
	}
}

func (g *OutputGrant) observe(usage OutputUsage) bool {
	if g.Pending != nil || usage.Allocated != g.Bytes || usage.Failure != "" {
		return false
	}
	g.Observation = &OutputObservation{Retained: usage.Retained, ObservedAt: time.Now().UTC().Truncate(time.Millisecond)}
	return true
}

func (b *OutputBudget) inspect(ctx context.Context, p *OutputPolicy, id string) (OutputUsage, error) {
	g := p.Grants[id]
	usage, err := b.command(ctx, p.OwnerID, g, nil)
	if err == nil && g.observe(usage) {
		p.Grants[id] = g
	}
	// Allocation uses the live response under its existing rules.
	return usage, err
}

func (b *OutputBudget) allocate(ctx context.Context, p *OutputPolicy, id string, target int64, reclaim ...OutputUsage) error {
	g := p.Grants[id]
	g.Observation = nil
	if g.Pending == nil {
		op, err := randomID()
		if err != nil {
			return err
		}
		g.Pending = &OutputAllocation{ID: op, Sequence: p.LedgerRevision + 1, Bytes: target}
		if len(reclaim) > 0 {
			g.Pending.ReclaimExecution = reclaim[0].OldestExecution
			g.Pending.ReclaimCursor = reclaim[0].OldestCursor
		}
		p.Grants[id] = g
		if charged(*p) > p.Effective {
			return errors.New("output allocation exceeds owner budget")
		}
		if err = b.save(ctx, p); err != nil {
			return err
		}
	}
	if _, err := b.command(ctx, p.OwnerID, g, g.Pending); err != nil {
		if appRuntime.IsAgentError(err, "output_retention_changed") || appRuntime.IsAgentError(err, "output_metadata_allocation_required") {
			g.Pending = nil
			p.Grants[id] = g
			if saveErr := b.save(ctx, p); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	confirmed := *g.Pending
	g.Bytes = g.Pending.Bytes
	g.Pending = nil
	p.Grants[id] = g
	if err := b.save(ctx, p); err != nil {
		return err
	}
	if b.logger != nil {
		b.logger.InfoContext(ctx, "execution_output_allocation_confirmed", "owner_id", p.OwnerID, "sandbox_id", id, "operation_id", confirmed.ID, "allocated_bytes", confirmed.Bytes, "reclaim_execution_id", confirmed.ReclaimExecution, "reclaim_cursor", confirmed.ReclaimCursor)
	}
	return nil
}

// Ensure is called before execution admission and by current execution
// reconciliation. Allocation never depends on a consumer acknowledging output.
func (b *OutputBudget) Ensure(ctx context.Context, owner, id string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	p, err := b.load(ctx, owner)
	if err != nil {
		return err
	}
	record, err := b.sessions.Get(ctx, owner, id)
	if err != nil {
		return err
	}
	if record.OwnerID != owner {
		return errors.New("output sandbox owner mismatch")
	}
	if _, ok := p.Grants[id]; !ok {
		p.Grants[id] = OutputGrant{Sandbox: record.RuntimeIdentity()}
		if err = b.save(ctx, &p); err != nil {
			return err
		}
	}
	return b.reconcile(ctx, &p, id)
}
func (b *OutputBudget) Reconcile(ctx context.Context, owner string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	p, err := b.load(ctx, owner)
	if err != nil {
		return err
	}
	return b.reconcile(ctx, &p, "")
}
func (b *OutputBudget) reconcile(ctx context.Context, p *OutputPolicy, target string) error {
	if err := b.authority.Err(); err != nil {
		return err
	}
	usage := map[string]OutputUsage{}
	ids := make([]string, 0, len(p.Grants))
	for id := range p.Grants {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// A bounded background scan resumes after its last attempted neighbor.
	// Unavailable prefixes cannot monopolize every reconciliation window.
	if after := b.scanAfter[p.OwnerID]; after != "" {
		start := sort.SearchStrings(ids, after)
		if start < len(ids) && ids[start] == after {
			start++
		}
		ids = append(ids[start:], ids[:start]...)
	}
	// Admission first verifies its own fenced grant. Neighbor observations are
	// needed only to transfer occupied quota, never to spend an existing grant
	// or genuinely unallocated space. Unknown grants remain fully charged.
	if target != "" {
		for i, id := range ids {
			if id == target {
				ids = append([]string{target}, append(ids[:i], ids[i+1:]...)...)
				break
			}
		}
	}
	var blocked error
	blockedReason := "runtime_reconciliation_required"
	previousStatus, previousReason, previousEffective := p.Status, p.Reason, p.Effective
	neighborCtx, cancelNeighbors := context.WithTimeout(ctx, 3*time.Second)
	defer cancelNeighbors()
	for _, id := range ids {
		if target != "" && id != target {
			u, known := usage[target]
			if !known || p.Grants[target].Bytes-u.Retained >= minimumOutputGrant || p.Requested-charged(*p) >= smallestOutputGrowth(p.Grants[target].Bytes) {
				break
			}
		}
		observeCtx := ctx
		if id != target {
			if neighborCtx.Err() != nil {
				blocked = neighborCtx.Err()
				break
			}
			observeCtx = neighborCtx
			if b.scanAfter == nil {
				b.scanAfter = make(map[string]string)
			}
			b.scanAfter[p.OwnerID] = id
		}
		g := p.Grants[id]
		record, observeErr := b.sessions.Get(observeCtx, p.OwnerID, id)
		if observeErr == nil && record.OwnerID == p.OwnerID && record.Status == session.StateDeleted && !record.CleanupPending {
			delete(p.Grants, id)
			if err := b.save(ctx, p); err != nil {
				return err
			}
			continue
		}
		if observeErr != nil || record.OwnerID != p.OwnerID {
			blocked = errors.New("output sandbox ownership unavailable")
			continue
		}
		if g.Pending != nil {
			if err := b.allocate(observeCtx, p, id, g.Pending.Bytes); err != nil {
				blocked = err
				continue
			}
			g = p.Grants[id]
		}
		u, err := b.inspect(observeCtx, p, id)
		if err != nil {
			blocked = err
			continue
		}
		if u.Allocated != g.Bytes {
			blocked = errors.New("output allocation reconciliation required")
			continue
		}
		if u.Failure != "" {
			blocked = errors.New("runtime output capture unavailable")
			blockedReason = "output_capture_unavailable"
			continue
		}
		usage[id] = u
	}
	// Contraction uses confirmed release, never a stale usage deduction.
	for charged(*p) > p.Requested {
		victim := oldestOutputGrant(usage, p.Grants, "")
		if victim == "" {
			blocked = errors.New("retained runtime allocation is unreachable")
			break
		}
		g := p.Grants[victim]
		u := usage[victim]
		next := max(u.Minimum, max(g.Bytes-(charged(*p)-p.Requested), u.Retained-OutputSegmentCharge))
		if err := b.allocate(ctx, p, victim, next, usage[victim]); err != nil {
			blocked = err
			delete(usage, victim)
			continue
		}
		u, err := b.inspect(ctx, p, victim)
		if err != nil {
			blocked = err
			delete(usage, victim)
		} else {
			usage[victim] = u
		}
	}
	if target != "" {
		g := p.Grants[target]
		u, ok := usage[target]
		if ok && (g.Bytes == 0 || g.Bytes-u.Retained < OutputAllocationUnit/2) {
			available := max(int64(0), p.Requested-charged(*p))
			wanted := smallestOutputGrowth(g.Bytes)
			if g.Bytes < minimumOutputGrant {
				if err := b.releaseFor(ctx, p, usage, target, wanted); err != nil {
					blocked = err
				}
				available = max(int64(0), p.Requested-charged(*p))
			} else if available < wanted && g.Bytes-u.Retained < minimumOutputGrant {
				victim := oldestOutputGrant(usage, p.Grants, target)
				if u.Oldest > 0 && (victim == "" || (usage[victim].Oldest > 0 && u.Oldest <= usage[victim].Oldest)) {
					if err := b.allocate(ctx, p, target, g.Bytes, u); err != nil {
						blocked = err
					}
					victim = ""
				}
				if victim != "" {
					other := usage[victim]
					next := max(other.Minimum, other.Retained-OutputSegmentCharge)
					if err := b.allocate(ctx, p, victim, next, usage[victim]); err != nil {
						blocked = err
					} else {
						available = max(int64(0), p.Requested-charged(*p))
					}
				}
			}
			growth := min(OutputAllocationUnit, available)
			if growth >= wanted {
				if err := b.allocate(ctx, p, target, g.Bytes+growth); err != nil {
					blocked = err
				}
			}
		}
		if p.Grants[target].Bytes < minimumOutputGrant && blocked == nil {
			blocked = errors.New("output allocation unavailable")
		}
	}
	for id := range usage {
		u, err := b.inspect(ctx, p, id)
		if err != nil {
			blocked = err
			delete(usage, id)
		} else {
			usage[id] = u
		}
	}
	p.Effective = max(p.Requested, charged(*p))
	p.Status = "applied"
	p.Reason = ""
	if blocked != nil {
		p.Status = "blocked"
		p.Reason = blockedReason
	}
	changed := p.Status != previousStatus || p.Reason != previousReason || p.Effective != previousEffective
	err := b.save(ctx, p)
	if changed && b.applied != nil && writeoutcome.MayHaveSaved(err) {
		b.applied(p.OwnerID)
	}
	if err != nil {
		return err
	}
	if b.logger != nil && changed {
		b.logger.InfoContext(ctx, "execution_output_policy_application", "owner_id", p.OwnerID, "policy_revision", p.Revision, "requested_bytes", p.Requested, "effective_bytes", p.Effective, "retained_bytes", p.Retained, "status", p.Status, "reason_code", p.Reason)
	}
	if target == "" {
		return nil
	}
	_, known := usage[target]
	g := p.Grants[target]
	switch {
	case known && g.Bytes >= minimumOutputGrant:
		return nil
	case known && g.Pending == nil:
		return refuseOutput(ctx, outputSpaceUnavailable, blocked)
	default:
		return refuseOutput(ctx, outputStateUnread, blocked)
	}
}

// smallestOutputGrowth is the least worth adding to a grant of this size. A
// grant below the minimum admits nothing, so less than the rest of it would
// only take the space from others.
func smallestOutputGrowth(bytes int64) int64 {
	if bytes < minimumOutputGrant {
		return minimumOutputGrant - bytes
	}
	return OutputSegmentCharge
}

// releaseFor frees wanted bytes of the limit for target. A step takes at most
// one segment from one donor, the unused part of its grant before any output;
// then the donor is read again and the next one is chosen anew. So a donor that
// writes meanwhile loses one segment at most. A donor that fails is left alone
// until the next pass.
func (b *OutputBudget) releaseFor(ctx context.Context, p *OutputPolicy, usage map[string]OutputUsage, target string, wanted int64) error {
	var failed error
	for p.Requested-charged(*p) < wanted {
		if err := ctx.Err(); err != nil {
			return err
		}
		donor := nextOutputDonor(usage, p.Grants, target, wanted-(p.Requested-charged(*p)))
		if donor == "" {
			break
		}
		u, held := usage[donor], p.Grants[donor].Bytes
		var err error
		if u.Retained < held {
			err = b.allocate(ctx, p, donor, max(u.Retained, held-OutputSegmentCharge))
		} else {
			err = b.allocate(ctx, p, donor, max(u.Minimum, held-OutputSegmentCharge), u)
		}
		if err == nil {
			u, err = b.inspect(ctx, p, donor)
		}
		if err != nil {
			failed = err
			delete(usage, donor)
			continue
		}
		usage[donor] = u
	}
	return failed
}

// nextOutputDonor is the sandbox with the most unused space, which costs no
// output, and otherwise the one with the oldest output. Less than half a
// segment is looked for only when it is all that is missing: many such steps
// would only delay the execution.
func nextOutputDonor(usage map[string]OutputUsage, grants map[string]OutputGrant, exclude string, missing int64) string {
	best, most := "", min(OutputSegmentCharge/2, missing)
	for id, u := range usage {
		unused := grants[id].Bytes - u.Retained
		if id == exclude || unused < most || (unused == most && best != "" && id > best) {
			continue
		}
		best, most = id, unused
	}
	if best != "" {
		return best
	}
	return oldestOutputGrant(usage, grants, exclude)
}

func oldestOutputGrant(usage map[string]OutputUsage, grants map[string]OutputGrant, exclude string) string {
	best := ""
	for id, u := range usage {
		if id == exclude || grants[id].Bytes <= u.Minimum {
			continue
		}
		if best == "" || u.Oldest < usage[best].Oldest || (u.Oldest == usage[best].Oldest && id < best) {
			best = id
		}
	}
	return best
}

// RecoverOutputGrant binds a recovered sandbox's grant to its confirmed new
// runtime incarnation before the old identity is used for any command. The
// grant's size, charge and pending allocation are kept; no grant is created.
// The new runtime's own allocation tells which state the grant is in: the
// confirmed size, or a pending allocation already applied under its
// operation. The pending allocation is then repeated whole (its ID, sequence,
// size and reclaim fields), which the runtime accepts once. A runtime that
// reports its output storage failed is retried; anything else is a
// *session.RecoveryRequiredError: the quota debt stays charged, unreleased.
func (b *OutputBudget) RecoverOutputGrant(ctx context.Context, record session.Record) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.lock(ctx); err != nil {
		return err
	}
	defer b.unlock()
	p, err := b.load(ctx, record.OwnerID)
	if err != nil {
		return err
	}
	g, ok := p.Grants[record.ID]
	if !ok {
		return nil // admission creates it for the current identity
	}
	target := record.RuntimeIdentity()
	unconfirmed := func(message string) error {
		if b.logger != nil {
			b.logger.WarnContext(ctx, "execution_output_grant_unconfirmed", "owner_id", record.OwnerID, "sandbox_id", record.ID, "reason_code", session.RecoveryOutputUnconfirmed, "message", message)
		}
		return &session.RecoveryRequiredError{Reason: session.RecoveryOutputUnconfirmed, Message: "the sandbox output allocation does not match its runtime; automatic recovery stopped"}
	}
	if g.Sandbox.ContainerID != target.ContainerID || g.Sandbox.SessionID != target.SessionID || target.RuntimeIncarnation == "" {
		return unconfirmed("grant belongs to another container")
	}
	candidate := g
	candidate.Sandbox = target
	usage, err := b.command(ctx, p.OwnerID, candidate, nil)
	if err != nil {
		if code, ok := outputContradiction(err); ok {
			return unconfirmed("runtime refused the allocation inspection: " + code)
		}
		return err // authority, runtime or transport: retried within the deadline
	}
	switch {
	case g.Pending != nil && usage.OperationID == g.Pending.ID && usage.Allocated == g.Pending.Bytes:
		// The pending allocation was applied before its answer was lost.
	case g.Pending != nil && usage.OperationID != g.Pending.ID && usage.Allocated == g.Bytes:
		// The pending allocation was not applied yet.
	case g.Pending == nil && usage.Allocated == g.Bytes:
	default:
		return unconfirmed(fmt.Sprintf("runtime allocation %d under %q, grant %d", usage.Allocated, usage.OperationID, g.Bytes))
	}
	if usage.Failure != "" {
		// The allocation matches, but the runtime reports that it cannot
		// store output (its journal did not load): every execution would be
		// refused. Nothing is rebound, applied or released; the recovery
		// step is retried within its deadline.
		if b.logger != nil {
			b.logger.WarnContext(ctx, "execution_output_storage_unavailable", "owner_id", record.OwnerID, "sandbox_id", record.ID, "failure", usage.Failure)
		}
		return fmt.Errorf("%w: %s", session.ErrOutputStorageUnavailable, usage.Failure)
	}
	if !sameGrantIdentity(g.Sandbox, target) {
		candidate.Observation = nil
		candidate.observe(usage)
		p.Grants[record.ID] = candidate
		if err := b.save(ctx, &p); err != nil {
			return err
		}
		if b.logger != nil {
			b.logger.InfoContext(ctx, "execution_output_grant_rebound", "owner_id", p.OwnerID, "sandbox_id", record.ID, "runtime_incarnation", target.RuntimeIncarnation, "allocated_bytes", g.Bytes, "pending", g.Pending != nil)
		}
	}
	if candidate.Pending == nil {
		return nil
	}
	if err := b.allocate(ctx, &p, record.ID, candidate.Pending.Bytes); err != nil {
		if code, ok := outputContradiction(err); ok {
			return unconfirmed("runtime refused the pending allocation: " + code)
		}
		// Retried within the deadline: a refusal before it applied
		// (output_retention_changed, output_metadata_allocation_required:
		// allocate dropped the pending operation and saved that), or an
		// authority, runtime or transport failure (the pending operation
		// stays and is repeated whole).
		return err
	}
	return nil
}

// outputContradiction reports a runtime refusal that proves the grant and
// the runtime's allocation contradict each other: another owner, or an
// allocation the runtime holds as stale, conflicting or invalid. Only such
// a refusal stops a recovery; any other is retried.
func outputContradiction(err error) (string, bool) {
	for _, code := range []string{"output_storage_owner_mismatch", "stale_output_allocation", "output_allocation_conflict", "invalid_output_allocation"} {
		if appRuntime.IsAgentError(err, code) {
			return code, true
		}
	}
	return "", false
}

func sameGrantIdentity(a, b appRuntime.Sandbox) bool {
	return a.ContainerID == b.ContainerID && a.SessionID == b.SessionID && a.Role == b.Role && a.RuntimeIncarnation == b.RuntimeIncarnation &&
		a.OperationID == b.OperationID && a.SpecFingerprint == b.SpecFingerprint && a.ImageID == b.ImageID
}
