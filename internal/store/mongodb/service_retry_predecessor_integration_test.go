//go:build integration

package mongodb

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/koltsovdev/pandbox/internal/environment"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// predecessorServiceStep is FrozenServiceStep of the release before the
// typed start outcome (c17b628b lifecycle.go:112-121).
type predecessorServiceStep struct {
	ID                string    `bson:"id"`
	ContainerID       string    `bson:"container_id,omitempty"`
	ImageMaterialized bool      `bson:"image_materialized,omitempty"`
	VolumeConfirmed   bool      `bson:"volume_confirmed,omitempty"`
	Ready             bool      `bson:"ready,omitempty"`
	Health            string    `bson:"health,omitempty"`
	HealthFailures    int       `bson:"health_failures,omitempty"`
	ObservedAt        time.Time `bson:"observed_at,omitempty"`
}

// retryRuntime is the Engine of one MongoDB service whose recorded container
// exited and is not ready.
type retryRuntime struct {
	appRuntime.ProvisioningRuntime
	appRuntime.SandboxRuntime
	appRuntime.ServiceResourceRuntime
	workspace       appRuntime.Sandbox
	current         string
	created, pulled int
	probed, removed []string
	observed        []string
}

func (r *retryRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return r.workspace, nil
}

func (r *retryRuntime) EnsureImage(context.Context, string, string) (string, error) {
	r.pulled++
	return "sha256:fixture", nil
}

func (r *retryRuntime) ServiceInstanceReady(_ context.Context, spec appRuntime.ServiceResourceSpec) (bool, error) {
	r.probed = append(r.probed, spec.ContainerID)
	return false, nil
}

func (r *retryRuntime) DeleteServiceContainer(_ context.Context, spec appRuntime.ServiceResourceSpec) error {
	if spec.ContainerID != "" && spec.ContainerID == r.current {
		r.removed, r.current = append(r.removed, spec.ContainerID), ""
	}
	return nil
}

func (r *retryRuntime) EnsureServiceVolume(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed}, nil
}

func (r *retryRuntime) EnsureServiceContainer(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	if r.current == "" {
		r.created++
		r.current = fmt.Sprintf("mongo-%d", r.created+1)
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, Sandbox: appRuntime.Sandbox{ContainerID: r.current}}, nil
}

func (r *retryRuntime) ObserveServiceStart(_ context.Context, spec appRuntime.ServiceResourceSpec) (appRuntime.ServiceStart, error) {
	r.observed = append(r.observed, spec.ContainerID)
	return appRuntime.ServiceStart{Ready: true, ObservedAt: time.Now().UTC()}, nil
}

func (r *retryRuntime) ObserveServiceReady(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed}, nil
}

// predecessorWrite replaces the whole lifecycle the way the predecessor's
// CommitSessionLifecycle does ("lifecycle": patch.Lifecycle), with the
// service steps decoded through the predecessor's shape. Nothing else of the
// lifecycle differs between the two releases. change is the predecessor's
// own edit, as its Retry.
func predecessorWrite(t *testing.T, store *Store, ctx context.Context, id string, generation int64, change func(*session.Lifecycle, []predecessorServiceStep)) {
	t.Helper()
	var stored struct {
		Lifecycle bson.Raw `bson:"lifecycle"`
	}
	if err := store.database.Collection(SessionsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&stored); err != nil {
		t.Fatal(err)
	}
	var lifecycle session.Lifecycle
	var shaped struct {
		Provision struct {
			Spec struct {
				ServiceSteps []predecessorServiceStep `bson:"service_steps"`
			} `bson:"spec"`
		} `bson:"provision"`
	}
	if err := bson.Unmarshal(stored.Lifecycle, &lifecycle); err != nil {
		t.Fatal(err)
	}
	if err := bson.Unmarshal(stored.Lifecycle, &shaped); err != nil {
		t.Fatal(err)
	}
	steps := shaped.Provision.Spec.ServiceSteps
	change(&lifecycle, steps)
	lifecycle.Provision.Spec.ServiceSteps = nil
	for _, step := range steps {
		lifecycle.Provision.Spec.ServiceSteps = append(lifecycle.Provision.Spec.ServiceSteps, session.FrozenServiceStep{ID: step.ID, ContainerID: step.ContainerID,
			ImageMaterialized: step.ImageMaterialized, VolumeConfirmed: step.VolumeConfirmed, Ready: step.Ready, Health: step.Health, HealthFailures: step.HealthFailures, ObservedAt: step.ObservedAt})
	}
	revision := lifecycle.Revision
	lifecycle.Revision, lifecycle.OwnerGeneration = revision+1, generation
	result, err := store.database.Collection(SessionsCollection).UpdateOne(ctx, bson.M{"_id": id, "lifecycle.revision": revision},
		bson.M{"$set": bson.M{"lifecycle": lifecycle, "updated_at": time.Now().UTC()}})
	if err != nil || result.MatchedCount != 1 {
		t.Fatalf("predecessor write: %+v %v", result, err)
	}
}

// storedServiceStep is the raw stored step, as any release reads it.
func storedServiceStep(t *testing.T, store *Store, ctx context.Context, id string) bson.Raw {
	t.Helper()
	var stored bson.Raw
	if err := store.database.Collection(SessionsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&stored); err != nil {
		t.Fatal(err)
	}
	steps, err := stored.LookupErr("lifecycle", "provision", "spec", "service_steps")
	if err != nil {
		t.Fatal(err)
	}
	values, err := steps.Array().Values()
	if err != nil || len(values) != 1 {
		t.Fatalf("stored service steps: %d %v", len(values), err)
	}
	return values[0].Document()
}

// Predecessor BSON round-trip and current-runtime Retry. The candidate
// stores a MongoDB that exited at start, with its start_failure; a settled
// step holds no start_retry_at or started_at, so those are absent before and
// after. The predecessor's whole-lifecycle write drops start_failure and
// keeps health and container_id. The candidate then shows that service degraded (or
// recovering) without an invented exit code or time, and its Retry - the
// current one, or the one the predecessor's API already wrote - goes through
// the current controller to the runtime: the recorded container is checked,
// removed by its ID, replaced, and the service becomes ready in the open
// sandbox. This is not a rollback of a running Manager.
func TestServicePredecessorBSONRoundTripAndCurrentRuntimeRetry(t *testing.T) {
	store, ctx, _ := catalogIntegrationStore(t)
	for _, oldRetry := range []bool{false, true} {
		name := map[bool]string{false: "untouched", true: "after-the-old-retry"}[oldRetry]
		t.Run(name, func(t *testing.T) {
			id := "service-retry-predecessor-" + name
			now := time.Now().UTC().Truncate(time.Millisecond)
			mongo := environment.Service{ID: "mongo", Version: "8.0.29", Image: "docker.io/library/mongo@sha256:" + strings.Repeat("1", 64), PlatformDigest: "sha256:fixture", MongoMode: "standalone"}
			resolution := environment.Resolution{WorkspaceImage: "sha256:fixture", Platform: "linux/amd64", Services: []environment.Service{mongo}}
			exit := 1
			record := session.Record{ID: id, OwnerID: "owner", IdempotencyKey: id, RequestFingerprint: strings.Repeat("a", 64), LaunchMode: session.LaunchInteractive,
				Capabilities: []string{}, SandboxImage: "sha256:fixture", Status: session.StateReady, ContainerID: "workspace-1", Environment: &resolution,
				Lifecycle: session.NewLifecycle(id, now), CreatedAt: now, UpdatedAt: now}
			record.Lifecycle.Provision.Step = session.StepComplete
			record.Lifecycle.Provision.Spec = session.FrozenProvisionSpec{Version: 1, BaseImage: "sha256:fixture", Fingerprint: strings.Repeat("b", 64), Environment: &resolution, Tools: []session.Tool{},
				ServiceSteps: []session.FrozenServiceStep{{ID: "mongo", ContainerID: "mongo-1", ImageMaterialized: true, VolumeConfirmed: true, Health: "degraded", HealthFailures: 3, ObservedAt: now,
					StartFailure: &session.ServiceStartFailure{Stage: session.ServiceExited, ReasonCode: "service_exited", ExitCode: &exit, Message: "MongoDB 8.0.29 exited during startup with code 1", At: now}}}}
			if _, outcome, err := store.InsertSessionIntentRecord(ctx, record, 0); err != nil || outcome != session.LifecycleApplied {
				t.Fatalf("insert: %v %v", outcome, err)
			}
			if raw := storedServiceStep(t, store, ctx, id); raw.Lookup("start_failure").Type == 0 {
				t.Fatalf("the candidate did not store its detail: %s", raw)
			}

			// The predecessor observes the sandbox; with oldRetry its API
			// also took the owner's Retry.
			predecessorWrite(t, store, ctx, id, 2, func(lifecycle *session.Lifecycle, steps []predecessorServiceStep) {
				due := time.Now().UTC().Add(-time.Second)
				lifecycle.NextAttemptAt = &due
				if oldRetry {
					steps[0].Health, steps[0].HealthFailures = "recovering", 0
					lifecycle.Retry = session.RetryState{}
				}
			})
			raw := storedServiceStep(t, store, ctx, id)
			for _, dropped := range []string{"start_failure", "start_retry_at", "started_at"} {
				if _, err := raw.LookupErr(dropped); err == nil {
					t.Fatalf("the predecessor kept %s: %s", dropped, raw)
				}
			}
			wantHealth := map[bool]string{false: "degraded", true: "recovering"}[oldRetry]
			if raw.Lookup("health").StringValue() != wantHealth || raw.Lookup("container_id").StringValue() != "mongo-1" {
				t.Fatalf("the predecessor lost health or container_id: %s", raw)
			}

			runtime := &retryRuntime{current: "mongo-1", workspace: appRuntime.Sandbox{ContainerID: "workspace-1", SessionID: id, Role: appRuntime.RoleWorkspace,
				OperationID: record.Lifecycle.Provision.OperationID, SpecFingerprint: record.Lifecycle.Provision.Spec.Fingerprint, ImageID: "sha256:fixture", Running: true,
				RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest()}}
			controller, err := session.NewController(ctx, 3, store, runtime, runtime, noDispatchRecoveryProvisioner{}, noDispatchRecoveryImages{}, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer controller.Close()
			service, err := session.NewService(store, runtime, noDispatchRecoveryProvisioner{}, noDispatchRecoveryImages{})
			if err != nil {
				t.Fatal(err)
			}
			if err := service.SetController(controller); err != nil {
				t.Fatal(err)
			}
			projected := func() session.ServiceProjection {
				t.Helper()
				records, err := service.List(ctx, "owner")
				if err != nil {
					t.Fatal(err)
				}
				for _, listed := range records {
					if listed.ID == id && len(listed.Services) == 1 {
						return listed.Services[0]
					}
				}
				t.Fatalf("%s is not listed with its service", id)
				return session.ServiceProjection{}
			}
			if shown := projected(); shown.State != wantHealth || shown.StartFailure != nil {
				t.Fatalf("the candidate shows %+v", shown)
			}

			if !oldRetry {
				// The candidate claims the sandbox; its observation does not
				// touch a degraded service. Then the owner retries.
				if claimed, err := controller.DriveAccepted(ctx, id); err != nil || claimed.Status != session.StateReady {
					t.Fatalf("claim: %s %v", claimed.Status, err)
				}
				if len(runtime.probed)+len(runtime.removed)+runtime.created+runtime.pulled != 0 {
					t.Fatalf("a degraded service was touched without a retry: %+v", runtime)
				}
				if _, err := service.RetryService(ctx, "owner", id, "mongo"); err != nil {
					t.Fatal(err)
				}
				if shown := projected(); shown.State != "recovering" {
					t.Fatalf("after the retry the candidate shows %+v", shown)
				}
			}
			driven, err := controller.DriveAccepted(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			current, err := store.SessionByID(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			step := current.Lifecycle.Provision.Spec.ServiceSteps[0]
			if driven.Status != session.StateReady || current.Status != session.StateReady || !step.Ready || step.Health != "ready" || step.ContainerID != "mongo-2" || step.StartedAt == nil || step.StartFailure != nil {
				t.Fatalf("status=%s stored step %+v", current.Status, step)
			}
			if strings.Join(runtime.probed, ",") != "mongo-1" || strings.Join(runtime.removed, ",") != "mongo-1" || runtime.created != 1 || runtime.pulled != 1 || strings.Join(runtime.observed, ",") != "mongo-2" {
				t.Fatalf("runtime: probed=%q removed=%q created=%d pulled=%d observed=%q", runtime.probed, runtime.removed, runtime.created, runtime.pulled, runtime.observed)
			}
			if shown := projected(); shown.State != "ready" || shown.StartFailure != nil {
				t.Fatalf("after the retry the candidate shows %+v", shown)
			}
		})
	}
}
