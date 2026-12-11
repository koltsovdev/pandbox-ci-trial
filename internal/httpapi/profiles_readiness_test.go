package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type readinessProfileStore struct {
	ProfileRepository
	profile environment.Profile
	units   map[string]tools.ToolUnitJob
}

func (s readinessProfileStore) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return []environment.Profile{s.profile}, nil
}

func TestProfileListProjectsExpiredLatestFromSharedAdmission(t *testing.T) {
	ready := &environment.Resolution{WorkspaceImage: "image", EnvironmentFingerprint: "same", ValidUntil: time.Now().Add(-time.Second)}
	profile := environment.Profile{ID: "default", Status: "ready", Definition: environment.Definition{Tools: []environment.ToolChoice{{ID: "go", Selector: environment.Selector{Kind: environment.SelectLatest}}}}, Desired: ready, Ready: ready}
	response := httptest.NewRecorder()
	profileAPI{store: readinessProfileStore{profile: profile}}.list(response, httptest.NewRequest("GET", "/v1/environment-profiles", nil), "owner")
	var result struct {
		Profiles   []environment.Profile `json:"profiles"`
		ServerTime time.Time             `json:"server_time"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if response.Code != 200 || len(result.Profiles) != 1 || result.Profiles[0].Status != "preparing" || result.ServerTime.IsZero() || profile.Status != "ready" {
		t.Fatalf("expired projection = status %d, %+v", response.Code, result)
	}
}

func (s readinessProfileStore) EnvironmentProfile(context.Context, string, string) (environment.Profile, error) {
	return s.profile, nil
}

func (s readinessProfileStore) EnvironmentProfileForAdmission(ctx context.Context, owner, id string) (environment.Profile, error) {
	return s.EnvironmentProfile(ctx, owner, id)
}

func (s readinessProfileStore) ProjectEnvironmentProfiles(_ context.Context, profiles []environment.Profile, _ tools.ServiceConfig, now time.Time) ([]environment.Profile, error) {
	for i, p := range profiles {
		if p.UnitDesired != nil {
			profiles[i] = tools.ProjectToolComposition(p, s.units, nil, tools.WorkerState{}, tools.ServiceConfig{}, now)
		}
	}
	return profiles, nil
}

type profileFailureSessionStore struct {
	sandboxLimitRepository
	intents int
}

func (s *profileFailureSessionStore) InsertSessionIntentRecord(context.Context, session.Record, int) (session.Record, session.LifecycleWriteOutcome, error) {
	s.intents++
	return session.Record{}, "", errors.New("unexpected session intent")
}

func TestProfileGetAndSessionCreateReportTheSameToolFailure(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		terminal     bool
	}{
		{"conflicting exports", "tool_exports_conflict", false},
		{"terminal verification", "unit_probe_incompatible", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := artifact.LocalImage{EngineID: "fixture", ImageID: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
			verification := artifact.ToolUnitVerification{Base: base, Runtime: "fixture", Policy: "fixture"}
			profile := environment.Profile{ID: "recipe", OwnerID: "owner", Revision: 1, Status: "preparing"}
			composition := &environment.ToolComposition{Definition: profile.Definition.PublicationDefinition(), Verification: verification}
			rows := map[string]tools.ToolUnitJob{}
			for _, tool := range []string{"go", "node"} {
				input := artifact.ToolInputs{Tool: tool, Version: "1", Backend: "core:" + tool, Platform: base.Platform}
				key := input.QueueKey()
				frozen := strings.Repeat("b", 64)
				installed := input.InstalledKey(frozen)
				row := tools.ToolUnitJob{Input: input, Key: key, Status: tools.ArtifactReady, Stage: "verified", FrozenDigest: frozen, Verification: verification,
					Published: &artifact.ToolUnit{EngineID: base.EngineID, QueueKey: key, InstallKey: installed,
						AttemptID: "attempt-" + tool, Volume: "pandbox-fixture-" + tool, Verification: verification.Key(installed), ManifestSHA256: strings.Repeat("c", 64),
						Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"shared"}}}}
				if test.terminal && tool == "node" {
					row.Published = nil
					row.Status, row.Stage = tools.ArtifactFailed, "failed"
					row.LastFailure = &tools.Failure{Code: test.reason, Message: "Tool verification failed."}
				}
				composition.Keys = append(composition.Keys, key)
				rows[key] = row
			}
			profile.UnitDesired = &environment.Resolution{LocalImage: base, WorkspaceImage: base.ImageID, Platform: base.Platform, Composition: composition}
			store := readinessProfileStore{profile: profile, units: rows}
			view := profileAPI{store: store}
			intents := &profileFailureSessionStore{}
			service, err := session.NewService(intents, unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
			if err != nil {
				t.Fatal(err)
			}
			service.SetEnvironmentProfiles(store, view.project)
			get := httptest.NewRequest(http.MethodGet, "/v1/environment-profiles/recipe", nil)
			get.SetPathValue("id", profile.ID)
			observed := httptest.NewRecorder()
			view.get(observed, get, "owner")
			public := decodeAssignmentProfile(t, observed)
			post := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(`{"profile_id":"recipe","profile_revision":1}`))
			post.Header.Set("Content-Type", "application/json")
			post.Header.Set("Idempotency-Key", "tool-failure")
			refused := httptest.NewRecorder()
			sessionAPI{service: service}.create(refused, post, "owner")
			var body struct {
				Error   struct{ Code string }
				Profile environment.Profile
			}
			if err := json.Unmarshal(refused.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if refused.Code != http.StatusConflict || body.Error.Code != "environment_failed" ||
				public.Status != "failed" || public.Admission == nil || public.Admission.ReasonCode != test.reason ||
				body.Profile.Status != public.Status || body.Profile.Failure != public.Failure || body.Profile.Admission == nil ||
				*body.Profile.Admission != *public.Admission || intents.intents != 0 {
				t.Fatalf("GET and POST disagreed or Create wrote an intent: GET=%s POST=%s intents=%d", observed.Body.String(), refused.Body.String(), intents.intents)
			}
		})
	}
}
