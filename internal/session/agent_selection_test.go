package session

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/projectsetup"
)

func TestHeadlessCreateFreezesInitialSelectionAndMode(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repo, environment.Tool{ID: "codex", Version: "0.154.0"})
	runtime := &fakeRuntime{repository: repo}
	service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	selection := AgentSelection{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}
	request := CreateRequest{OwnerID: "owner", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, IdempotencyKey: "headless", LaunchMode: LaunchHeadless, AgentSelection: &selection, CreationOrigin: CreationOriginWeb}
	accepted, err := service.Create(context.Background(), request)
	if err != nil || !accepted.IsHeadless() || accepted.InitialTerminal != nil || accepted.AgentSelectionRevision != 1 || *accepted.AgentSelection != selection {
		t.Fatalf("accepted=%+v err=%v", accepted, err)
	}
	stored := repo.records[accepted.ID]
	changed := AgentSelection{Kind: "codex", Model: "gpt-6-luna", Effort: "low"}
	stored.AgentSelection, stored.AgentSelectionRevision = &changed, 2
	repo.records[stored.ID] = stored
	request.CreationOrigin = CreationOriginAPI
	retried, err := service.Create(context.Background(), request)
	if err != nil || retried.ID != accepted.ID || retried.CreationOrigin != CreationOriginWeb || *retried.AgentSelection != changed || retried.RequestFingerprint != accepted.RequestFingerprint || runtime.creates != 1 {
		t.Fatalf("replay=%+v err=%v creates=%d", retried, err, runtime.creates)
	}
	request.AgentSelection = &changed
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("changed frozen request=%v", err)
	}
	request.AgentSelection, request.LaunchMode = &selection, LaunchInteractive
	if _, err := service.Create(context.Background(), request); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("changed immutable mode=%v", err)
	}
}

func TestLaunchModeAndSelectionValidation(t *testing.T) {
	valid := CreateRequest{OwnerID: "owner", ProfileID: "default", ProfileRevision: 1, IdempotencyKey: "request"}
	for _, test := range []struct {
		name, mode  string
		selection   *AgentSelection
		invalid     bool
		unsupported bool
	}{
		{"omitted", "", nil, false, false}, {"interactive", LaunchInteractive, nil, false, false}, {"headless", LaunchHeadless, nil, false, false}, {"unknown", "background", nil, true, false},
		{"unsupported-agent", LaunchHeadless, &AgentSelection{Kind: "unsupported", Model: "model", Effort: "high"}, true, false},
		{"complete", LaunchHeadless, &AgentSelection{Kind: "codex", Model: "gpt-6.1-sol", Effort: "high"}, false, false},
		{"unknown-model", LaunchHeadless, &AgentSelection{Kind: "codex", Model: "gpt-unknown", Effort: "high"}, false, true},
		{"other-agent-model", LaunchHeadless, &AgentSelection{Kind: "claude", Model: "gpt-6.1-sol", Effort: "high"}, false, true},
		{"unknown-effort", LaunchHeadless, &AgentSelection{Kind: "claude", Model: "claude-opus-5-5", Effort: "ultra"}, false, true},
		{"retired-model", LaunchHeadless, &AgentSelection{Kind: "claude", Model: "claude-opus-4-8", Effort: "high"}, false, true},
		{"empty-model", LaunchHeadless, &AgentSelection{Kind: "codex", Effort: "high"}, true, false},
		{"control", LaunchHeadless, &AgentSelection{Kind: "codex", Model: "model\nsecret", Effort: "high"}, true, false},
		{"unbounded", LaunchHeadless, &AgentSelection{Kind: "codex", Model: strings.Repeat("m", 129), Effort: "high"}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := valid
			request.LaunchMode, request.AgentSelection = test.mode, test.selection
			err := validateCreate(request)
			if err == nil && request.AgentSelection != nil {
				// Service.Create checks a new session against the catalog after its replay lookup.
				err = request.AgentSelection.Offered()
			}
			var unsupported *UnsupportedSelectionError
			if errors.Is(err, ErrInvalidInput) != test.invalid || errors.As(err, &unsupported) != test.unsupported {
				t.Fatalf("validation=%v", err)
			}
		})
	}
	valid.LaunchMode = LaunchHeadless
	valid.InitialTerminal = &InitialTerminalIntent{}
	if err := validateCreate(valid); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("headless initial terminal=%v", err)
	}
	a, _ := createRequestFingerprint(valid)
	valid.InitialTerminal = nil
	valid.LaunchMode = ""
	b, _ := createRequestFingerprint(valid)
	valid.LaunchMode = LaunchInteractive
	c, _ := createRequestFingerprint(valid)
	if a == b || b != c {
		t.Fatal("default fingerprint changed or headless collided")
	}
}

// retiredSelection is a model V1 no longer offers.
var retiredSelection = AgentSelection{Kind: "claude", Model: "claude-opus-4-8", Effort: "high"}

func TestCreateReplaysAnAcceptedSessionAfterItsModelIsRetired(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	setTestReadyProfile(repo, environment.Tool{ID: "claude", Version: "2.0.0"})
	runtime := &fakeRuntime{repository: repo}
	service, err := NewService(repo, runtime, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	offered := AgentSelection{Kind: "claude", Model: "claude-opus-5-5", Effort: "high"}
	request := CreateRequest{OwnerID: "owner", ProfileID: environment.DefaultProfileID, ProfileRevision: 1, IdempotencyKey: "accepted", LaunchMode: LaunchHeadless, AgentSelection: &offered}
	accepted, err := service.Create(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	// The session was accepted with a model that a later V1 release retired.
	retired := retiredSelection
	request.AgentSelection = &retired
	request.Capabilities = normalizedCapabilities(request.Capabilities)
	fingerprint, err := createRequestFingerprint(request)
	if err != nil {
		t.Fatal(err)
	}
	stored := repo.records[accepted.ID]
	stored.AgentSelection, stored.RequestFingerprint = &retired, fingerprint
	repo.records[stored.ID] = stored
	replayed, err := service.Create(context.Background(), request)
	if err != nil || replayed.ID != accepted.ID || runtime.creates != 1 {
		t.Fatalf("replay = %+v err=%v creates=%d", replayed, err, runtime.creates)
	}
	request.IdempotencyKey = "new"
	var unsupported *UnsupportedSelectionError
	if _, err := service.Create(context.Background(), request); !errors.As(err, &unsupported) || unsupported.Value != retired.Model || runtime.creates != 1 {
		t.Fatalf("new session with a retired model = %v creates=%d", err, runtime.creates)
	}
}

func TestSelectionUpdateReplaysAnAcceptedRetiredSelection(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	retired, base := retiredSelection, int64(1)
	repo.records["s"] = Record{ID: "s", OwnerID: "owner", Status: StateReady, AgentSelection: &retired, AgentSelectionRevision: 2, AgentSelectionUpdateBase: &base}
	for _, expected := range []int64{1, 2} {
		// 1 is the committed transition 1 -> 2; 2 is the unchanged value at the current revision.
		record, err := service.UpdateAgentSelection(context.Background(), "owner", "s", retired, expected)
		if err != nil || record.ID != "s" || record.AgentSelectionRevision != 2 {
			t.Fatalf("replay from %d = %+v %v", expected, record, err)
		}
	}
	other := retired
	other.Effort = "low"
	for _, c := range []struct {
		owner     string
		selection AgentSelection
		expected  int64
	}{{"owner", retired, 0}, {"owner", other, 2}, {"intruder", retired, 2}} {
		var unsupported *UnsupportedSelectionError
		if _, err := service.UpdateAgentSelection(context.Background(), c.owner, "s", c.selection, c.expected); !errors.As(err, &unsupported) {
			t.Fatalf("new transition %+v = %v", c, err)
		}
	}
}

// flakySessionReads fails the next session reads, as a Mongo outage would.
type flakySessionReads struct {
	*sessionRepo
	failures int
}

var errSessionReadUnavailable = errors.New("session read unavailable")

func (r *flakySessionReads) SessionByID(ctx context.Context, id string) (Record, error) {
	if r.failures > 0 {
		r.failures--
		return Record{}, errSessionReadUnavailable
	}
	return r.sessionRepo.SessionByID(ctx, id)
}

func TestSelectionReplayKeepsATransientReadErrorRetryable(t *testing.T) {
	repo := &flakySessionReads{sessionRepo: &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}, failures: 1}
	service, err := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	if err != nil {
		t.Fatal(err)
	}
	retired, base := retiredSelection, int64(1)
	repo.records["s"] = Record{ID: "s", OwnerID: "owner", Status: StateReady, AgentSelection: &retired, AgentSelectionRevision: 2, AgentSelectionUpdateBase: &base}
	var unsupported *UnsupportedSelectionError
	if _, err := service.UpdateAgentSelection(context.Background(), "owner", "s", retired, 1); !errors.Is(err, errSessionReadUnavailable) || errors.As(err, &unsupported) {
		t.Fatalf("replay during a read failure = %v, want the retryable read error", err)
	}
	record, err := service.UpdateAgentSelection(context.Background(), "owner", "s", retired, 1)
	if err != nil || record.ID != "s" || record.AgentSelectionRevision != 2 {
		t.Fatalf("replay after the read recovered = %+v %v", record, err)
	}
	if _, err := service.UpdateAgentSelection(context.Background(), "owner", "missing", retired, 1); !errors.As(err, &unsupported) {
		t.Fatalf("retired selection for an unknown session = %v", err)
	}
}

func TestFirstWorkReadyRequiresCompletePreparationAndIsRecordedOnce(t *testing.T) {
	repo := &sessionRepo{records: map[string]Record{}, byKey: map[string]string{}}
	service, _ := NewService(repo, &fakeRuntime{}, passProvisioner{}, fixedImages("image"))
	controller, _ := service.lifecycleController()
	now := time.Now().UTC()
	controller.now = func() time.Time { return now }
	r := Record{ID: "project", OwnerID: "owner", Status: StateReady, RuntimeReachable: true, Lifecycle: NewLifecycle("project", now)}
	r.Lifecycle.OwnerGeneration = 1
	r.Lifecycle.Provision.Spec.Preparation.ResultConfirmed = true
	r.Lifecycle.ProjectPreparation = &projectsetup.Preparation{State: "running", Phase: "installing", ContextConfirmed: true, FeatureAvailable: true}
	repo.records[r.ID] = r
	committed, applied, err := controller.commit(r, "", LifecyclePatch{Lifecycle: r.Lifecycle.Clone()})
	if err != nil || !applied || committed.FirstWorkReadyAt != nil {
		t.Fatalf("premature history=%+v %v", committed, err)
	}
	l := committed.Lifecycle.Clone()
	l.ProjectPreparation.State = "succeeded"
	l.ProjectPreparation.ContextConfirmed = false
	committed, _, err = controller.commit(committed, "", LifecyclePatch{Lifecycle: l})
	if err != nil || committed.FirstWorkReadyAt != nil {
		t.Fatalf("missing context counted as ready: %v", err)
	}
	l = committed.Lifecycle.Clone()
	l.ProjectPreparation.ContextConfirmed = true
	committed, _, err = controller.commit(committed, "", LifecyclePatch{Lifecycle: l})
	if err != nil || committed.FirstWorkReadyAt == nil || !committed.FirstWorkReadyAt.Equal(now) {
		t.Fatalf("ready timestamp=%+v %v", committed, err)
	}
	now = now.Add(time.Hour)
	committed, _, err = controller.commit(committed, "", LifecyclePatch{Lifecycle: committed.Lifecycle.Clone()})
	if err != nil || !committed.FirstWorkReadyAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("history refreshed=%+v %v", committed, err)
	}
}

func TestSafeRepositoryPathNeverPublishesCredentialURLs(t *testing.T) {
	for _, test := range []struct{ name, value, want string }{
		{"namespace", "group/subgroup/project", "group/subgroup/project"}, {"credentials", "https://user:secret@host/project", ""}, {"query", "group/project?token=secret", ""}, {"fragment", "group/project#secret", ""}, {"traversal", "group/../project", ""}, {"control", "group/secret\n", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := SafeRepositoryPath(test.value); got != test.want {
				t.Fatalf("path=%q", got)
			}
		})
	}
}
