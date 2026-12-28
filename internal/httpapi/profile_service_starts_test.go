package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// markingProfileStore records which viewer the start marks were read for.
type markingProfileStore struct {
	readinessProfileStore
	viewers []string
	err     error
}

func (s *markingProfileStore) AttachServiceStarts(_ context.Context, viewer string, profiles []environment.Profile, _ time.Time) ([]environment.Profile, error) {
	s.viewers = append(s.viewers, viewer)
	if s.err != nil {
		return nil, s.err
	}
	marked := append([]environment.Profile(nil), profiles...)
	for index := range marked {
		marked[index].ServiceImages = []environment.ServiceImageStatus{{ID: "mongo", State: "available", LastStart: &environment.ServiceStartMark{Outcome: "failed", Stage: "exited"}}}
	}
	return marked, nil
}

// The Default profile belongs to the installation; its marks are read for
// the user who asks, on the list and on a single profile. A failed read of
// the marks leaves them out and still returns the profile.
func TestProfileViewsReadServiceStartsForTheViewer(t *testing.T) {
	ready := &environment.Resolution{WorkspaceImage: "image", EnvironmentFingerprint: "same", ValidUntil: time.Now().Add(time.Hour)}
	profile := environment.Profile{ID: environment.DefaultProfileID, OwnerID: "system", Status: "ready", Desired: ready, Ready: ready}
	store := &markingProfileStore{readinessProfileStore: readinessProfileStore{profile: profile}}
	api := profileAPI{store: store}
	decode := func(body []byte, into any) {
		t.Helper()
		if err := json.Unmarshal(body, into); err != nil {
			t.Fatal(err)
		}
	}

	list := httptest.NewRecorder()
	api.list(list, httptest.NewRequest("GET", "/v1/environment-profiles", nil), "viewer")
	var listed struct {
		Profiles []environment.Profile `json:"profiles"`
	}
	decode(list.Body.Bytes(), &listed)
	single := httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/v1/environment-profiles/default", nil)
	request.SetPathValue("id", environment.DefaultProfileID)
	api.get(single, request, "second-viewer")
	var got struct {
		Profile environment.Profile `json:"profile"`
	}
	decode(single.Body.Bytes(), &got)
	if list.Code != 200 || single.Code != 200 || len(listed.Profiles) != 1 || listed.Profiles[0].ServiceImages[0].LastStart == nil || got.Profile.ServiceImages[0].LastStart == nil {
		t.Fatalf("list %d %+v, single %d %+v", list.Code, listed.Profiles, single.Code, got.Profile)
	}
	if len(store.viewers) != 2 || store.viewers[0] != "viewer" || store.viewers[1] != "second-viewer" {
		t.Fatalf("marks were read for %q", store.viewers)
	}

	store.err = errors.New("sessions unavailable")
	failed := httptest.NewRecorder()
	api.list(failed, httptest.NewRequest("GET", "/v1/environment-profiles", nil), "viewer")
	listed.Profiles = nil
	decode(failed.Body.Bytes(), &listed)
	if failed.Code != 200 || len(listed.Profiles) != 1 || len(listed.Profiles[0].ServiceImages) != 0 {
		t.Fatalf("after a failed mark read: %d %+v", failed.Code, listed.Profiles)
	}
}
