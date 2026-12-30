package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/projectsetup"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

// This boundary fixture commits the runtime operation before dropping its reply.
// It deliberately keeps durable executions separate from controller state.
type projectRuntime struct {
	fakeRuntime
	mu              sync.Mutex
	executions      map[string]map[string]any
	starts, cancels int
	loseStart       bool
	inputs          projectsetup.Inputs
	resultCode      string
	afterResult     func()
	contextError    error
	openError       error
	contextRevision int64
	contexts        map[int64]string
	guide           string // "" as a runtime that does not return it
	requests        []string
}
type projectBridge struct {
	runtime  *projectRuntime
	expected appRuntime.Sandbox
	reply    map[string]any
	lost     bool
}

func (r *projectRuntime) OpenAgent(_ context.Context, s appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if r.openError != nil {
		return nil, r.openError
	}
	if s.RuntimeIncarnation == "" {
		s.RuntimeIncarnation = "incarnation"
	}
	return &projectBridge{runtime: r, expected: s}, nil
}
func (b *projectBridge) Identity() appRuntime.AgentIdentity {
	return appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "installation", SessionID: b.expected.SessionID, Role: appRuntime.RoleWorkspace, Incarnation: b.expected.RuntimeIncarnation, Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: testProcessProfile()}
}
func (b *projectBridge) Close() error { return nil }
func (b *projectBridge) Send(_ context.Context, request any) error {
	data, _ := json.Marshal(request)
	var m map[string]any
	_ = json.Unmarshal(data, &m)
	r := b.runtime
	r.mu.Lock()
	defer r.mu.Unlock()
	b.reply = map[string]any{"type": m["type"].(string) + ".result", "request_id": m["request_id"]}
	r.requests = append(r.requests, m["type"].(string))
	switch m["type"] {
	case "project.inspect":
		b.reply["inputs"] = r.inputs
	case "execution.start":
		id := m["execution_id"].(string)
		if r.executions[id] == nil {
			r.starts++
			r.executions[id] = map[string]any{"id": id, "status": "running"}
		}
		b.reply["execution"] = r.executions[id]
		if r.loseStart {
			b.lost = true
			r.loseStart = false
		}
	case "execution.subscribe":
		e := r.executions[m["execution_id"].(string)]
		if e == nil {
			b.reply = map[string]any{"type": "error", "code": "execution_not_found"}
		} else {
			copy := map[string]any{}
			for k, v := range e {
				copy[k] = v
			}
			b.reply["execution"] = copy
		}
	case "execution.cancel":
		r.cancels++
		id := m["execution_id"].(string)
		if r.executions[id] == nil {
			r.executions[id] = map[string]any{"id": id}
		}
		r.executions[id]["status"] = "canceled"
		r.executions[id]["output_complete"] = true
	case "project.output":
		b.reply["output"] = "bounded setup output"
	case "project.result":
		if r.afterResult != nil {
			r.afterResult()
		}
		b.reply["inputs"] = r.inputs
		b.reply["reason_code"] = r.resultCode
	case "environment.context":
		if r.contextError != nil {
			return r.contextError
		}
		encoded, _ := json.Marshal(m["context"])
		dto := m["context"].(map[string]any)
		revision := int64(dto["revision"].(float64))
		if revision < r.contextRevision || (r.contexts[revision] != "" && r.contexts[revision] != string(encoded)) {
			return errors.New("stale context")
		}
		r.contextRevision = revision
		r.contexts[revision] = string(encoded)
		if r.guide != "" {
			b.reply["guide"] = r.guide
		}
	}
	return nil
}
func (b *projectBridge) Receive(_ context.Context, d any) error {
	if b.lost {
		return io.ErrUnexpectedEOF
	}
	data, _ := json.Marshal(b.reply)
	return json.Unmarshal(data, d)
}
func projectFixture(t *testing.T) (*Controller, *sessionRepo, *projectRuntime, *time.Time) {
	t.Helper()
	now := time.Now().UTC()
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	deadline := now.Add(projectsetup.AttemptBudget)
	p := projectsetup.Preparation{Deadline: &deadline, StartedAt: &now, Spec: projectsetup.Spec{Mode: "auto"}, State: "pending", Generation: 1}
	record := Record{ID: "project", OwnerID: "owner", Status: StateReady, ContainerID: "retained", RepositoryID: "7", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(), RuntimeIncarnation: "incarnation", RuntimeReachable: true, RuntimeProfile: testProcessProfile(), Lifecycle: NewLifecycle("project", now)}
	record.Lifecycle.OwnerGeneration = 1
	record.Lifecycle.ProjectPreparation = &p
	record.Lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
	record.Lifecycle.Provision.Step = StepObserveReady
	repo.records[record.ID] = record
	rt := &projectRuntime{executions: map[string]map[string]any{}, contexts: map[int64]string{}, inputs: projectsetup.Inputs{Action: "npm_ci", Commit: "committed", WorkingDirectory: "/workspace/repo"}}
	c, err := NewController(context.Background(), 1, repo, rt, rt, passProvisioner{}, fixedImages("image"), DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return now }
	t.Cleanup(func() { _ = c.Close() })
	return c, repo, rt, &now
}
func projectTick(t *testing.T, c *Controller, repo *sessionRepo) Record {
	t.Helper()
	r, e := repo.SessionByID(context.Background(), "project")
	if e != nil {
		t.Fatal(e)
	}
	if e = c.advanceProject(r); e != nil {
		t.Fatal(e)
	}
	r, e = repo.SessionByID(context.Background(), "project")
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestProjectPreparationLostDispatchResponseAndRestartDoNotReplay(t *testing.T) {
	c, repo, rt, now := projectFixture(t)
	rt.loseStart = true
	for range 3 {
		projectTick(t, c, repo)
	} // Durable inputs and exact context precede dispatch.
	record, _ := repo.SessionByID(context.Background(), "project")
	if err := c.advanceProject(record); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("lost dispatch was not exercised", err)
	}
	accepted := record.Lifecycle.ProjectPreparation.Clone()
	if rt.starts != 1 {
		t.Fatal(rt.starts)
	}
	*now = now.Add(10 * time.Second)
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.ExecutionID != accepted.ExecutionID || rt.starts != 1 {
		t.Fatal("restart replayed setup")
	}
	// A successful execution observed within the frozen attempt budget remains
	// successful after an uncertain dispatch acknowledgement.
	rt.executions[accepted.ExecutionID]["status"] = "succeeded"
	rt.executions[accepted.ExecutionID]["output_complete"] = true
	rt.executions[accepted.ExecutionID]["exit_code"] = 0
	rt.executions[accepted.ExecutionID]["finished_at"] = now.Format(time.RFC3339Nano)
	*now = now.Add(time.Second)
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.State != "succeeded" {
		t.Fatal(record.Lifecycle.ProjectPreparation)
	}
	for range 2 {
		record = projectTick(t, c, repo)
	}
	if !record.IsReadyForWork() || rt.starts != 1 {
		t.Fatal("context and success did not gate readiness", record.Lifecycle.ProjectPreparation, rt.starts)
	}
}
func TestProjectPreparationCancelConfirmsExactExecutionAndRetainsWorkspace(t *testing.T) {
	c, repo, rt, _ := projectFixture(t)
	for range 4 {
		projectTick(t, c, repo)
	}
	r, _ := repo.SessionByID(context.Background(), "project")
	p := r.Lifecycle.ProjectPreparation
	p.State = "canceling"
	repo.records[r.ID] = r
	projectTick(t, c, repo)
	r = projectTick(t, c, repo)
	if r.Lifecycle.ProjectPreparation.State != "canceled" || rt.cancels != 1 || r.Status != StateReady || r.ContainerID != "retained" || r.IsReadyForWork() {
		t.Fatal(r, rt.cancels)
	}
}
func TestProjectPreparationDeadlineAndStaleCommitRemainFenced(t *testing.T) {
	c, repo, rt, now := projectFixture(t)
	for range 4 {
		projectTick(t, c, repo)
	}
	old, _ := repo.SessionByID(context.Background(), "project")
	*now = old.Lifecycle.ProjectPreparation.Deadline.Add(time.Second)
	projectTick(t, c, repo)
	r := projectTick(t, c, repo)
	if r.Lifecycle.ProjectPreparation.ReasonCode != "setup_deadline_exceeded" || rt.cancels != 0 {
		t.Fatal(r.Lifecycle.ProjectPreparation, rt.cancels)
	}
	before := r.Lifecycle.Revision
	stale := old.Lifecycle.ProjectPreparation.Clone()
	stale.State = "succeeded"
	if e := c.saveProject(old, stale, 0); e != nil {
		t.Fatal(e)
	}
	r, _ = repo.SessionByID(context.Background(), "project")
	if r.Lifecycle.Revision != before || r.Lifecycle.ProjectPreparation.State != "failed" {
		t.Fatal("late result overwrote current lifecycle")
	}
	// Existing Sandbox have no preparation intent; reconciliation must not install.
	r.Lifecycle.ProjectPreparation = nil
	repo.records[r.ID] = r
	if e := c.advanceProject(r); e != nil || rt.starts != 1 {
		t.Fatal("existing workspace changed", e, rt.starts)
	}
}

func TestProjectPreparationDeleteWinsOverLateSuccessfulResult(t *testing.T) {
	c, repo, rt, _ := projectFixture(t)
	for range 4 {
		projectTick(t, c, repo)
	}
	r, _ := repo.SessionByID(context.Background(), "project")
	id := r.Lifecycle.ProjectPreparation.ExecutionID
	rt.executions[id]["status"] = "succeeded"
	rt.executions[id]["output_complete"] = true
	rt.executions[id]["exit_code"] = 0
	rt.afterResult = func() {
		repo.mu.Lock()
		defer repo.mu.Unlock()
		current := repo.records["project"]
		current.Lifecycle.Revision++
		current.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "user-delete", Force: true}
		repo.records["project"] = current
	}
	if err := c.advanceProject(r); err != nil {
		t.Fatal(err)
	}
	current, _ := repo.SessionByID(context.Background(), "project")
	if current.IsReadyForWork() || current.Lifecycle.ProjectPreparation.State == "succeeded" || current.Lifecycle.PendingDelete == nil {
		t.Fatal("late setup resurrected user deletion", current)
	}
}

func TestCreateRequestsAutomaticRootPreparationAndRetryKeepsAcceptedIdentity(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repo)
	rt := &fakeRuntime{repository: repo}
	service, err := NewService(repo, rt, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	controller, _ := service.lifecycleController()
	t.Cleanup(func() { _ = controller.Close() })
	req := CreateRequest{OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab"}, IdempotencyKey: "accepted-project", ProfileID: "default", ProfileRevision: 1}
	first, err := service.Create(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	repeat, err := service.Create(t.Context(), req)
	if err != nil || repeat.ID != first.ID || repeat.ProjectPreparation.Spec.Mode != "auto" || repeat.ProjectPreparation.State != "pending" {
		t.Fatal("automatic preparation or accepted identity changed", repeat, err)
	}
}

func TestProjectContextPublicationCannotBypassAttemptDeadline(t *testing.T) {
	c, repo, rt, now := projectFixture(t)
	for range 2 {
		projectTick(t, c, repo)
	}
	rt.contextError = errors.New("context unavailable")
	record, _ := repo.SessionByID(t.Context(), "project")
	if err := c.advanceProject(record); err == nil {
		t.Fatal("context failure was not exercised")
	}
	*now = record.Lifecycle.ProjectPreparation.Deadline.Add(time.Second)
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.State != "failed" || record.Lifecycle.ProjectPreparation.ReasonCode != "setup_deadline_exceeded" || rt.starts != 0 {
		t.Fatal("pre-dispatch context retry exceeded budget", record.Lifecycle.ProjectPreparation, rt.starts)
	}
}

func TestForceCreationCancelBypassesUnresponsivePreparationRPC(t *testing.T) {
	c, repo, rt, _ := projectFixture(t)
	for range 4 {
		projectTick(t, c, repo)
	}
	record, _ := repo.SessionByID(t.Context(), "project")
	record.Lifecycle.Delete = &DeleteLifecycle{OperationID: "cancel-project", Force: true, Step: StepDeleteResources}
	repo.records[record.ID] = record
	c.SetFacade(&Service{repository: repo, runtime: rt})
	rt.openError = errors.New("unresponsive runtime")
	if err := c.advanceDelete(record); err != nil {
		t.Fatal(err)
	}
	if rt.deletes != 1 || len(rt.deletedSandboxes) != 1 || rt.deletedSandboxes[0].SessionID != record.ID || rt.deletedSandboxes[0].ContainerID != record.ContainerID {
		t.Fatal("force cancel did not delete exactly the owned workspace", rt.deletedSandboxes)
	}
}

func TestProjectCancelBeforeDispatchPersistsFenceBeforeCompletion(t *testing.T) {
	c, repo, rt, _ := projectFixture(t)
	for range 3 {
		projectTick(t, c, repo)
	}
	record, _ := repo.SessionByID(context.Background(), "project")
	id := record.Lifecycle.ProjectPreparation.ExecutionID
	record.Lifecycle.ProjectPreparation.State = "canceling"
	repo.records[record.ID] = record
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.State != "canceling" || rt.cancels != 1 || rt.starts != 0 {
		t.Fatal("cancellation was published before its durable runtime fence", record, rt.cancels)
	}
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.State != "canceled" {
		t.Fatal(record)
	}
	if rt.executions[id]["status"] != "canceled" {
		t.Fatal("late dispatch has no durable cancellation identity")
	}
}

func TestNoRepositoryContextPublicationHasFiniteDeadline(t *testing.T) {
	c, repo, rt, now := projectFixture(t)
	record, _ := repo.SessionByID(t.Context(), "project")
	record.RepositoryID = ""
	record.Lifecycle.ProjectPreparation = &projectsetup.Preparation{Spec: projectsetup.Spec{Mode: "none"}, State: "not_configured", Generation: 1}
	repo.records[record.ID] = record
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.Deadline == nil {
		t.Fatal("context has no attempt budget")
	}
	rt.contextError = errors.New("context unavailable")
	projectTick(t, c, repo)
	*now = record.Lifecycle.ProjectPreparation.Deadline.Add(time.Second)
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.State != "failed" || record.IsReadyForWork() || rt.starts != 0 {
		t.Fatal(record.Lifecycle.ProjectPreparation, rt.starts)
	}
}

func TestCreationProjectionUsesPreparationAndDeletionPrecedence(t *testing.T) {
	c, repo, _, _ := projectFixture(t)
	record, _ := repo.SessionByID(t.Context(), "project")
	if p := publicRecord(record).Provisioning; p.Stage != "project_preparation" || p.State != "running" || p.InitialTerminalReady {
		t.Fatal(p)
	}
	record.Lifecycle.ProjectPreparation.State = "succeeded"
	if p := publicRecord(record).Provisioning; p.Stage != "finishing_setup" || p.State != "running" {
		t.Fatal(p)
	}
	record.Lifecycle.ProjectPreparation.State = "failed"
	record.Lifecycle.ProjectPreparation.Message = "The selected environment does not provide npm."
	if p := publicRecord(record).Provisioning; p.State != "failed" || p.Message == "" || p.InitialTerminalReady {
		t.Fatal(p)
	}
	record.Lifecycle.PendingDelete = &DeleteIntent{OperationID: "cancel", Force: true}
	if p := publicRecord(record).Provisioning; p.Stage != "canceling" || p.State != "running" || p.InitialTerminalReady {
		t.Fatal(p)
	}
	record.Lifecycle.PendingDelete = nil
	record.Lifecycle.ProjectPreparation.State = "not_applicable"
	record.Lifecycle.ProjectPreparation.ContextConfirmed = true
	record.Lifecycle.ProjectPreparation.FeatureAvailable = true
	if p := publicRecord(record).Provisioning; p.Stage != "ready" || p.State != "ready" || !p.InitialTerminalReady {
		t.Fatal(p)
	}
	_ = c
}

func TestProjectDeadlinePublishesFailureDespiteUnresponsiveRuntime(t *testing.T) {
	c, repo, rt, now := projectFixture(t)
	for range 4 {
		projectTick(t, c, repo)
	}
	record, _ := repo.SessionByID(t.Context(), "project")
	rt.openError = errors.New("runtime unreachable")
	*now = record.Lifecycle.ProjectPreparation.Deadline.Add(time.Second)
	record = projectTick(t, c, repo)
	if record.Lifecycle.ProjectPreparation.State != "failed" || record.Lifecycle.ProjectPreparation.ReasonCode != "setup_deadline_exceeded" || record.IsReadyForWork() {
		t.Fatal("unreachable runtime hid deadline failure", record.Lifecycle.ProjectPreparation)
	}
}
