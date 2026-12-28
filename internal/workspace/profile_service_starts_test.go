package workspace

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/environment"
	"github.com/koltsovdev/pandbox/internal/tools"
)

type markingProfiles struct {
	viewers []string
	err     error
}

func (*markingProfiles) ListEnvironmentProfiles(context.Context, string) ([]environment.Profile, error) {
	return []environment.Profile{{ID: environment.DefaultProfileID, OwnerID: "system", ServiceImages: []environment.ServiceImageStatus{{ID: "mongo", State: "available"}}}}, nil
}

func (*markingProfiles) ProjectEnvironmentProfiles(_ context.Context, profiles []environment.Profile, _ tools.ServiceConfig, _ time.Time) ([]environment.Profile, error) {
	return profiles, nil
}

func (m *markingProfiles) AttachServiceStarts(_ context.Context, viewer string, profiles []environment.Profile, _ time.Time) ([]environment.Profile, error) {
	m.viewers = append(m.viewers, viewer)
	if m.err != nil {
		return nil, m.err
	}
	marked := append([]environment.Profile(nil), profiles...)
	marked[0].ServiceImages = []environment.ServiceImageStatus{{ID: "mongo", State: "available", LastStart: &environment.ServiceStartMark{Outcome: "not_checked"}}}
	return marked, nil
}

// The stream reads the start marks for the owner it serves; a failed read
// leaves them out and keeps the profiles healthy.
func TestStreamProfilesReadServiceStartsForTheirOwner(t *testing.T) {
	profiles := &markingProfiles{}
	source := ServiceSource{Profiles: profiles}
	got, _, err := source.EnvironmentProfiles(context.Background(), "viewer")
	if err != nil || len(got) != 1 || got[0].ServiceImages[0].LastStart == nil || len(profiles.viewers) != 1 || profiles.viewers[0] != "viewer" {
		t.Fatalf("profiles %+v err %v viewers %q", got, err, profiles.viewers)
	}
	profiles.err = errors.New("sessions unavailable")
	got, _, err = source.EnvironmentProfiles(context.Background(), "viewer")
	if err != nil || len(got) != 1 || got[0].ServiceImages[0].LastStart != nil {
		t.Fatalf("after a failed mark read: %+v %v", got, err)
	}
}
