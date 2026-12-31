package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// recoveryRuntime is one retained workspace container with a Mongo service,
// as Docker would report them across stops and starts.
type recoveryRuntime struct {
	fakeRuntime
	mu sync.Mutex

	running, missing, volumeMissing bool
	startedAt                       string
	incarnation                     string
	starts                          int
	// loseAck: the next start happens but its answer is lost.
	loseAck bool
	// exitAfterStart: the workspace stops again right after each start.
	exitAfterStart bool
	// replaceVolumeOnStart: Docker mounts a new volume at /workspace.
	replaceVolumeOnStart bool
	// runningElsewhere: the container runs although recovery never started it.
	profile        *appRuntime.ProcessProfile
	inspectFailure error
	// openFailure: the runtime agent answers this although Inspect saw the
	// container running (it stopped in between).
	openFailure error
	stops       int
	inspects    int
	contexts    []int64

	serviceRunning bool
	serviceStarts  int
	serviceMissing bool
}

const recoverySession = "recovered"

func newRecoveryRuntime() *recoveryRuntime {
	return &recoveryRuntime{startedAt: "2026-11-11T20:00:00Z", incarnation: "incarnation-0", profile: storedProcessProfile()}
}

// storedProcessProfile is the test profile as a store keeps it: its groups
// are a list, empty here.
func storedProcessProfile() *appRuntime.ProcessProfile {
	profile := testProcessProfile()
	profile.Groups = []uint32{}
	return profile
}

func (r *recoveryRuntime) sandboxLocked() appRuntime.Sandbox {
	return appRuntime.Sandbox{ContainerID: "workspace", SessionID: recoverySession, Role: appRuntime.RoleWorkspace, OperationID: "provision-" + recoverySession,
		SpecFingerprint: strings.Repeat("f", 64), ImageID: "image-id", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), Running: r.running, EverStarted: true}
}

func (r *recoveryRuntime) volumesLocked() []appRuntime.RetainedVolume {
	created := "2026-11-01T00:00:00Z"
	if r.replaceVolumeOnStart && r.starts > 0 {
		created = "2026-11-12T00:00:00Z"
	}
	return []appRuntime.RetainedVolume{
		{Container: "workspace", Destination: "/workspace", Name: "anon-workspace", CreatedAt: created},
		{Container: "workspace", Destination: "/home/sandbox", Name: "anon-home", CreatedAt: "2026-11-01T00:00:00Z"},
		{Container: "workspace", Destination: "/opt/pandbox/tools", Name: "anon-tools", CreatedAt: "2026-11-01T00:00:00Z"},
	}
}

func (r *recoveryRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inspects++
	switch {
	case r.inspectFailure != nil:
		return appRuntime.Sandbox{}, r.inspectFailure
	case r.missing:
		return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
	}
	return r.sandboxLocked(), nil
}

func (r *recoveryRuntime) InspectRetainedWorkspace(context.Context, appRuntime.Sandbox) (appRuntime.RetainedContainer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.inspectFailure != nil:
		return appRuntime.RetainedContainer{}, r.inspectFailure
	case r.missing:
		return appRuntime.RetainedContainer{}, appRuntime.ErrSandboxContainerMissing
	case r.volumeMissing:
		return appRuntime.RetainedContainer{}, appRuntime.ErrRetainedVolumeMissing
	}
	return appRuntime.RetainedContainer{Sandbox: r.sandboxLocked(), StartedAt: r.startedAt, Volumes: r.volumesLocked()}, nil
}

func (r *recoveryRuntime) StartRetainedWorkspace(_ context.Context, _ appRuntime.Sandbox, want []appRuntime.RetainedVolume) (appRuntime.RetainedContainer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.volumeMissing {
		return appRuntime.RetainedContainer{}, appRuntime.ErrRetainedVolumeMissing
	}
	r.starts++
	r.startedAt = fmt.Sprintf("2026-11-12T01:00:%02dZ", r.starts)
	r.incarnation = fmt.Sprintf("incarnation-%d", r.starts)
	r.running = !r.exitAfterStart
	if r.loseAck {
		r.loseAck = false
		return appRuntime.RetainedContainer{}, errors.New("docker answer lost")
	}
	return appRuntime.RetainedContainer{Sandbox: r.sandboxLocked(), StartedAt: r.startedAt, Volumes: r.volumesLocked()}, nil
}

func (r *recoveryRuntime) InspectRetainedService(_ context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.RetainedContainer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.serviceMissing {
		return appRuntime.RetainedContainer{}, appRuntime.ErrSandboxContainerMissing
	}
	return appRuntime.RetainedContainer{Sandbox: appRuntime.Sandbox{ContainerID: spec.ContainerID, Running: r.serviceRunning},
		Volumes: []appRuntime.RetainedVolume{{Container: "mongo", Destination: "/data/db", Name: "pandbox-" + recoverySession + "-mongo-data", CreatedAt: "2026-11-01T00:00:00Z"}}}, nil
}

func (r *recoveryRuntime) ObserveServiceReady(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.serviceRunning {
		r.serviceRunning = true
		r.serviceStarts++
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending}, nil
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, ObservedAt: time.Now().UTC()}, nil
}

func (*recoveryRuntime) EnsureServiceNetwork(context.Context, string, string, string) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, errors.New("not used")
}
func (*recoveryRuntime) EnsureServiceVolume(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, errors.New("recovery must not ensure a volume")
}
func (*recoveryRuntime) EnsureServiceContainer(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, errors.New("recovery must not create a container")
}
func (*recoveryRuntime) ObserveServiceResource(context.Context, appRuntime.ServiceResourceSpec, string) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{}, errors.New("not used")
}
func (*recoveryRuntime) DeleteServiceContainer(context.Context, appRuntime.ServiceResourceSpec) error {
	return errors.New("recovery must not delete")
}
func (*recoveryRuntime) DeleteServiceVolume(context.Context, appRuntime.ServiceResourceSpec) error {
	return errors.New("recovery must not delete")
}
func (*recoveryRuntime) DeleteServiceNetwork(context.Context, string, string, string) error {
	return errors.New("recovery must not delete")
}

func (r *recoveryRuntime) Stop(_ context.Context, expected appRuntime.Sandbox) (appRuntime.Sandbox, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stops++
	if r.missing {
		// As the Docker runtime reports a container that is gone.
		return appRuntime.Sandbox{}, appRuntime.ErrSandboxContainerMissing
	}
	r.running = false
	return r.sandboxLocked(), nil
}

func (r *recoveryRuntime) Delete(context.Context, appRuntime.Sandbox) error {
	return errors.New("recovery must not delete the workspace")
}

func (r *recoveryRuntime) OpenAgent(_ context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.openFailure != nil {
		return nil, r.openFailure
	}
	if !r.running {
		return nil, errors.New("runtime agent unreachable")
	}
	if expected.RuntimeIncarnation != "" && expected.RuntimeIncarnation != r.incarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	profile := *r.profile
	return &recoveryBridge{runtime: r, identity: appRuntime.AgentIdentity{
		Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "installation",
		SessionID: expected.SessionID, Role: expected.Role, Incarnation: r.incarnation,
		Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: &profile,
	}}, nil
}

type recoveryBridge struct {
	runtime  *recoveryRuntime
	identity appRuntime.AgentIdentity
	reply    map[string]any
}

func (b *recoveryBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (*recoveryBridge) Close() error                         { return nil }
func (b *recoveryBridge) Send(_ context.Context, value any) error {
	m := value.(map[string]any)
	if m["type"] == "environment.context" {
		raw, _ := json.Marshal(m["context"])
		var dto appRuntime.EnvironmentContext
		_ = json.Unmarshal(raw, &dto)
		b.runtime.mu.Lock()
		b.runtime.contexts = append(b.runtime.contexts, dto.Revision)
		b.runtime.mu.Unlock()
	}
	b.reply = map[string]any{"type": "result", "request_id": m["request_id"]}
	if m["type"] == "environment.context" {
		b.reply["guide"] = "guide after recovery"
	}
	return nil
}
func (b *recoveryBridge) Receive(_ context.Context, v any) error {
	raw, _ := json.Marshal(b.reply)
	return json.Unmarshal(raw, v)
}

func (r *recoveryRuntime) set(fn func(*recoveryRuntime)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(r)
}

// readyRecoveryRecord is a sandbox that was ready on incarnation-0, with a
// Mongo service and a completed project preparation.
func readyRecoveryRecord(now time.Time) Record {
	l := NewLifecycle(recoverySession, now.Add(-time.Hour))
	l.Provision.Step = StepComplete
	l.Provision.Spec.Fingerprint = strings.Repeat("f", 64)
	l.Provision.Spec.BaseImage = "image-id"
	mongo := environment.Service{ID: "mongo", Version: "7.0", Image: "mongo:7.0", PlatformDigest: "sha256:mongo"}
	l.Provision.Spec.Environment = &environment.Resolution{Services: []environment.Service{mongo}}
	l.Provision.Spec.ServiceSteps = []FrozenServiceStep{{ID: "mongo", ContainerID: "service", Ready: true, Health: "ready"}}
	profile := storedProcessProfile()
	l.Provision.Spec.Preparation = PreparationPlan{TargetIncarnation: "incarnation-0", TargetProfileID: profile.ID, TargetProfileDigest: profile.Digest, ResultConfirmed: true, SpecFingerprint: "original-receipt"}
	finished := now.Add(-50 * time.Minute)
	deadline := now.Add(-55 * time.Minute)
	l.ProjectPreparation = &projectsetup.Preparation{State: "succeeded", Phase: "complete", Generation: 1, ContextRevision: 2, ContextConfirmed: true, FeatureAvailable: true, FinishedAt: &finished, Deadline: &deadline, Fingerprint: "setup-fingerprint"}
	l.OwnerGeneration = 1
	l.ResourcesRecoveredGeneration = 1
	first := now.Add(-time.Hour)
	// The fields a stored session document has (the store's validator).
	identity, slot, _ := AssignDisplayIdentity(nil, nil, DefaultSandboxLimit, DefaultNameSet, firstName)
	return Record{DisplayIdentity: &identity, NamespaceSlot: &slot, ID: recoverySession, OwnerID: "owner", Capabilities: []string{}, IdempotencyKey: recoverySession, RequestFingerprint: strings.Repeat("a", 64), SandboxImage: "image-id",
		CreatedAt: now.Add(-time.Hour).Truncate(time.Millisecond), UpdatedAt: now.Add(-time.Hour).Truncate(time.Millisecond),
		ContainerID: "workspace", Status: StateReady, RuntimeReachable: true, FirstReadyAt: &first,
		RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "incarnation-0", RuntimeProfile: profile,
		Environment: &environment.Resolution{Services: []environment.Service{mongo}}, Lifecycle: l}
}

type recoveryHarness struct {
	t          *testing.T
	repo       *sessionRepo
	runtime    *recoveryRuntime
	controller *Controller
	clock      time.Time
	resources  *orderedRecovery
	grants     *fakeGrants
}

// orderedRecovery records what each child-resource recovery saw.
type orderedRecovery struct {
	mu   sync.Mutex
	seen []Record
	err  error
}

func (r *orderedRecovery) EnsureRecovered(_ context.Context, record Record, _ int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, record)
	return r.err
}

type fakeGrants struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (g *fakeGrants) RecoverOutputGrant(_ context.Context, record Record) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, record.RuntimeIncarnation)
	return g.err
}

func newRecoveryHarness(t *testing.T, record Record) *recoveryHarness {
	t.Helper()
	h := &recoveryHarness{t: t, repo: &sessionRepo{records: map[string]Record{record.ID: record}, byKey: map[string]string{}}, runtime: newRecoveryRuntime(),
		clock: time.Now().UTC(), resources: &orderedRecovery{}, grants: &fakeGrants{}}
	h.start(record.Lifecycle.OwnerGeneration)
	return h
}

// start opens a controller of generation, as a Manager start does.
func (h *recoveryHarness) start(generation int64) {
	if h.controller != nil {
		_ = h.controller.Close()
	}
	c, err := NewController(h.t.Context(), generation, h.repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		h.t.Fatal(err)
	}
	c.now = func() time.Time { return h.clock }
	c.jitter = func(d time.Duration, _ string, _ int) time.Duration { return d }
	c.SetResourceRecovery(h.resources)
	c.SetOutputGrantRecovery(h.grants)
	h.controller = c
	h.t.Cleanup(func() { _ = c.Close() })
}

func (h *recoveryHarness) record() Record {
	record, err := h.repo.SessionByID(h.t.Context(), recoverySession)
	if err != nil {
		h.t.Fatal(err)
	}
	return record
}

// drive advances the lifecycle like its workers do, moving the clock to each
// scheduled attempt, until stop holds or nothing is scheduled.
func (h *recoveryHarness) drive(stop func(Record) bool) Record {
	h.t.Helper()
	for range 200 {
		record := h.record()
		if stop(record) {
			return record
		}
		if next := record.Lifecycle.NextAttemptAt; next != nil && next.After(h.clock) {
			h.clock = *next
		}
		_ = h.controller.advance(recoverySession)
		after := h.record()
		if after.Lifecycle.NextAttemptAt == nil && after.Lifecycle.Revision == record.Lifecycle.Revision {
			return after
		}
	}
	h.t.Fatalf("lifecycle did not settle: %+v", h.record().Lifecycle.Recovery)
	return Record{}
}

func recovered(r Record) bool {
	return r.Status == StateReady && r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.State == RecoveryCompleted
}

// recoveryState: the recovery reached state; a required one also settled
// (its stop done, nothing scheduled).
func recoveryState(state string) func(Record) bool {
	return func(r Record) bool {
		rec := r.Lifecycle.Recovery
		return rec != nil && rec.State == state && !rec.StopPending && (state != RecoveryRequired || r.Lifecycle.NextAttemptAt == nil)
	}
}

func TestRecoveryStartsTheSameStoppedWorkspaceAndRebindsItsRuntime(t *testing.T) {
	now := time.Now().UTC()
	original := readyRecoveryRecord(now)
	// The image bindings artifact retention keeps for a sandbox that is not
	// deleted (its GC roots).
	original.Environment.WorkspaceBuildKey = "build-key"
	original.Environment.LocalImage = artifact.LocalImage{EngineID: "engine", ImageID: "sha256:" + strings.Repeat("b", 64), Platform: "linux/arm64"}
	h := newRecoveryHarness(t, original)
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = false, false })

	var statuses []State
	record := h.drive(func(r Record) bool { statuses = append(statuses, r.Status); return recovered(r) })
	if !recovered(record) {
		t.Fatalf("not recovered: status=%s recovery=%+v failure=%q", record.Status, record.Lifecycle.Recovery, record.Failure)
	}
	for _, status := range statuses {
		if status == StateDeleted || status == StateDeleting {
			t.Fatalf("recovery passed through %s", status)
		}
	}
	if record.SandboxImage != original.SandboxImage || record.ContainerID != original.ContainerID || record.Environment.WorkspaceBuildKey != "build-key" || record.Environment.LocalImage != original.Environment.LocalImage {
		t.Fatalf("recovery changed the image bindings: image=%q container=%q environment=%+v", record.SandboxImage, record.ContainerID, record.Environment)
	}
	if h.runtime.starts != 1 || h.runtime.serviceStarts != 1 || h.runtime.stops != 0 {
		t.Fatalf("starts=%d service starts=%d stops=%d", h.runtime.starts, h.runtime.serviceStarts, h.runtime.stops)
	}
	if record.RuntimeIncarnation != "incarnation-1" || record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation != "incarnation-1" || !record.RuntimeReachable {
		t.Fatalf("runtime binding=%q target=%q reachable=%v", record.RuntimeIncarnation, record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation, record.RuntimeReachable)
	}
	if record.Lifecycle.Provision.Spec.Preparation.SpecFingerprint != "original-receipt" {
		t.Fatalf("the preparation receipt was rewritten: %q", record.Lifecycle.Provision.Spec.Preparation.SpecFingerprint)
	}
	if record.Lifecycle.Recovery.PreviousIncarnation != "incarnation-0" || record.Lifecycle.Recovery.PreviousStoppedAt == nil || record.Lifecycle.RuntimeStoppedAt != nil {
		t.Fatalf("stop proof: previous=%+v current=%v", record.Lifecycle.Recovery, record.Lifecycle.RuntimeStoppedAt)
	}
	p := record.Lifecycle.ProjectPreparation
	if !p.ContextConfirmed || p.ContextRevision != 3 || p.State != "succeeded" || p.FinishedAt == nil || !p.FinishedAt.Equal(now.Add(-50*time.Minute)) || p.Fingerprint != "setup-fingerprint" {
		t.Fatalf("preparation after recovery: %+v", p)
	}
	if p.EnvironmentGuide != "guide after recovery" {
		t.Fatalf("guide after recovery = %q", p.EnvironmentGuide)
	}
	if len(h.runtime.contexts) != 1 || h.runtime.contexts[0] != 3 {
		t.Fatalf("context publications=%v", h.runtime.contexts)
	}
	if len(h.grants.calls) != 1 || h.grants.calls[0] != "incarnation-1" {
		t.Fatalf("output grant recovery=%v", h.grants.calls)
	}
	if !record.IsReadyForWork() || record.Lifecycle.ResourcesRecoveredGeneration != record.Lifecycle.OwnerGeneration || record.PublicRecovery() != nil {
		t.Fatalf("admission: ready=%v resources=%d/%d projection=%+v", record.IsReadyForWork(), record.Lifecycle.ResourcesRecoveredGeneration, record.Lifecycle.OwnerGeneration, record.PublicRecovery())
	}
	// The previous incarnation's owners were settled while its stop proof held.
	settled := false
	for _, seen := range h.resources.seen {
		if seen.RuntimeIncarnation == "incarnation-0" && seen.ProcessesStopped() {
			settled = true
		}
		if seen.RuntimeIncarnation != "incarnation-0" && seen.ProcessesStopped() {
			t.Fatalf("the new runtime was presented as stopped: %+v", seen)
		}
	}
	if !settled {
		t.Fatal("previous runtime owners were never settled under its stop proof")
	}
}

func TestRecoveryFinishAuditsOnlyAppliedCommit(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		name := "applied"
		if conflict {
			name = "lost-cas"
		}
		t.Run(name, func(t *testing.T) {
			h := newRecoveryHarness(t, readyRecoveryRecord(time.Now().UTC()))
			h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = false, true })
			finishing := h.drive(func(r Record) bool {
				return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Stage == recoveryResources
			})
			if finishing.Lifecycle.Recovery == nil || finishing.Lifecycle.Recovery.Stage != recoveryResources {
				t.Fatalf("did not reach recovery finish: %+v", finishing.Lifecycle.Recovery)
			}
			events := &lifecycleEvents{}
			h.controller.SetObserver(events)
			if conflict {
				// Another lifecycle write wins after the worker loaded this revision.
				newer := finishing
				newer.Lifecycle.Revision++
				h.repo.mu.Lock()
				h.repo.records[newer.ID] = newer
				h.repo.mu.Unlock()
			}
			if err := h.controller.recoveryFinish(finishing); err != nil {
				t.Fatal(err)
			}
			got := h.record()
			if got.Lifecycle.Revision != finishing.Lifecycle.Revision+1 || got.IsReadyForWork() != !conflict {
				t.Fatalf("finish stored status=%s ready=%v revision=%d, before=%d", got.Status, got.IsReadyForWork(), got.Lifecycle.Revision, finishing.Lifecycle.Revision)
			}
			wantState, wantSuccesses, wantConflicts := RecoveryCompleted, 1, 0
			if conflict {
				wantState, wantSuccesses, wantConflicts = RecoveryRecovering, 0, 1
			}
			if got.Lifecycle.Recovery == nil || got.Lifecycle.Recovery.State != wantState {
				t.Fatalf("finish stored recovery=%+v, want %s", got.Lifecycle.Recovery, wantState)
			}
			var successes, conflicts int
			for _, event := range events.events {
				switch event.Action {
				case "sandbox_recovered":
					successes++
					if event.SessionID != got.ID || event.Outcome != "ready" {
						t.Fatalf("unexpected success observation: %+v", event)
					}
				case "lifecycle_cas_conflict":
					conflicts++
				}
			}
			if successes != wantSuccesses || conflicts != wantConflicts {
				t.Fatalf("audit: got %d successes and %d conflicts, want %d and %d", successes, conflicts, wantSuccesses, wantConflicts)
			}
		})
	}
}

func TestRecoveryProjectionWhileRecovering(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	record := h.drive(func(r Record) bool {
		return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Stage == recoveryStartWorkspace
	})
	projection := publicRecord(record)
	if projection.Status != StateFailed || projection.ReadyForWork || projection.Recovery == nil || projection.Recovery.State != RecoveryRecovering || projection.Recovery.MaxAttempts != recoveryMaxStarts {
		t.Fatalf("projection=%+v recovery=%+v", projection.Status, projection.Recovery)
	}
	encoded, _ := json.Marshal(projection)
	if !strings.Contains(string(encoded), `"recovery":{"state":"recovering","trigger":"container_stopped","stage":"start_workspace"`) {
		t.Fatalf("json=%s", encoded)
	}
}

// The state the 2026-11-11 incident left: the previous release saved failed
// with the stop proof and no next attempt. A new Manager recovers it.
func TestRecoveryOfTheStateThePreviousReleaseSaved(t *testing.T) {
	now := time.Now().UTC()
	record := readyRecoveryRecord(now)
	stopped := now.Add(-time.Hour)
	record.Status, record.RuntimeReachable, record.CleanupPending = StateFailed, false, true
	record.Failure = "sandbox container stopped; automatic restart is disabled"
	record.Lifecycle.Provision.Step = StepFailed
	record.Lifecycle.RuntimeStoppedAt = &stopped
	record.Lifecycle.NextAttemptAt = nil
	record.Lifecycle.OwnerGeneration, record.Lifecycle.ResourcesRecoveredGeneration = 2696, 2696
	h := newRecoveryHarness(t, record)
	h.start(2697)
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	// Reconcile on a Manager start notifies every session.
	got := h.drive(recovered)
	if !recovered(got) || got.Lifecycle.OwnerGeneration != 2697 || got.Failure != "" || got.CleanupPending || h.runtime.starts != 1 {
		t.Fatalf("status=%s owner=%d failure=%q cleanup=%v starts=%d recovery=%+v", got.Status, got.Lifecycle.OwnerGeneration, got.Failure, got.CleanupPending, h.runtime.starts, got.Lifecycle.Recovery)
	}
}

// A Manager restart between the start and its confirmation continues the
// same attempt and adopts the container its own durable intent started.
func TestRecoveryContinuesAStartWhoseAnswerWasLostAcrossAManagerRestart(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.loseAck = false, true })
	h.drive(func(r Record) bool { return h.runtime.starts == 1 })
	before := h.record()
	if before.Lifecycle.Recovery.Start == nil || before.Lifecycle.Recovery.Starts != 1 || before.Lifecycle.RuntimeStoppedAt != nil || before.ProcessesStopped() {
		t.Fatalf("intent before the start: %+v stop=%v", before.Lifecycle.Recovery, before.Lifecycle.RuntimeStoppedAt)
	}
	deadline := before.Lifecycle.Recovery.Deadline
	h.start(2)
	got := h.drive(recovered)
	if !recovered(got) || h.runtime.starts != 1 || got.Lifecycle.Recovery.Starts != 1 || got.RuntimeIncarnation != "incarnation-1" {
		t.Fatalf("recovery after the lost answer: starts=%d recorded=%d %+v", h.runtime.starts, got.Lifecycle.Recovery.Starts, got.Lifecycle.Recovery)
	}
	if !got.Lifecycle.Recovery.Deadline.Equal(deadline) {
		t.Fatalf("the Manager restart renewed the deadline: %v -> %v", deadline, got.Lifecycle.Recovery.Deadline)
	}
}

func TestRecoveryStopsAfterThreeStartsAndOnlyANewManagerRearmsOnce(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.exitAfterStart = false, true })
	got := h.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery.ReasonCode != RecoveryStartFailed || h.runtime.starts != 3 || got.Lifecycle.RuntimeStoppedAt == nil || got.Lifecycle.NextAttemptAt != nil {
		t.Fatalf("reason=%q starts=%d stop proof=%v next=%v", got.Lifecycle.Recovery.ReasonCode, h.runtime.starts, got.Lifecycle.RuntimeStoppedAt, got.Lifecycle.NextAttemptAt)
	}
	// The same Manager does not start it again.
	_ = h.controller.advance(recoverySession)
	if h.runtime.starts != 3 {
		t.Fatalf("same generation started again: %d", h.runtime.starts)
	}
	// The next Manager gets one new bounded cycle.
	h.start(2)
	_ = h.controller.advance(recoverySession)
	got = h.drive(recoveryState(RecoveryRequired))
	if h.runtime.starts != 6 || got.Lifecycle.Recovery.ReasonCode != RecoveryStartFailed || got.Lifecycle.Recovery.Generation != 2 {
		t.Fatalf("after rearm: starts=%d %+v", h.runtime.starts, got.Lifecycle.Recovery)
	}
	_ = h.controller.advance(recoverySession)
	if h.runtime.starts != 6 {
		t.Fatalf("rearmed twice in one generation: %d", h.runtime.starts)
	}
}

// A workspace that stops again soon after a successful recovery continues
// the same incident's start budget.
func TestRecoveryCountsShortSuccessfulStartsOfOneIncident(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	for round := 1; round <= 3; round++ {
		h.runtime.set(func(r *recoveryRuntime) { r.running = false })
		h.clock = h.clock.Add(time.Minute)
		_ = h.controller.advance(recoverySession) // observe sees it stopped
		got := h.drive(func(r Record) bool { return recovered(r) || recoveryState(RecoveryRequired)(r) })
		if !recovered(got) || got.Lifecycle.Recovery.Starts != round {
			t.Fatalf("round %d: %+v", round, got.Lifecycle.Recovery)
		}
	}
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	h.clock = h.clock.Add(time.Minute)
	_ = h.controller.advance(recoverySession)
	got := h.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery == nil || got.Lifecycle.Recovery.State != RecoveryRequired || got.Lifecycle.Recovery.ReasonCode != RecoveryStartFailed || h.runtime.starts != 3 {
		t.Fatalf("a fourth start of one incident: starts=%d %+v", h.runtime.starts, got.Lifecycle.Recovery)
	}
}

func TestRecoveryRequiredReasons(t *testing.T) {
	for _, test := range []struct {
		name    string
		set     func(*recoveryRuntime)
		reason  string
		starts  int
		stopped bool
	}{
		{"container-missing", func(r *recoveryRuntime) { r.missing = true }, RecoveryContainerMissing, 0, true},
		{"volume-missing", func(r *recoveryRuntime) { r.volumeMissing = true }, RecoveryVolumeMissing, 0, true},
		{"service-container-missing", func(r *recoveryRuntime) { r.serviceMissing = true }, RecoveryServiceContainerMissing, 0, true},
		{"volume-replaced-on-start", func(r *recoveryRuntime) { r.replaceVolumeOnStart = true }, RecoveryVolumeMismatch, 1, true},
		{"process-profile-changed", func(r *recoveryRuntime) {
			profile := *testProcessProfile()
			profile.Digest = strings.Repeat("b", 64)
			r.profile = &profile
		}, RecoveryProfileChanged, 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newRecoveryHarness(t, readyRecoveryRecord(time.Now().UTC()))
			h.runtime.set(func(r *recoveryRuntime) { r.running = false; test.set(r) })
			got := h.drive(recoveryState(RecoveryRequired))
			rec := got.Lifecycle.Recovery
			if rec == nil || rec.State != RecoveryRequired || rec.ReasonCode != test.reason || h.runtime.starts != test.starts {
				t.Fatalf("recovery=%+v starts=%d", rec, h.runtime.starts)
			}
			if got.Status != StateFailed || got.IsReadyForWork() || !got.RecoveryRequired() || got.Lifecycle.NextAttemptAt != nil {
				t.Fatalf("status=%s ready=%v required=%v next=%v", got.Status, got.IsReadyForWork(), got.RecoveryRequired(), got.Lifecycle.NextAttemptAt)
			}
			if h.runtime.running || got.ProcessesStopped() != test.stopped {
				t.Fatalf("running=%v processes stopped=%v", h.runtime.running, got.ProcessesStopped())
			}
			projection := publicRecord(got).Recovery
			if projection == nil || projection.State != RecoveryRequired || projection.ReasonCode != test.reason || projection.RequiredAt == nil || projection.Message == "" {
				t.Fatalf("projection=%+v", projection)
			}
		})
	}
}

// A container that runs again without this recovery having started it is
// no proof that the previous processes ended: nothing is adopted.
func TestRecoveryDoesNotAdoptAContainerItDidNotStart(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	h.drive(func(r Record) bool {
		return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Stage == recoveryInspect
	})
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.incarnation = true, "foreign" })
	got := h.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery.ReasonCode != RecoveryRestartedInPlace || h.runtime.starts != 0 || h.runtime.stops != 0 || got.RuntimeIncarnation != "incarnation-0" {
		t.Fatalf("recovery=%+v starts=%d stops=%d incarnation=%q", got.Lifecycle.Recovery, h.runtime.starts, h.runtime.stops, got.RuntimeIncarnation)
	}
}

// After the start intent is saved, a container that runs while Docker
// reports no start of it is not this attempt's start either.
func TestRecoveryDoesNotAdoptARunningContainerWithoutItsStart(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	h.drive(func(r Record) bool { return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Start != nil })
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.incarnation = true, "foreign" })
	got := h.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery.ReasonCode != RecoveryRestartedInPlace || h.runtime.starts != 0 || got.RuntimeIncarnation != "incarnation-0" || got.IsReadyForWork() {
		t.Fatalf("recovery=%+v starts=%d incarnation=%q", got.Lifecycle.Recovery, h.runtime.starts, got.RuntimeIncarnation)
	}
}

func TestRecoveryLeavesDeletionAndIncompatibilityAlone(t *testing.T) {
	now := time.Now().UTC()
	for _, name := range []string{"pending-delete", "incompatible", "never-ready", "stopped-recovery"} {
		t.Run(name, func(t *testing.T) {
			record := readyRecoveryRecord(now)
			switch name {
			case "pending-delete":
				record.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete", RequestedAt: now}
			case "incompatible":
				record.Status = StateIncompatible
				stopped := now
				record.Lifecycle.Incompatibility = &IncompatibilityLifecycle{Step: StepComplete, StoppedAt: &stopped, WorkspaceStoppedAt: &stopped, DetectedAt: now}
				record.Lifecycle.ResourcesRecoveredGeneration = 1
				record.Lifecycle.NextAttemptAt = nil
			case "never-ready":
				record.FirstReadyAt = nil
			case "stopped-recovery":
				// Automatic recovery stopped for a missing volume earlier; a new
				// Manager does not start it again.
				stopped, required := now.Add(-time.Minute), now.Add(-time.Minute)
				record.Status, record.RuntimeReachable = StateFailed, false
				record.Lifecycle.RuntimeStoppedAt, record.Lifecycle.NextAttemptAt = &stopped, nil
				record.Lifecycle.Recovery = &RecoveryLifecycle{State: RecoveryRequired, Trigger: "container_stopped", Generation: 1, StartedAt: required, Deadline: required.Add(recoveryWindow), ReasonCode: RecoveryVolumeMissing, RequiredAt: &required}
			}
			h := newRecoveryHarness(t, record)
			h.start(2)
			h.runtime.set(func(r *recoveryRuntime) { r.running = false })
			for range 40 {
				if next := h.record().Lifecycle.NextAttemptAt; next != nil && next.After(h.clock) {
					h.clock = *next
				}
				_ = h.controller.advance(recoverySession)
			}
			got := h.record()
			if h.runtime.starts != 0 || h.runtime.serviceStarts != 0 || (got.Lifecycle.Recovery != nil && got.Lifecycle.Recovery.State == RecoveryRecovering) {
				t.Fatalf("started: workspace=%d service=%d recovery=%+v", h.runtime.starts, h.runtime.serviceStarts, got.Lifecycle.Recovery)
			}
		})
	}
}

func TestRecoveryProjectionYieldsToIncompatibility(t *testing.T) {
	now := time.Now().UTC()
	record := readyRecoveryRecord(now)
	record.Status, record.RuntimeReachable = StateFailed, false
	record.Lifecycle.Recovery = requiredRecovery(&RecoveryLifecycle{Trigger: "runtime_changed", Generation: 1, StartedAt: now, Deadline: now},
		RecoveryRestartedInPlace, "the sandbox runtime changed while its container kept running", now)
	record.Failure = record.Lifecycle.Recovery.Message
	if got := publicRecord(record); got.Recovery == nil || got.Recovery.State != RecoveryRequired || got.Recovery.ReasonCode != RecoveryRestartedInPlace {
		t.Fatalf("ordinary failed sandbox lost its recovery verdict: %+v", got.Recovery)
	}

	h := newRecoveryHarness(t, record)
	if err := h.controller.retainIncompatible(record, *appRuntime.RuntimeCompatibility(appRuntime.AgentProtocolV1, "old-contract")); err != nil {
		t.Fatal(err)
	}
	stored := h.record()
	if stored.Lifecycle.Recovery == nil || stored.Lifecycle.Recovery.State != RecoveryRequired {
		t.Fatalf("fixture must retain the old recovery on disk: %+v", stored.Lifecycle.Recovery)
	}
	encoded, err := json.Marshal(publicRecord(stored))
	if err != nil {
		t.Fatal(err)
	}
	var public struct {
		Status          State                      `json:"status"`
		Incompatibility *IncompatibilityProjection `json:"incompatibility"`
		Recovery        json.RawMessage            `json:"recovery"`
		ReadyForWork    *bool                      `json:"ready_for_work"`
	}
	if err := json.Unmarshal(encoded, &public); err != nil {
		t.Fatal(err)
	}
	if public.Recovery != nil {
		t.Fatalf("superseded recovery was published: %s", public.Recovery)
	}
	if public.Status != StateIncompatible || public.Incompatibility == nil || public.Incompatibility.ReasonCode != "unsupported_contract" || public.ReadyForWork == nil || *public.ReadyForWork {
		t.Fatalf("unexpected incompatible projection: %s", encoded)
	}
}

// Docker or Mongo failing during recovery is retried within the deadline;
// the deadline is a visible stop, not a silent endless wait.
func TestRecoveryRetriesTemporaryFailuresUntilItsDeadline(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	h.drive(func(r Record) bool {
		return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Stage == recoveryInspect
	})
	h.runtime.set(func(r *recoveryRuntime) { r.inspectFailure = errors.New("docker daemon unavailable") })
	h.clock = h.clock.Add(time.Minute)
	_ = h.controller.advance(recoverySession)
	mid := h.record()
	if mid.Lifecycle.Recovery.State != RecoveryRecovering || mid.Lifecycle.NextAttemptAt == nil || mid.Lifecycle.Retry.Attempts == 0 {
		t.Fatalf("a temporary failure was not retried: %+v next=%v", mid.Lifecycle.Recovery, mid.Lifecycle.NextAttemptAt)
	}
	if projection := publicRecord(mid).Recovery; projection == nil || projection.NextRetryAt == nil {
		t.Fatalf("projection while retrying: %+v", projection)
	}
	// The Docker daemon comes back: recovery goes on.
	h.runtime.set(func(r *recoveryRuntime) { r.inspectFailure = nil })
	if got := h.drive(recovered); !recovered(got) {
		t.Fatalf("not recovered after the daemon returned: %+v", got.Lifecycle.Recovery)
	}

	h2 := newRecoveryHarness(t, readyRecoveryRecord(now))
	h2.runtime.set(func(r *recoveryRuntime) { r.running = false })
	h2.drive(func(r Record) bool {
		return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.Stage == recoveryInspect
	})
	h2.runtime.set(func(r *recoveryRuntime) { r.inspectFailure = errors.New("docker daemon unavailable") })
	h2.start(2) // a Manager restart meanwhile keeps the deadline
	got := h2.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery.ReasonCode != RecoveryDeadlineExceeded || h2.runtime.starts != 0 || strings.Contains(got.Lifecycle.Recovery.Message, "output") {
		t.Fatalf("deadline: %+v starts=%d", got.Lifecycle.Recovery, h2.runtime.starts)
	}
}

func TestRecoveryStopsOnAnUnconfirmedOutputGrantAndClosesAdmission(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.grants.err = &RecoveryRequiredError{Reason: RecoveryOutputUnconfirmed, Message: "the sandbox output allocation does not match its runtime; automatic recovery stopped"}
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	got := h.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery.ReasonCode != RecoveryOutputUnconfirmed || got.Status != StateFailed || got.IsReadyForWork() || !got.RecoveryRequired() || h.runtime.running {
		t.Fatalf("status=%s ready=%v running=%v recovery=%+v", got.Status, got.IsReadyForWork(), h.runtime.running, got.Lifecycle.Recovery)
	}
	if projection := publicRecord(got).Recovery; projection == nil || projection.ReasonCode != RecoveryOutputUnconfirmed {
		t.Fatalf("projection=%+v", projection)
	}

	// A temporary grant failure (here: the runtime reports that its output
	// storage failed, with a matching allocation) is retried, not a stop,
	// and admission stays closed meanwhile.
	h2 := newRecoveryHarness(t, readyRecoveryRecord(now))
	storage := fmt.Errorf("%w: output_storage_failed", ErrOutputStorageUnavailable)
	h2.grants.err = storage
	h2.runtime.set(func(r *recoveryRuntime) { r.running = false })
	mid := h2.drive(func(r Record) bool { return len(h2.grants.calls) >= 2 })
	if mid.Lifecycle.Recovery.State != RecoveryRecovering || mid.Status == StateReady || mid.IsReadyForWork() {
		t.Fatalf("temporary grant failure: status=%s recovery=%+v", mid.Status, mid.Lifecycle.Recovery)
	}
	if projection := publicRecord(mid).Recovery; projection == nil || projection.RetryReason != "output_storage_unavailable" {
		t.Fatalf("projection while storage fails: %+v", projection)
	}
	h2.grants.err = nil
	if got := h2.drive(recovered); !recovered(got) {
		t.Fatalf("not recovered: %+v", got.Lifecycle.Recovery)
	}

	// Storage that keeps failing runs into the deadline: the verdict and the
	// sandbox's failure say that output cannot be stored.
	h3 := newRecoveryHarness(t, readyRecoveryRecord(now))
	h3.grants.err = storage
	h3.runtime.set(func(r *recoveryRuntime) { r.running = false })
	got = h3.drive(recoveryState(RecoveryRequired))
	if got.Lifecycle.Recovery.ReasonCode != RecoveryDeadlineExceeded || !strings.Contains(got.Lifecycle.Recovery.Message, "cannot store execution output") || got.Failure != got.Lifecycle.Recovery.Message || got.IsReadyForWork() {
		t.Fatalf("deadline with failing storage: failure=%q recovery=%+v", got.Failure, got.Lifecycle.Recovery)
	}
}

// A previously ready Manager restart with running containers stays the
// ordinary observation: nothing is started.
func TestManagerRestartWithRunningContainersStartsNothing(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = true, true })
	h.start(2)
	_ = h.controller.advance(recoverySession)
	got := h.record()
	if got.Status != StateReady || got.Lifecycle.Recovery != nil || h.runtime.starts != 0 || got.RuntimeIncarnation != "incarnation-0" || got.Lifecycle.ResourcesRecoveredGeneration != 2 {
		t.Fatalf("status=%s recovery=%+v starts=%d incarnation=%q resources=%d", got.Status, got.Lifecycle.Recovery, h.runtime.starts, got.RuntimeIncarnation, got.Lifecycle.ResourcesRecoveredGeneration)
	}
}

// A sandbox an earlier release failed because its runtime changed in a
// running container (no stop proof) gets the visible verdict, not a start.
func TestRecoveryGivesAVerdictToAnEarlierInPlaceFailure(t *testing.T) {
	now := time.Now().UTC()
	record := readyRecoveryRecord(now)
	record.Status, record.RuntimeReachable, record.CleanupPending = StateFailed, false, true
	record.Failure = "sandbox runtime identity changed; automatic replacement is disabled"
	record.Lifecycle.Provision.Step = StepFailed
	next := now
	record.Lifecycle.NextAttemptAt = &next
	h := newRecoveryHarness(t, record)
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.incarnation = true, "incarnation-7" })
	h.start(2)
	for range 5 {
		_ = h.controller.advance(recoverySession)
		h.clock = h.clock.Add(time.Minute)
	}
	got := h.record()
	public := got.PublicRecovery()
	if public == nil || public.State != RecoveryRequired || public.ReasonCode != RecoveryRestartedInPlace || public.Trigger != "runtime_changed" || !got.RecoveryRequired() {
		t.Fatalf("recovery=%+v", public)
	}
	if h.runtime.starts != 0 || h.runtime.stops != 0 || got.ProcessesStopped() || got.IsReadyForWork() {
		t.Fatalf("starts=%d stops=%d stopped=%v ready=%v", h.runtime.starts, h.runtime.stops, got.ProcessesStopped(), got.IsReadyForWork())
	}
}

// An earlier release wrote the lifecycle of a recovering sandbox without
// its recovery. Without a stop proof the recovery stops with its reason and
// starts nothing; with one, the stopped container recovers again.
func TestRecoveryErasedByAnEarlierRelease(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-stop-proof", true: "stop-proof"}[stopped], func(t *testing.T) {
			now := time.Now().UTC()
			record := readyRecoveryRecord(now)
			record.Status, record.Failure, record.CleanupPending = StateFailed, recoveringFailure, true
			record.Lifecycle.Provision.Step = StepFailed
			next := now.Add(time.Minute)
			record.Lifecycle.NextAttemptAt = &next
			if stopped {
				record.RuntimeReachable = false
				record.Lifecycle.RuntimeStoppedAt = &now
			} else {
				record.RuntimeIncarnation = "incarnation-1"
				record.Lifecycle.Provision.Spec.Preparation.TargetIncarnation = "incarnation-1"
			}
			h := newRecoveryHarness(t, record)
			h.runtime.set(func(r *recoveryRuntime) {
				r.running, r.serviceRunning = !stopped, true
				if !stopped {
					r.incarnation, r.starts = "incarnation-1", 1
				}
			})
			h.start(2)
			for range 40 {
				got := h.record()
				if recovered(got) {
					break
				}
				if next := got.Lifecycle.NextAttemptAt; next != nil && next.After(h.clock) {
					h.clock = *next
				}
				_ = h.controller.advance(recoverySession)
			}
			got := h.record()
			if stopped {
				if !recovered(got) || h.runtime.starts != 1 {
					t.Fatalf("a stopped container was not recovered: %+v", got.Lifecycle.Recovery)
				}
				return
			}
			public := got.PublicRecovery()
			if public == nil || public.ReasonCode != RecoveryInterrupted || !got.RecoveryRequired() || got.Failure == recoveringFailure || got.IsReadyForWork() {
				t.Fatalf("status=%s failure=%q recovery=%+v", got.Status, got.Failure, public)
			}
			if h.runtime.starts != 1 || h.runtime.stops != 0 || got.Lifecycle.NextAttemptAt != nil {
				t.Fatalf("starts=%d stops=%d next=%v", h.runtime.starts, h.runtime.stops, got.Lifecycle.NextAttemptAt)
			}
		})
	}
}

func stoppedRecoveryIncidentRecord(now time.Time) Record {
	record := readyRecoveryRecord(now)
	stopped := now.Add(-time.Hour)
	record.Status, record.RuntimeReachable, record.CleanupPending = StateFailed, false, true
	record.Failure = "sandbox container stopped; automatic restart is disabled"
	record.Lifecycle.Provision.Step = StepFailed
	record.Lifecycle.RuntimeStoppedAt = &stopped
	record.Lifecycle.NextAttemptAt = nil
	record.Lifecycle.OwnerGeneration, record.Lifecycle.ResourcesRecoveredGeneration = 2696, 2696
	return record
}

// The incident's own state: a sandbox the previous release failed when its
// container stopped, with its stop proof, no next attempt and the previous
// Manager's resource generation. The due scan does not find it; the
// Manager's start recovers it after checking its container, volumes and runtime.
func TestRecoveryOfAnIncidentRecordThroughTheManagerStart(t *testing.T) {
	h := newRecoveryHarness(t, stoppedRecoveryIncidentRecord(time.Now().UTC()))
	_ = h.controller.Close()
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = false, true })
	if due, err := h.repo.ListDueSessionIDs(t.Context(), time.Now().UTC(), LifecycleCursor{}, 10); err != nil || len(due) != 0 {
		t.Fatalf("the due scan finds the incident record: %v %v", due, err)
	}
	c, err := NewController(t.Context(), 2697, h.repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.SetResourceRecovery(h.resources)
	c.SetOutputGrantRecovery(h.grants)
	service, err := NewService(h.repo, h.runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetController(c); err != nil {
		t.Fatal(err)
	}
	c.Start()
	t.Cleanup(func() { _ = c.Close() })
	if err := service.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for !recovered(h.record()) {
		if time.Now().After(deadline) {
			got := h.record()
			t.Fatalf("not recovered through the Manager start: status=%s recovery=%+v retry=%+v", got.Status, got.Lifecycle.Recovery, got.Lifecycle.Retry)
		}
		time.Sleep(20 * time.Millisecond)
	}
	got := h.record()
	if h.runtime.starts != 1 || got.RuntimeIncarnation != "incarnation-1" || got.Lifecycle.OwnerGeneration != 2697 || got.Lifecycle.ResourcesRecoveredGeneration != 2697 || !got.IsReadyForWork() {
		t.Fatalf("starts=%d incarnation=%s owner=%d resources=%d ready=%v", h.runtime.starts, got.RuntimeIncarnation, got.Lifecycle.OwnerGeneration, got.Lifecycle.ResourcesRecoveredGeneration, got.IsReadyForWork())
	}
}

type startupRecoveryBarrierRepo struct {
	*sessionRepo
	held    chan struct{}
	release chan struct{}
}

func (r *startupRecoveryBarrierRepo) SessionByID(ctx context.Context, id string) (Record, error) {
	if id == "startup-blocker" {
		close(r.held)
		select {
		case <-ctx.Done():
			return Record{}, ctx.Err()
		case <-r.release:
		}
	}
	return r.sessionRepo.SessionByID(ctx, id)
}

func TestRecoveryOfAnIncidentRecordWhenTheManagerStartupQueueIsFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRecoveryHarness(t, stoppedRecoveryIncidentRecord(time.Now().UTC()))
		h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = false, true })
		repo := &startupRecoveryBarrierRepo{sessionRepo: h.repo, held: make(chan struct{}), release: make(chan struct{})}
		if due, err := repo.ListDueSessionIDs(t.Context(), time.Now().UTC(), LifecycleCursor{}, 16); err != nil || len(due) != 0 {
			t.Fatalf("the due scan finds the incident record: %v %v", due, err)
		}
		config := ControllerConfig{Workers: 1, QueueItems: 16, ScanPage: 8, ScanEvery: time.Hour}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		c, err := NewController(t.Context(), 2697, repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), config, logger)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetResourceRecovery(h.resources)
		c.SetOutputGrantRecovery(h.grants)
		service, err := NewService(repo, h.runtime, passProvisioner{}, fixedImages("image"))
		if err != nil {
			t.Fatal(err)
		}
		if err := service.SetController(c); err != nil {
			t.Fatal(err)
		}
		c.Start()
		c.Notify("startup-blocker")
		synctest.Wait()
		select {
		case <-repo.held:
		default:
			t.Fatal("the worker did not reach the startup barrier")
		}
		for i := range config.QueueItems {
			c.Notify(fmt.Sprintf("startup-filler-%d", i))
		}
		synctest.Wait()
		if queued := c.queue.Len(); queued != config.QueueItems {
			t.Fatalf("the work queue has %d entries, want %d", queued, config.QueueItems)
		}
		if err := service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		// The pump has handled the startup wakeup while every work slot was
		// occupied. The one-shot notification used to be consumed here.
		if got := h.record(); len(c.notify) != 0 || c.queue.Len() != config.QueueItems || got.Lifecycle.NextAttemptAt != nil || got.Lifecycle.OwnerGeneration != 2696 {
			t.Fatalf("startup barrier: notifications=%d queued=%d next=%v generation=%d", len(c.notify), c.queue.Len(), got.Lifecycle.NextAttemptAt, got.Lifecycle.OwnerGeneration)
		}
		close(repo.release)
		synctest.Wait()
		if got := h.record(); !recovered(got) || !got.IsReadyForWork() || got.Lifecycle.OwnerGeneration != 2697 {
			t.Fatalf("same Manager did not recover the startup record after the queue drained: status=%s recovery=%+v generation=%d", got.Status, got.Lifecycle.Recovery, got.Lifecycle.OwnerGeneration)
		}
	})
}

func TestManagerStartupAdmitsTheEntireInventoryAcrossQueueCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRecoveryHarness(t, stoppedRecoveryIncidentRecord(time.Now().UTC()))
		h.runtime.set(func(r *recoveryRuntime) { r.serviceRunning = true })
		config := ControllerConfig{Workers: 1, QueueItems: 16, ScanPage: 8, ScanEvery: time.Second}
		for i := range config.QueueItems + 3 {
			id := fmt.Sprintf("startup-inventory-%d", i)
			h.repo.records[id] = Record{ID: id, Status: StateFailed, Lifecycle: Lifecycle{OwnerGeneration: 2696}}
		}
		repo := &startupRecoveryBarrierRepo{sessionRepo: h.repo, held: make(chan struct{}), release: make(chan struct{})}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		c, err := NewController(t.Context(), 2697, repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), config, logger)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetResourceRecovery(h.resources)
		c.SetOutputGrantRecovery(h.grants)
		service, err := NewService(repo, h.runtime, passProvisioner{}, fixedImages("image"))
		if err != nil {
			t.Fatal(err)
		}
		if err := service.SetController(c); err != nil {
			t.Fatal(err)
		}
		c.Start()
		c.Notify("startup-blocker")
		synctest.Wait()
		select {
		case <-repo.held:
		default:
			t.Fatal("the worker did not reach the startup barrier")
		}
		if err := service.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if queued := c.queue.Len(); queued != config.QueueItems {
			t.Fatalf("queued inventory prefix = %d, want %d", queued, config.QueueItems)
		}
		close(repo.release)
		synctest.Wait()
		h.repo.mu.Lock()
		for id, record := range h.repo.records {
			if record.Lifecycle.OwnerGeneration != 2697 {
				t.Errorf("same Manager did not visit %s, generation=%d", id, record.Lifecycle.OwnerGeneration)
			}
		}
		h.repo.mu.Unlock()
		// Startup admission can fill the slot needed by a recovery wakeup.
		// Drive the first periodic due scan only after checking the inventory.
		time.Sleep(config.ScanEvery) // advances only the synctest clock
		synctest.Wait()
		if got := h.record(); !recovered(got) || !got.IsReadyForWork() {
			t.Fatalf("incident did not recover: status=%s recovery=%+v", got.Status, got.Lifecycle.Recovery)
		}
	})
}

type startupDueScanBarrierRepo struct {
	*sessionRepo
	scanStarted sync.Once
	held        chan struct{}
	release     chan struct{}
}

func (r *startupDueScanBarrierRepo) ListDueSessionIDs(ctx context.Context, due time.Time, after LifecycleCursor, limit int) ([]DueSession, error) {
	r.scanStarted.Do(func() { close(r.held) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.release:
		return r.sessionRepo.ListDueSessionIDs(ctx, due, after, limit)
	}
}

func TestStartupRecoveryReconcileReturnsWhileTheDueScanIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRecoveryHarness(t, stoppedRecoveryIncidentRecord(time.Now().UTC()))
		h.runtime.set(func(r *recoveryRuntime) { r.serviceRunning = true })
		repo := &startupDueScanBarrierRepo{sessionRepo: h.repo, held: make(chan struct{}), release: make(chan struct{})}
		config := DefaultControllerConfig()
		config.ScanEvery = time.Hour
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		c, err := NewController(t.Context(), 2697, repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), config, logger)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		c.SetResourceRecovery(h.resources)
		c.SetOutputGrantRecovery(h.grants)
		service, err := NewService(repo, h.runtime, passProvisioner{}, fixedImages("image"))
		if err != nil {
			t.Fatal(err)
		}
		if err := service.SetController(c); err != nil {
			t.Fatal(err)
		}
		c.Start()
		synctest.Wait()
		select {
		case <-repo.held:
		default:
			t.Fatal("the pump did not reach the startup scan barrier")
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reconciled := make(chan error, 1)
		go func() { reconciled <- service.Reconcile(ctx) }()
		synctest.Wait()
		select {
		case err := <-reconciled:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("Reconcile waited for the blocked startup scan")
		}
		cancel()
		close(repo.release)
		synctest.Wait()
		if got := h.record(); !recovered(got) || !got.IsReadyForWork() || got.Lifecycle.OwnerGeneration != 2697 {
			t.Fatalf("same Manager did not recover the accepted record after Reconcile was canceled: status=%s recovery=%+v generation=%d", got.Status, got.Lifecycle.Recovery, got.Lifecycle.OwnerGeneration)
		}
	})
}

// Admission opens only after the previous incarnation's owners are settled:
// while their release fails, nothing is started and the sandbox stays closed.
func TestRecoveryWaitsForThePreviousOwnersBeforeItStarts(t *testing.T) {
	now := time.Now().UTC()
	h := newRecoveryHarness(t, readyRecoveryRecord(now))
	h.runtime.set(func(r *recoveryRuntime) { r.running = false })
	h.resources.mu.Lock()
	h.resources.err = errors.New("execution store unavailable")
	h.resources.mu.Unlock()
	for range 8 {
		if next := h.record().Lifecycle.NextAttemptAt; next != nil && next.After(h.clock) {
			h.clock = *next
		}
		_ = h.controller.advance(recoverySession)
	}
	got := h.record()
	if h.runtime.starts != 0 || got.IsReadyForWork() || got.Lifecycle.Recovery == nil || got.Lifecycle.Recovery.State != RecoveryRecovering || got.Lifecycle.Recovery.Stage != recoverySettlePrevious {
		t.Fatalf("starts=%d ready=%v recovery=%+v", h.runtime.starts, got.IsReadyForWork(), got.Lifecycle.Recovery)
	}
	h.resources.mu.Lock()
	h.resources.err = nil
	h.resources.mu.Unlock()
	if got := h.drive(recovered); !recovered(got) || h.runtime.starts != 1 {
		t.Fatalf("after the owners were settled: %+v", got.Lifecycle.Recovery)
	}
}

// The interrupted recovery is recognized by the exact failure a loss saves
// while recovering, and only with every other condition: a failed sandbox
// that was ready, no recovery, no stop proof, no deletion or
// incompatibility. A false verdict would fail messages that were never
// written, so anything else is left to the ordinary observation.
func TestRecoveryInterruptedIsRecognizedOnlyExactly(t *testing.T) {
	now := time.Now().UTC()
	// The writers: every entry into recovering saves the failure the reader
	// matches; once an earlier release erased the recovery and no stop proof
	// is left, the reader recognizes it.
	for _, entry := range []struct {
		name  string
		setup func(*recoveryHarness)
	}{
		{"loss-while-ready", func(h *recoveryHarness) { h.runtime.set(func(r *recoveryRuntime) { r.running = false }) }},
		{"stop-seen-by-the-runtime-agent", func(h *recoveryHarness) {
			h.runtime.set(func(r *recoveryRuntime) { r.openFailure = appRuntime.ErrSandboxContainerStopped })
		}},
		{"rearm-by-a-new-manager", func(h *recoveryHarness) {
			record := h.record()
			record.Status, record.RuntimeReachable = StateFailed, false
			record.Lifecycle.Provision.Step = StepFailed
			record.Lifecycle.RuntimeStoppedAt = &now
			record.Lifecycle.Recovery = requiredRecovery(&RecoveryLifecycle{Trigger: "container_stopped", Generation: 1, StartedAt: now, Deadline: now, Starts: 3}, RecoveryStartFailed, "the sandbox stopped again after each start", now)
			record.Failure = record.Lifecycle.Recovery.Message
			h.repo.mu.Lock()
			h.repo.records[recoverySession] = record
			h.repo.mu.Unlock()
			h.runtime.set(func(r *recoveryRuntime) { r.running = false })
			h.start(2)
		}},
	} {
		t.Run("writer-"+entry.name, func(t *testing.T) {
			writer := newRecoveryHarness(t, readyRecoveryRecord(now))
			entry.setup(writer)
			_ = writer.controller.advance(recoverySession)
			got := writer.record()
			if got.Failure != recoveringFailure || got.Lifecycle.Recovery == nil || got.Lifecycle.Recovery.State != RecoveryRecovering {
				t.Fatalf("the entry saved failure=%q recovery=%+v", got.Failure, got.Lifecycle.Recovery)
			}
			erased := got
			erased.Lifecycle.Recovery, erased.Lifecycle.RuntimeStoppedAt = nil, nil
			if !writer.controller.recoveryInterrupted(erased) {
				t.Fatal("the reader does not recognize what the writer saved")
			}
		})
	}

	interrupted := func() Record {
		r := readyRecoveryRecord(now)
		r.Status, r.Failure, r.RuntimeIncarnation = StateFailed, recoveringFailure, "incarnation-1"
		r.Lifecycle.Provision.Step = StepFailed
		r.Lifecycle.Provision.Spec.Preparation.TargetIncarnation = "incarnation-1" // rebound with the runtime
		return r
	}
	for _, c := range []struct {
		name   string
		mutate func(*Record)
		want   bool
	}{
		{"interrupted", func(*Record) {}, true},
		{"similar-text", func(r *Record) { r.Failure = recoveringFailure + "." }, false},
		{"text-within-another", func(r *Record) { r.Failure = "previous: " + recoveringFailure }, false},
		{"foreign-failure", func(r *Record) { r.Failure = "Docker provisioning failed: timeout" }, false},
		{"ordinary-previous-release-failure", func(r *Record) { r.Failure = "sandbox runtime identity changed; automatic replacement is disabled" }, false},
		{"recovery-present", func(r *Record) {
			r.Lifecycle.Recovery = &RecoveryLifecycle{State: RecoveryRecovering, Trigger: "container_stopped", Stage: recoveryPublishContext}
		}, false},
		{"stop-proof", func(r *Record) { r.Lifecycle.RuntimeStoppedAt = &now }, false},
		{"not-failed", func(r *Record) { r.Status = StateReady }, false},
		{"never-ready", func(r *Record) { r.FirstReadyAt = nil }, false},
		{"pending-delete", func(r *Record) { r.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "delete", RequestedAt: now} }, false},
		{"incompatible", func(r *Record) { r.Lifecycle.Incompatibility = &IncompatibilityLifecycle{} }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			record := interrupted()
			c.mutate(&record)
			h := newRecoveryHarness(t, record)
			if got := h.controller.recoveryInterrupted(record); got != c.want {
				t.Fatalf("recognized=%v, want %v", got, c.want)
			}
		})
	}

	// An ordinary failed sandbox of the previous release with a running,
	// matching runtime stays as it was: no verdict, no start.
	old := interrupted()
	old.Failure = "sandbox container stopped; automatic restart is disabled"
	h := newRecoveryHarness(t, old)
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning, r.incarnation = true, true, "incarnation-1" })
	h.start(2)
	for range 5 {
		_ = h.controller.advance(recoverySession)
		h.clock = h.clock.Add(time.Minute)
	}
	if got := h.record(); got.Lifecycle.Recovery != nil || got.RecoveryRequired() || h.runtime.starts != 0 {
		t.Fatalf("an ordinary failure got a recovery: %+v starts=%d", got.Lifecycle.Recovery, h.runtime.starts)
	}
}

// A required sandbox settles: through the controller's own queue (Start,
// Notify), a runtime restarted in place whose container is then stopped or
// gone, and a required stop whose container is gone, end with the previous
// owners settled under a stop proof and no further observation or write;
// nothing is started.
func TestRequiredRecoverySettlesThroughTheControllerQueue(t *testing.T) {
	for _, c := range []struct {
		name    string
		record  func(Record) Record
		runtime func(*recoveryRuntime)
	}{
		{"in-place-then-stopped", func(r Record) Record { return r }, func(rt *recoveryRuntime) { rt.running = false }},
		{"in-place-then-missing", func(r Record) Record { return r }, func(rt *recoveryRuntime) { rt.missing = true }},
		{"stop-pending-container-missing", func(r Record) Record {
			r.Lifecycle.Recovery.ReasonCode, r.Lifecycle.Recovery.StopPending = RecoveryVolumeMismatch, true
			r.Lifecycle.Recovery.Start = &RecoveryStart{Attempt: 1}
			return r
		}, func(rt *recoveryRuntime) { rt.missing = true }},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now().UTC()
				record := readyRecoveryRecord(now)
				record.Status, record.RuntimeReachable, record.CleanupPending = StateFailed, false, true
				record.Lifecycle.Provision.Step = StepFailed
				record.Lifecycle.ResourcesRecoveredGeneration = 0
				record.Lifecycle.Recovery = requiredRecovery(&RecoveryLifecycle{Trigger: "runtime_changed", Generation: 1, StartedAt: now, Deadline: now.Add(recoveryWindow)},
					RecoveryRestartedInPlace, "the sandbox runtime changed while its container kept running", now)
				record.Failure = record.Lifecycle.Recovery.Message
				record = c.record(record)
				h := newRecoveryHarness(t, record)
				_ = h.controller.Close()
				h.runtime.set(c.runtime)
				controller, err := NewController(t.Context(), 2, h.repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					t.Fatal(err)
				}
				controller.SetResourceRecovery(h.resources)
				controller.SetOutputGrantRecovery(h.grants)
				controller.Start()
				t.Cleanup(func() { _ = controller.Close() })
				controller.Notify(recoverySession)
				deadline := time.Now().Add(10 * time.Second)
				settled := func(r Record) bool {
					return r.Lifecycle.Recovery != nil && r.Lifecycle.Recovery.State == RecoveryRequired && !r.Lifecycle.Recovery.StopPending &&
						r.Lifecycle.RuntimeStoppedAt != nil && r.Lifecycle.ResourcesRecoveredGeneration == 2 && r.Lifecycle.NextAttemptAt == nil
				}
				for !settled(h.record()) {
					if time.Now().After(deadline) {
						got := h.record()
						t.Fatalf("not settled: recovery=%+v stopped=%v resources=%d next=%v", got.Lifecycle.Recovery, got.Lifecycle.RuntimeStoppedAt, got.Lifecycle.ResourcesRecoveredGeneration, got.Lifecycle.NextAttemptAt)
					}
					time.Sleep(10 * time.Millisecond)
				}
				before := h.record()
				var inspects int
				h.runtime.set(func(r *recoveryRuntime) { inspects = r.inspects })
				time.Sleep(1500 * time.Millisecond)
				after := h.record()
				var inspectsAfter, starts int
				h.runtime.set(func(r *recoveryRuntime) { inspectsAfter, starts = r.inspects, r.starts })
				if after.Lifecycle.Revision != before.Lifecycle.Revision || inspectsAfter != inspects {
					t.Fatalf("still working after it settled: revision %d->%d inspects %d->%d", before.Lifecycle.Revision, after.Lifecycle.Revision, inspects, inspectsAfter)
				}
				if starts != 0 || after.Lifecycle.Recovery.ReasonCode != record.Lifecycle.Recovery.ReasonCode || !after.RecoveryRequired() {
					t.Fatalf("starts=%d recovery=%+v", starts, after.Lifecycle.Recovery)
				}
				if after.Lifecycle.Revision-record.Lifecycle.Revision > 6 {
					t.Fatalf("%d writes to settle", after.Lifecycle.Revision-record.Lifecycle.Revision)
				}

				// quiet: notifications from outside (an execution, a session
				// reconciliation) change nothing once it settled.
				quiet := func(c *Controller, what string) {
					t.Helper()
					before := h.record()
					var inspects int
					h.runtime.set(func(r *recoveryRuntime) { inspects = r.inspects })
					for range 5 {
						c.Notify(recoverySession)
						time.Sleep(100 * time.Millisecond)
					}
					time.Sleep(500 * time.Millisecond)
					after := h.record()
					var inspectsAfter, starts int
					h.runtime.set(func(r *recoveryRuntime) { inspectsAfter, starts = r.inspects, r.starts })
					if after.Lifecycle.Revision != before.Lifecycle.Revision || inspectsAfter != inspects || starts != 0 || !settled(after) {
						t.Fatalf("%s: revision %d->%d inspects %d->%d starts %d settled %v", what, before.Lifecycle.Revision, after.Lifecycle.Revision, inspects, inspectsAfter, starts, settled(after))
					}
				}
				quiet(controller, "notified again")

				// A new Manager generation claims it once and settles the owners
				// for itself under the kept stop proof, then stays quiet as well.
				_ = controller.Close()
				next, err := NewController(t.Context(), 3, h.repo, h.runtime, h.runtime, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					t.Fatal(err)
				}
				next.SetResourceRecovery(h.resources)
				next.SetOutputGrantRecovery(h.grants)
				next.Start()
				t.Cleanup(func() { _ = next.Close() })
				next.Notify(recoverySession)
				settled = func(r Record) bool {
					return r.RecoveryRequired() && !r.Lifecycle.Recovery.StopPending && r.Lifecycle.RuntimeStoppedAt != nil &&
						r.Lifecycle.ResourcesRecoveredGeneration == 3 && r.Lifecycle.NextAttemptAt == nil && r.Lifecycle.OwnerGeneration == 3
				}
				deadline = time.Now().Add(10 * time.Second)
				for !settled(h.record()) {
					if time.Now().After(deadline) {
						got := h.record()
						t.Fatalf("new generation did not settle: recovery=%+v resources=%d owner=%d", got.Lifecycle.Recovery, got.Lifecycle.ResourcesRecoveredGeneration, got.Lifecycle.OwnerGeneration)
					}
					time.Sleep(10 * time.Millisecond)
				}
				if got := h.record(); got.Lifecycle.Revision-after.Lifecycle.Revision > 2 || got.Lifecycle.Recovery.ReasonCode != record.Lifecycle.Recovery.ReasonCode {
					t.Fatalf("new generation: %d writes, recovery %+v", got.Lifecycle.Revision-after.Lifecycle.Revision, got.Lifecycle.Recovery)
				}
				quiet(next, "new generation notified again")
			})
		})
	}
}

// A sandbox an earlier release failed without a stop proof and without a
// recovery: the observation that finds its container stopped saves the stop
// proof and begins the recovery in the same step.
func TestEarlierFailureWithAStoppedContainerBeginsRecoveryAtOnce(t *testing.T) {
	now := time.Now().UTC()
	record := readyRecoveryRecord(now)
	record.Status, record.RuntimeReachable, record.CleanupPending = StateFailed, false, true
	record.Failure = "sandbox runtime identity changed; automatic replacement is disabled"
	record.Lifecycle.Provision.Step = StepFailed
	h := newRecoveryHarness(t, record)
	h.runtime.set(func(r *recoveryRuntime) { r.running, r.serviceRunning = false, true })
	h.start(2)
	_ = h.controller.advance(recoverySession)
	got := h.record()
	if got.Lifecycle.Recovery == nil || got.Lifecycle.Recovery.State != RecoveryRecovering || got.Failure != recoveringFailure || got.Lifecycle.RuntimeStoppedAt == nil {
		t.Fatalf("after one observation: failure=%q recovery=%+v stopped=%v", got.Failure, got.Lifecycle.Recovery, got.Lifecycle.RuntimeStoppedAt)
	}
	if got := h.drive(recovered); !recovered(got) || h.runtime.starts != 1 {
		t.Fatalf("not recovered: %+v", got.Lifecycle.Recovery)
	}
}

func TestClassifyRetainedStopsOnBlockedResourcePool(t *testing.T) {
	blocked := &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeNotDispatched, Reason: "resource_pool_parent_stopped", Cause: appRuntime.ErrResourcePoolBlocked}
	for _, service := range []bool{false, true} {
		if reason, message := classifyRetained(fmt.Errorf("start retained workspace: %w", blocked), service); reason != RecoveryStartFailed || !strings.Contains(message, "resource limit") {
			t.Fatalf("service=%v: %q %q", service, reason, message)
		}
	}
	outside := &appRuntime.ProvisioningFault{Outcome: appRuntime.OutcomeRejected, Reason: "resource_pool_sandbox_outside_pool", Cause: appRuntime.ErrSandboxOutsidePool}
	if reason, _ := classifyRetained(outside, false); reason != RecoveryIdentityMismatch {
		t.Fatalf("sandbox outside the pool: %q", reason)
	}
	if reason, _ := classifyRetained(errors.New("temporary"), false); reason != "" {
		t.Fatalf("temporary error stopped recovery: %q", reason)
	}
}
