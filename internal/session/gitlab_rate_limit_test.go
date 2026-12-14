package session

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
)

type gitLabLimitedPlanner struct {
	passProvisioner
	remaining int
	delay     time.Duration
	calls     int
}

func (p *gitLabLimitedPlanner) MaterializeWorkspace(context.Context, Record, PreparationPlan) (MaterializedWorkspace, error) {
	return MaterializedWorkspace{}, nil
}

func (p *gitLabLimitedPlanner) BuildPreparationPlan(context.Context, Record) (PreparationPlan, error) {
	p.calls++
	if p.calls <= p.remaining {
		return PreparationPlan{}, &appRuntime.ProvisioningFault{
			Outcome: appRuntime.OutcomeNotDispatched, Reason: appRuntime.GitLabRateLimitedReason, RetryAfter: p.delay,
		}
	}
	return PreparationPlan{RepositoryPath: "group/project"}, nil
}

func gitLabProvisioningFixture(t *testing.T, planner *gitLabLimitedPlanner) (*Controller, *fakeRuntime, *time.Time, Record) {
	t.Helper()
	now := time.Now().UTC()
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	runtime := &fakeRuntime{}
	record := Record{
		ID: "gitlab-test", OwnerID: "owner", Status: StateProvisioning, SandboxImage: "image",
		Environment: &environment.Resolution{WorkspaceImage: "image"}, Lifecycle: NewLifecycle("gitlab-test", now),
	}
	if outcome, err := repo.InsertSessionIntent(t.Context(), record, 0); err != nil || outcome != LifecycleApplied {
		t.Fatalf("insert = %s, %v", outcome, err)
	}
	controller, err := NewController(t.Context(), 1, repo, runtime, runtime, planner, fixedImages("image"),
		DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = controller.Close() })
	controller.now = func() time.Time { return now }
	return controller, runtime, &now, record
}

func TestProvisioningWaitsOnGitLabCooldownThenReachesReady(t *testing.T) {
	planner := &gitLabLimitedPlanner{remaining: 4, delay: 45 * time.Second}
	c, runtime, now, record := gitLabProvisioningFixture(t, planner)
	for attempt := 1; attempt <= planner.remaining; attempt++ {
		waiting, err := c.DriveAccepted(t.Context(), record.ID)
		projection := provisioningProjection(waiting)
		if err != nil || waiting.Status != StateProvisioning || projection == nil || projection.State != "retry_wait" ||
			projection.ReasonCode != appRuntime.GitLabRateLimitedReason || projection.Message != gitLabRateLimitWaitMessage ||
			projection.NextRetryAt == nil || !projection.NextRetryAt.Equal(now.Add(planner.delay)) {
			t.Fatalf("attempt %d: state=%s projection=%+v error=%v", attempt, waiting.Status, projection, err)
		}
		if waiting.Lifecycle.Provision.DispatchAttempts != 0 || waiting.Lifecycle.Retry.Attempts != 0 || runtime.creates != 0 {
			t.Fatalf("cooldown spent a provisioning attempt: %+v", waiting.Lifecycle)
		}
		*now = projection.NextRetryAt.Add(-time.Millisecond)
		if _, err := c.DriveAccepted(t.Context(), record.ID); err != nil || planner.calls != attempt {
			t.Fatalf("retried before cooldown: calls=%d error=%v", planner.calls, err)
		}
		*now = *projection.NextRetryAt
	}
	ready, err := c.DriveAccepted(t.Context(), record.ID)
	if err != nil || ready.Status != StateReady || ready.RepositoryPath != "group/project" ||
		runtime.creates != 1 || planner.calls != planner.remaining+1 {
		t.Fatalf("after GitLab cooldown: status=%s repository=%q creates=%d calls=%d error=%v",
			ready.Status, ready.RepositoryPath, runtime.creates, planner.calls, err)
	}
}

func TestProvisioningFailsWhenGitLabCooldownExceedsRemainingDeadline(t *testing.T) {
	planner := &gitLabLimitedPlanner{remaining: 1, delay: 60 * time.Second}
	c, runtime, now, record := gitLabProvisioningFixture(t, planner)
	*now = record.Lifecycle.Provision.Deadline.Add(-30 * time.Second)
	failed, err := c.DriveAccepted(t.Context(), record.ID)
	projection := provisioningProjection(failed)
	if err != nil || failed.Status != StateFailed || projection == nil || projection.NextRetryAt != nil ||
		projection.ReasonCode != appRuntime.GitLabRateLimitExhaustedReason || projection.Message != GitLabRateLimitFailureMessage ||
		runtime.creates != 0 || planner.calls != 1 {
		t.Fatalf("state=%s projection=%+v creates=%d calls=%d error=%v",
			failed.Status, projection, runtime.creates, planner.calls, err)
	}
}

func TestProvisioningReportsGitLabExhaustionWhenItsScheduledWaitOutlivesDeadline(t *testing.T) {
	planner := &gitLabLimitedPlanner{remaining: 1, delay: time.Minute}
	c, runtime, now, record := gitLabProvisioningFixture(t, planner)
	waiting, err := c.DriveAccepted(t.Context(), record.ID)
	if err != nil || waiting.Lifecycle.Retry.Reason != appRuntime.GitLabRateLimitedReason {
		t.Fatalf("schedule GitLab retry: status=%s error=%v", waiting.Status, err)
	}
	*now = record.Lifecycle.Provision.Deadline
	failed, err := c.DriveAccepted(t.Context(), record.ID)
	projection := provisioningProjection(failed)
	if err != nil || failed.Status != StateFailed || projection == nil ||
		projection.ReasonCode != appRuntime.GitLabRateLimitExhaustedReason || projection.Message != GitLabRateLimitFailureMessage ||
		planner.calls != 1 || runtime.creates != 0 {
		t.Fatalf("expired GitLab wait: status=%s projection=%+v calls=%d creates=%d error=%v",
			failed.Status, projection, planner.calls, runtime.creates, err)
	}
}
