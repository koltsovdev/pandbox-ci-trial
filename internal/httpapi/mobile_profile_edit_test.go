package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/session"
	"github.com/koltsovdev/pandbox/internal/tools"
)

// editableProfiles holds one owner's profile and one of another owner. It
// decides like the store: the owner and the identity first, then the revision.
type editableProfiles struct {
	ProfileRepository
	owners map[string]string
	writes []string
}

func newEditableProfiles() *editableProfiles {
	return &editableProfiles{owners: map[string]string{"live": auth.OwnerID, "foreign": "another-owner"}}
}

func (s *editableProfiles) write(action, ownerID, id string, revision int64) (environment.Profile, error) {
	if ownerID == "" || s.owners[id] != ownerID {
		return environment.Profile{}, environment.ErrProfileNotFound
	}
	if revision != 1 {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	s.writes = append(s.writes, action+" "+id)
	profile := secretProfile(id, false)
	profile.Revision = 2
	profile.PendingDefinition = &profile.Definition
	profile.Preparation = &environment.Preparation{Identity: "prep-2", ProfileRevision: 2, State: "failed", Stage: "tools",
		ReasonCode: "unit_probe_failed", Reason: mobileSecret}
	return profile, nil
}

func (s *editableProfiles) CreateEnvironmentProfile(_ context.Context, profile environment.Profile) error {
	if profile.OwnerID != auth.OwnerID {
		return environment.ErrProfileNotFound
	}
	if profile.Name == "Taken" {
		return environment.ErrProfileNameTaken
	}
	s.writes = append(s.writes, "create")
	return nil
}

func (s *editableProfiles) UpdateEnvironmentProfileCAS(_ context.Context, ownerID, id string, revision int64, _ string, _ environment.Definition, _ time.Time) (environment.Profile, error) {
	return s.write("update", ownerID, id, revision)
}

// ArchiveEnvironmentProfileCAS, like the store, does not say whether another
// owner's profile exists: it only finds nothing at that revision.
func (s *editableProfiles) ArchiveEnvironmentProfileCAS(_ context.Context, ownerID, id string, revision int64, _ time.Time) error {
	_, err := s.write("archive", ownerID, id, revision)
	if errors.Is(err, environment.ErrProfileNotFound) {
		return environment.ErrProfileConflict
	}
	return err
}

func (s *editableProfiles) DiscardEnvironmentCandidateCAS(_ context.Context, ownerID, id string, revision int64, _ time.Time) (environment.Profile, error) {
	return s.write("discard", ownerID, id, revision)
}

func (s *editableProfiles) RequestEnvironmentRetryCAS(_ context.Context, ownerID, id string, revision int64, preparation string, _ tools.ServiceConfig, _ time.Time) (environment.Profile, error) {
	if preparation != "prep-1" {
		return environment.Profile{}, environment.ErrProfileConflict
	}
	return s.write("retry", ownerID, id, revision)
}

const profileInput = `"name":"Backend","definition":{"tools":[{"id":"go","selector":{"kind":"exact","version":"1.26.0"}}],"services":[]}`

// profileWrites are the device's five writes: %ID% is the profile, %REV% the
// revision the device saw.
var profileWrites = []struct {
	action, method, path, body string
	status                     int
}{
	{"create", http.MethodPost, "/v1/environment-profiles", `{` + profileInput + `}`, http.StatusCreated},
	{"update", http.MethodPut, "/v1/environment-profiles/%ID%", `{"expected_revision":%REV%,` + profileInput + `}`, http.StatusOK},
	{"retry", http.MethodPost, "/v1/environment-profiles/%ID%/retry", `{"expected_revision":%REV%,"expected_preparation":"prep-1"}`, http.StatusAccepted},
	{"discard", http.MethodDelete, "/v1/environment-profiles/%ID%/candidate", `{"expected_revision":%REV%}`, http.StatusOK},
	{"archive", http.MethodDelete, "/v1/environment-profiles/%ID%", `{"expected_revision":%REV%}`, http.StatusNoContent},
}

func profileWrite(method, path, body, id, revision string) *http.Request {
	return jsonRequest(method, strings.ReplaceAll(path, "%ID%", id), json.RawMessage(strings.ReplaceAll(body, "%REV%", revision)))
}

// A device edits the owner's own profiles. It gets the profile in its own
// view, and the refusals of the browser.
func TestMobileProfileWrites(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	store := newEditableProfiles()
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions, cfg.Profiles = sessions, store })
	token := f.signIn()
	for _, tc := range profileWrites {
		t.Run(tc.action, func(t *testing.T) {
			store.writes = nil
			done := f.serve(withBearer(profileWrite(tc.method, tc.path, tc.body, "live", "1"), token))
			if done.Code != tc.status || len(store.writes) != 1 || !strings.HasPrefix(store.writes[0], tc.action) {
				t.Fatalf("device = %d %s, writes = %q", done.Code, done.Body.String(), store.writes)
			}
			if done.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("headers = %v", done.Header())
			}
			wantMobileProfile(t, done.Body.Bytes(), tc.status)

			store.writes = nil
			if tc.action != "create" {
				status, code := http.StatusNotFound, "profile_not_found"
				if tc.action == "archive" {
					status, code = http.StatusConflict, "profile_revision_conflict"
				}
				wantError(t, f.serve(withBearer(profileWrite(tc.method, tc.path, tc.body, "foreign", "1"), token)), status, code)
				wantError(t, f.serve(withBearer(profileWrite(tc.method, tc.path, tc.body, "gone", "1"), token)), status, code)
				wantError(t, f.serve(withBearer(profileWrite(tc.method, tc.path, tc.body, "live", "7"), token)), http.StatusConflict, "profile_revision_conflict")
			}
			extra := strings.Replace(tc.body, "{", `{"force":true,`, 1)
			wantError(t, f.serve(withBearer(profileWrite(tc.method, tc.path, extra, "live", "1"), token)), http.StatusBadRequest, "invalid_json")
			if len(store.writes) != 0 {
				t.Fatalf("a refused request wrote %q", store.writes)
			}
		})
	}
	taken := strings.Replace(profileWrites[0].body, "Backend", "Taken", 1)
	wantError(t, f.serve(withBearer(profileWrite(http.MethodPost, profileWrites[0].path, taken, "", ""), token)), http.StatusConflict, "profile_name_taken")
	twice := strings.Replace(profileWrites[0].body, `"tools":[`, `"tools":[{"id":"go","selector":{"kind":"latest"}},`, 1)
	wantError(t, f.serve(withBearer(profileWrite(http.MethodPost, profileWrites[0].path, twice, "", ""), token)), http.StatusBadRequest, "invalid_profile")
	stale := strings.Replace(profileWrites[2].body, "prep-1", "prep-0", 1)
	wantError(t, f.serve(withBearer(profileWrite(http.MethodPost, profileWrites[2].path, stale, "live", "1"), token)), http.StatusConflict, "profile_revision_conflict")

	// The browser still gets its own record.
	browser := f.serve(withBrowser(profileWrite(http.MethodPut, profileWrites[1].path, profileWrites[1].body, "live", "1"), f.browser, true))
	if browser.Code != http.StatusOK || !strings.Contains(browser.Body.String(), `"reason":"`+mobileSecret) {
		t.Fatalf("browser = %d %s", browser.Code, browser.Body.String())
	}
}

// endedBody runs end once the whole body was read.
type endedBody struct {
	io.Reader
	end func()
}

func (b *endedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF && b.end != nil {
		b.end()
		b.end = nil
	}
	return n, err
}

// A device revoked while its request was being read changes nothing.
func TestMobileProfileWritesOfARevokedDevice(t *testing.T) {
	sessions, err := session.NewService(secretSessions{}, &unusedSandboxRuntime{}, unusedProvisioner{}, unavailableVersionResolver{})
	if err != nil {
		t.Fatal(err)
	}
	store := newEditableProfiles()
	f := newMobileHTTPFixture(t, true, func(cfg *HandlerConfig) { cfg.Sessions, cfg.Profiles = sessions, store })
	for _, tc := range profileWrites {
		token, revoked := f.signIn(), false
		request := profileWrite(tc.method, tc.path, tc.body, "live", "1")
		request.Body = io.NopCloser(&endedBody{request.Body, func() {
			revoked = true
			if err := f.service.RevokeMobileDevice(t.Context(), auth.OwnerID, deviceID(token)); err != nil {
				t.Error(err)
			}
		}})
		wantMobile401(t, f.serve(withBearer(request, token)), "revoked")
		if !revoked || len(store.writes) != 0 {
			t.Fatalf("%s: revoked = %t, writes = %q", tc.action, revoked, store.writes)
		}
	}
}

func wantMobileProfile(t *testing.T, body []byte, status int) {
	t.Helper()
	if status == http.StatusNoContent {
		if len(body) != 0 {
			t.Fatalf("a deletion answers %s", body)
		}
		return
	}
	var answer map[string]json.RawMessage
	if err := json.Unmarshal(body, &answer); err != nil || len(answer) != 2 || answer["profile"] == nil || answer["server_time"] == nil {
		t.Fatalf("answer = %s (%v)", body, err)
	}
	for _, private := range []string{mobileSecret, `"reason":`, `"failure"`, `"owner_id"`, `"image"`} {
		if strings.Contains(string(body), private) {
			t.Fatalf("the device sees %s: %s", private, body)
		}
	}
}
