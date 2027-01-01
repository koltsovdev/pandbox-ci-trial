package httpapi

import (
	"context"
	"net/http"
	"slices"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/environment"
)

// A request either replaces membership or changes explicitly mentioned profiles.
// Omission preserves membership; an empty replacement removes all assignments.
type connectionMembership struct {
	ProfileIDs     *[]string           `json:"profile_ids"`
	ProfileChanges *[]profileSelection `json:"profile_changes"`
}

type profileSelection struct {
	ID       string `json:"profile_id"`
	Selected *bool  `json:"selected"`
}

type membershipTargets struct {
	wanted map[string]bool
	delta  bool
}

type membershipPlanner struct {
	targets     membershipTargets
	id          string
	live        map[string]bool
	assignments []connectionAssignment
}

func (m connectionMembership) present() bool { return m.ProfileIDs != nil || m.ProfileChanges != nil }

// refuseDevice: a device changes only the environments it names, and Default is
// the browser's.
func (m connectionMembership) refuseDevice(w http.ResponseWriter) bool {
	if m.ProfileIDs != nil {
		writeAPIError(w, http.StatusForbidden, "mobile_option_forbidden", "A device names the environments to change in profile_changes")
		return true
	}
	if slices.ContainsFunc(m.selections(), func(item profileSelection) bool { return item.ID == environment.DefaultProfileID }) {
		refuseDefaultProfile(w)
		return true
	}
	return false
}

func refuseDefaultProfile(w http.ResponseWriter) {
	writeAPIError(w, http.StatusForbidden, "default_profile_read_only", "The Default environment is changed in the browser")
}

func (m connectionMembership) selections() []profileSelection {
	if m.ProfileChanges != nil {
		return *m.ProfileChanges
	}
	values := []profileSelection{}
	if m.ProfileIDs != nil {
		for _, id := range *m.ProfileIDs {
			selected := true
			values = append(values, profileSelection{id, &selected})
		}
	}
	return values
}

func (m connectionMembership) targets() (membershipTargets, error) {
	targets := membershipTargets{wanted: map[string]bool{}, delta: m.ProfileChanges != nil}
	if m.ProfileIDs != nil && m.ProfileChanges != nil {
		return targets, apiconnections.ErrInvalid
	}
	for _, item := range m.selections() {
		if _, exists := targets.wanted[item.ID]; exists || item.ID == "" || item.Selected == nil {
			return targets, apiconnections.ErrInvalid
		}
		targets.wanted[item.ID] = *item.Selected
	}
	return targets, nil
}

// Preflight every affected profile before saving the connection or assignments.
func (a apiConnectionAPI) planAssignments(ctx context.Context, owner, id string, membership connectionMembership) ([]connectionAssignment, error) {
	if !membership.present() {
		return nil, nil
	}
	targets, err := membership.targets()
	if err != nil {
		return nil, err
	}
	snapshot, err := a.assignmentSnapshot(ctx, owner)
	if err != nil {
		return nil, err
	}
	return targets.plan(snapshot, id)
}

func (a apiConnectionAPI) assignmentProfiles(ctx context.Context, owner string) ([]environment.Profile, error) {
	if a.profiles == nil {
		return nil, apiconnections.ErrInvalid
	}
	return a.profiles.ListEnvironmentProfiles(ctx, owner)
}

func (t membershipTargets) plan(snapshot assignmentSnapshot, id string) ([]connectionAssignment, error) {
	planner := membershipPlanner{targets: t, id: id, live: snapshot.live, assignments: []connectionAssignment{}}
	for _, profile := range snapshot.profiles {
		if err := planner.include(profile); err != nil {
			return nil, err
		}
	}
	if len(t.wanted) != 0 {
		return nil, apiconnections.ErrInvalid
	}
	return planner.assignments, nil
}

func (p *membershipPlanner) include(profile environment.Profile) error {
	chosen, mentioned := p.targets.wanted[profile.ID]
	if p.targets.delta && !mentioned {
		return nil
	}
	delete(p.targets.wanted, profile.ID)
	// Unchanged membership of the edited ID is not an assignment write: stale
	// IDs of deleted connections are pruned only together with a real change.
	if slices.Contains(profile.APIConnectionIDs, p.id) == chosen {
		return nil
	}
	if _, err := assignmentIDs(profile, p.id, chosen, p.live); err != nil {
		return &profileAssignmentError{name: profile.Name, cause: err}
	}
	p.assignments = append(p.assignments, connectionAssignment{profile, chosen, p.live})
	return nil
}
