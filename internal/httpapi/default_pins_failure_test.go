package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// firstTargetProfileStore projects like the Mongo store does before its
// read-side cleanup: Default's first target with broken pins is failed.
type firstTargetProfileStore struct{ readinessProfileStore }

func (s firstTargetProfileStore) ProjectEnvironmentProfiles(_ context.Context, profiles []environment.Profile, config tools.ServiceConfig, now time.Time) ([]environment.Profile, error) {
	for i, p := range profiles {
		if _, _, err := tools.DefaultFirstTarget(p, config); err != nil {
			profiles[i] = tools.ProjectDefaultPinsFailure(p, err, now)
		}
	}
	return profiles, nil
}

func TestSessionCreateOnDefaultWithBrokenPinsIsEnvironmentFailed(t *testing.T) {
	const reason = "This Pandbox build cannot prepare Default: defaultpins/pins.json cannot be read: open pins.json: file does not exist. Install another Pandbox release."
	profile := environment.Profile{ID: environment.DefaultProfileID, Revision: 1, Definition: environment.DefaultDefinition(), Status: "preparing"}
	store := firstTargetProfileStore{readinessProfileStore{profile: profile}}
	broken := func() (tools.DefaultPins, error) { return tools.LoadDefaultPins(fstest.MapFS{}) }
	view := profileAPI{store: store, catalogConfig: tools.ServiceConfig{DefaultPins: broken}}
	intents := &profileFailureSessionStore{}
	service, err := session.NewService(intents, unusedSandboxRuntime{}, unusedProvisioner{}, staticImageResolver{})
	if err != nil {
		t.Fatal(err)
	}
	service.SetEnvironmentProfiles(store, view.project)
	get := httptest.NewRequest(http.MethodGet, "/v1/environment-profiles/default", nil)
	get.SetPathValue("id", profile.ID)
	observed := httptest.NewRecorder()
	view.get(observed, get, "owner")
	public := decodeAssignmentProfile(t, observed)
	post := httptest.NewRequest(http.MethodPost, "/v1/sessions", strings.NewReader(`{"profile_id":"default","profile_revision":1}`))
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("Idempotency-Key", "broken-default-pins")
	refused := httptest.NewRecorder()
	sessionAPI{service: service}.create(refused, post, "owner")
	var body struct {
		Error   struct{ Code, Message string }
		Profile environment.Profile
	}
	if err := json.Unmarshal(refused.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	p := public.Preparation
	if public.Status != "failed" || public.Failure != reason || p == nil || p.ReasonCode != tools.DefaultPinsInvalid || p.CanRetry ||
		public.Admission == nil || public.Admission.ReasonCode != tools.DefaultPinsInvalid {
		t.Fatalf("GET = %s", observed.Body.String())
	}
	if refused.Code != http.StatusConflict || body.Error.Code != "environment_failed" || body.Error.Message != "environment profile preparation failed: "+reason ||
		body.Profile.Status != "failed" || body.Profile.Admission == nil || *body.Profile.Admission != *public.Admission || intents.intents != 0 {
		t.Fatalf("POST = %d %s, intents %d", refused.Code, refused.Body.String(), intents.intents)
	}
}
