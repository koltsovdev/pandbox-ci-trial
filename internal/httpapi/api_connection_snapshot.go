package httpapi

import (
	"context"
	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/environment"
)

type assignmentSnapshot struct {
	profiles []environment.Profile
	live     map[string]bool
}

func (a apiConnectionAPI) assignmentSnapshot(ctx context.Context, owner string) (assignmentSnapshot, error) {
	profiles, err := a.assignmentProfiles(ctx, owner)
	if err != nil {
		return assignmentSnapshot{}, err
	}
	live, err := a.liveConnectionIDs(ctx)
	return assignmentSnapshot{profiles, live}, err
}

func (a apiConnectionAPI) liveAssignments(ctx context.Context, ids []string) ([]string, error) {
	live, err := a.liveConnectionIDs(ctx)
	if err != nil {
		return nil, err
	}
	return filterLiveAssignments(ids, live)
}
func (a apiConnectionAPI) liveConnectionIDs(ctx context.Context) (map[string]bool, error) {
	all, err := a.service.List(ctx)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, c := range all {
		live[c.ID] = true
	}
	return live, nil
}
func filterLiveAssignments(ids []string, live map[string]bool) ([]string, error) {
	result := []string{}
	seen := map[string]bool{}
	for _, id := range ids {
		if !apiconnections.ValidID(id) || seen[id] {
			return nil, apiconnections.ErrInvalid
		}
		seen[id] = true
		// Remember deleted IDs so a CAS retry only checks newly observed IDs.
		if _, known := live[id]; !known {
			live[id] = false
		}
		if live[id] {
			result = append(result, id)
		}
	}
	return result, apiconnections.ValidateAssignments(result)
}

func (a apiConnectionAPI) observeConcurrentConnections(ctx context.Context, profile environment.Profile, live map[string]bool) error {
	unknown := []string{}
	for _, id := range profile.APIConnectionIDs {
		if _, known := live[id]; !known {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	connections, err := a.service.Describe(ctx, unknown)
	if err != nil {
		return err
	}
	for _, id := range unknown {
		live[id] = false
	}
	for _, connection := range connections {
		live[connection.ID] = true
	}
	return nil
}
