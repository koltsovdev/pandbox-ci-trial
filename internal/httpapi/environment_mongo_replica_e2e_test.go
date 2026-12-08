//go:build e2e

package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/moby/moby/client"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	dockerRuntime "github.com/koltsovdev/pandbox/internal/runtime/docker"
	"github.com/koltsovdev/pandbox/internal/store/mongodb"
)

// currentMongoReplicaVersion is the newest MongoDB release line that starts on
// every CI host; its image ships only mongosh. The required replica-set
// scenario runs on it (1326 D13). MongoDB 8.x exits at startup on Linux
// 6.19 through 7.0.13 (SERVER-121912, SERVER-125742), which CI hosts run.
const currentMongoReplicaVersion = "7.0.45"

const (
	replicaRestartBudget = time.Minute
	replicaReadyInterval = time.Second
)

// replicaSetFixture owns the infrastructure the replica-set scenario drives
// directly: the Docker engine restarts the service container, the production
// runtime observes its readiness and the store names the Sandbox's service.
type replicaSetFixture struct {
	engine  *client.Client
	runtime *dockerRuntime.Runtime
	store   *mongodb.Store
}

// restartReady restarts the Sandbox's Mongo container with its set already
// initiated and waits until the production readiness check, the same one
// service observation runs, reports the member ready again.
func (f replicaSetFixture) restartReady(t *testing.T, ctx context.Context, sessionID string) {
	t.Helper()
	spec := f.serviceSpec(t, ctx, sessionID)
	if _, err := f.engine.ContainerRestart(ctx, "pandbox-"+sessionID+"-mongo", client.ContainerRestartOptions{}); err != nil {
		t.Fatal(err)
	}
	f.awaitReady(t, ctx, spec)
}

func (f replicaSetFixture) serviceSpec(t *testing.T, ctx context.Context, sessionID string) appRuntime.ServiceResourceSpec {
	t.Helper()
	record, err := f.store.SessionByID(ctx, sessionID)
	if err != nil || record.Environment == nil || len(record.Environment.Services) != 1 {
		t.Fatalf("replica-set Sandbox record: %+v %v", record.Environment, err)
	}
	return appRuntime.ServiceResourceSpec{SessionID: record.ID, OperationID: record.Lifecycle.Provision.OperationID, SpecFingerprint: record.Lifecycle.Provision.Spec.Fingerprint, Manifest: record.Environment.Services[0]}
}

// awaitReady observes readiness until it is confirmed or the restart budget
// ends, then reports the production diagnosis.
func (f replicaSetFixture) awaitReady(t *testing.T, ctx context.Context, spec appRuntime.ServiceResourceSpec) {
	t.Helper()
	deadline := time.Now().Add(replicaRestartBudget)
	for {
		observed, observeErr := f.runtime.ObserveServiceReady(ctx, spec)
		if observeErr == nil && observed.Outcome == appRuntime.OutcomeConfirmed {
			return
		}
		if time.Now().After(deadline) {
			diagnosis, diagnosisErr := f.runtime.DiagnoseService(ctx, spec)
			t.Fatalf("restarted replica set never became ready: last=%+v err=%v diagnosis=%+v diagnosis_err=%v", observed, observeErr, diagnosis, diagnosisErr)
		}
		time.Sleep(replicaReadyInterval)
	}
}
