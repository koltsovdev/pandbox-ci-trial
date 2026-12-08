//go:build integration

package mongodb

// The deployed release's step of the lifecycle downgrade check. run.sh
// copies it into the deployed tree's Mongo store package: the document the
// newer release saved is inserted as it is, read by this release's store
// (its decoding into this release's session.Record), and this release's
// controller runs on it over this store, so that what it writes is what this
// release's CommitSessionLifecycle stores.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// lifecycleHandoff is the format of handoff_test.go in the newer tree.
type lifecycleHandoff struct {
	Now       time.Time `bson:"now"`
	Document  bson.Raw  `bson:"document"`
	Committed bool      `bson:"committed"`
	Claims    int       `bson:"claims"`
	Commits   int       `bson:"commits"`
	Container struct {
		Running        bool   `bson:"running"`
		StartedAt      string `bson:"started_at"`
		Incarnation    string `bson:"incarnation"`
		Starts         int    `bson:"starts"`
		ServiceRunning bool   `bson:"service_running"`
	} `bson:"container"`
}

var downgradeStates = []string{"stopped-before-start", "started-answer-lost", "new-incarnation-unfinished"}

// downgradeRepository counts the lifecycle writes the store applied.
type downgradeRepository struct {
	*Store
	claims, commits int
	// keptByClaim: the recovery was still in the document after each
	// applied claim (a claim sets the owner, not the lifecycle).
	keptByClaim bool
	t           *testing.T
}

func (r *downgradeRepository) ClaimSessionLifecycle(ctx context.Context, id string, revision, generation int64, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	record, outcome, err := r.Store.ClaimSessionLifecycle(ctx, id, revision, generation, now)
	if err == nil && outcome == session.LifecycleApplied {
		r.claims++
		r.keptByClaim = r.commits == 0 && rawRecovery(r.t, ctx, r.Store, id)
	}
	return record, outcome, err
}

func (r *downgradeRepository) CommitSessionLifecycle(ctx context.Context, id string, revision, generation int64, operationID string, patch session.LifecyclePatch, now time.Time) (session.Record, session.LifecycleWriteOutcome, error) {
	record, outcome, err := r.Store.CommitSessionLifecycle(ctx, id, revision, generation, operationID, patch, now)
	if err == nil && outcome == session.LifecycleApplied {
		r.commits++
	}
	return record, outcome, err
}

// downgradeRuntime is the handoff's container as Docker reports it. An
// operation it does not define panics (a nil embedded interface): the step
// must not provision, and what would change a container is counted.
type downgradeRuntime struct {
	appRuntime.ProvisioningRuntime
	appRuntime.SandboxRuntime
	appRuntime.ServiceResourceRuntime
	state     *lifecycleHandoff
	profile   *appRuntime.ProcessProfile
	mutations []string
}

func (r *downgradeRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{ContainerID: "workspace", SessionID: "recovered", Role: appRuntime.RoleWorkspace, OperationID: "provision-recovered",
		SpecFingerprint: strings.Repeat("f", 64), ImageID: "image-id", RuntimeProtocol: appRuntime.AgentProtocolV1, RuntimeContract: appRuntime.CurrentContractDigest(),
		Running: r.state.Container.Running, EverStarted: true}, nil
}
func (r *downgradeRuntime) Create(context.Context, appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	r.mutations = append(r.mutations, "create")
	return appRuntime.Sandbox{}, errors.New("a downgrade must not create a sandbox")
}
func (r *downgradeRuntime) Stop(context.Context, appRuntime.Sandbox) (appRuntime.Sandbox, error) {
	r.mutations = append(r.mutations, "stop")
	return appRuntime.Sandbox{}, errors.New("a downgrade must not stop the workspace")
}
func (r *downgradeRuntime) Delete(context.Context, appRuntime.Sandbox) error {
	r.mutations = append(r.mutations, "delete")
	return errors.New("a downgrade must not delete the workspace")
}
func (r *downgradeRuntime) OpenAgent(_ context.Context, expected appRuntime.Sandbox) (appRuntime.AgentBridge, error) {
	if !r.state.Container.Running {
		return nil, errors.New("runtime agent unreachable")
	}
	if expected.RuntimeIncarnation != "" && expected.RuntimeIncarnation != r.state.Container.Incarnation {
		return nil, appRuntime.ErrSandboxIdentityMismatch
	}
	return &downgradeBridge{identity: appRuntime.AgentIdentity{Protocol: appRuntime.AgentProtocolV1, Contract: appRuntime.CurrentContractDigest(), InstallationID: "installation",
		SessionID: expected.SessionID, Role: expected.Role, Incarnation: r.state.Container.Incarnation,
		Capabilities: appRuntime.CurrentCapabilities(), VTProfile: appRuntime.VTProfileV1, ProcessProfile: r.profile}}, nil
}
func (r *downgradeRuntime) ObserveServiceReady(context.Context, appRuntime.ServiceResourceSpec) (appRuntime.ProvisioningResult, error) {
	if !r.state.Container.ServiceRunning {
		return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomePending}, nil
	}
	return appRuntime.ProvisioningResult{Outcome: appRuntime.OutcomeConfirmed, ObservedAt: time.Now().UTC()}, nil
}

type downgradeBridge struct {
	identity appRuntime.AgentIdentity
	reply    map[string]any
}

func (b *downgradeBridge) Identity() appRuntime.AgentIdentity { return b.identity }
func (*downgradeBridge) Close() error                         { return nil }
func (b *downgradeBridge) Send(_ context.Context, value any) error {
	m, _ := value.(map[string]any)
	b.reply = map[string]any{"type": "result", "request_id": m["request_id"]}
	return nil
}
func (b *downgradeBridge) Receive(_ context.Context, v any) error {
	raw, _ := json.Marshal(b.reply)
	return json.Unmarshal(raw, v)
}

type downgradeProvisioner struct{}

func (downgradeProvisioner) Prepare(context.Context, session.Record) error {
	return errors.New("a downgrade must not provision")
}

type downgradeImages struct{}

func (downgradeImages) Resolve([]string, []session.Tool) (string, []session.Tool, error) {
	return "", nil, errors.New("a downgrade must not resolve images")
}

func downgradeDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("DOWNGRADE_DIR")
	if dir == "" || os.Getenv("MONGO_TEST_URI") == "" {
		t.Fatal("DOWNGRADE_DIR and MONGO_TEST_URI are required: run testdata/downgrade/run.sh")
	}
	return dir
}

func rawRecovery(t *testing.T, ctx context.Context, s *Store, id string) bool {
	t.Helper()
	var raw bson.Raw
	if err := s.database.Collection(SessionsCollection).FindOne(ctx, bson.M{"_id": id}).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	_, err := raw.LookupErr("lifecycle", "recovery")
	return err == nil
}

// TestDeployedReleaseRunsOnTheNewerState: the deployed release's store and
// controller, a new Manager generation, on each saved moment of a recovery.
// It must not create, start, stop or delete anything, must not call the
// sandbox ready, and may record a stop only for a container that is
// stopped. Reading the document does not remove the recovery; a lifecycle
// write of this release does.
func TestDeployedReleaseRunsOnTheNewerState(t *testing.T) {
	dir := downgradeDir(t)
	for _, name := range downgradeStates {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, name+".newer.bson"))
			if err != nil {
				t.Fatal(err)
			}
			var state lifecycleHandoff
			if err := bson.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			uri, database := isolatedIntegrationURI(t, os.Getenv("MONGO_TEST_URI"))
			t.Cleanup(func() { dropIntegrationDatabase(t, uri, database) })
			store, err := Open(ctx, uri)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close(ctx)
			if _, err := store.database.Collection(SessionsCollection).InsertOne(ctx, state.Document); err != nil {
				t.Fatalf("this release's validator refuses the newer document: %v", err)
			}
			record, err := store.SessionByID(ctx, "recovered")
			if err != nil {
				t.Fatalf("this release cannot decode the newer document: %v", err)
			}
			if !rawRecovery(t, ctx, store, record.ID) {
				t.Fatal("the newer document has no recovery, or reading it removed it")
			}
			if next := record.Lifecycle.NextAttemptAt; next != nil {
				if wait := time.Until(*next); wait > 0 && wait < 30*time.Second {
					time.Sleep(wait) // the step this release takes when it is due
				}
			}
			repository := &downgradeRepository{Store: store, t: t}
			runtime := &downgradeRuntime{state: &state, profile: record.RuntimeProfile}
			controller, err := session.NewController(ctx, record.Lifecycle.OwnerGeneration+1, repository, runtime, runtime, downgradeProvisioner{}, downgradeImages{}, session.DefaultControllerConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = controller.Close() }()
			for range 3 {
				if _, err := controller.DriveAccepted(ctx, record.ID); err != nil {
					t.Logf("step: %v", err)
				}
			}
			got, err := store.SessionByID(ctx, record.ID)
			if err != nil {
				t.Fatal(err)
			}
			kept := rawRecovery(t, ctx, store, record.ID)
			t.Logf("%s: applied claims=%d (recovery kept after the claim=%v) commits=%d revision %d->%d recovery_in_document=%v status=%s failure=%q reachable=%v incarnation=%s stopped_at=%v next=%v",
				name, repository.claims, repository.keptByClaim, repository.commits, record.Lifecycle.Revision, got.Lifecycle.Revision, kept, got.Status, got.Failure, got.RuntimeReachable, got.RuntimeIncarnation, got.Lifecycle.RuntimeStoppedAt, got.Lifecycle.NextAttemptAt)
			if repository.claims == 0 || !repository.keptByClaim {
				t.Fatalf("claims=%d; the recovery was kept by the claim: %v", repository.claims, repository.keptByClaim)
			}
			if repository.commits == 0 {
				t.Fatal("the deployed release wrote no lifecycle on the state")
			}
			if kept {
				t.Fatal("a lifecycle the deployed release wrote kept the recovery it does not know")
			}
			if len(runtime.mutations) != 0 {
				t.Fatalf("the deployed release changed resources: %v", runtime.mutations)
			}
			if got.Status == session.StateReady || got.IsReadyForWork() || got.Status == session.StateDeleting || got.Status == session.StateDeleted {
				t.Fatalf("the deployed release made the sandbox %s ready_for_work=%v", got.Status, got.IsReadyForWork())
			}
			if got.ProcessesStopped() && state.Container.Running {
				t.Fatal("a stop proof for a running container")
			}
			if got.ContainerID != record.ContainerID || got.Lifecycle.Provision.Spec.Fingerprint != record.Lifecycle.Provision.Spec.Fingerprint {
				t.Fatalf("the sandbox binding changed: %s %s", got.ContainerID, got.Lifecycle.Provision.Spec.Fingerprint)
			}
			var stored bson.Raw
			if err := store.database.Collection(SessionsCollection).FindOne(ctx, bson.M{"_id": record.ID}).Decode(&stored); err != nil {
				t.Fatal(err)
			}
			state.Now, state.Document, state.Committed = time.Now().UTC(), stored, true
			state.Claims, state.Commits = repository.claims, repository.commits
			out, err := bson.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name+".deployed.bson"), out, 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
}
