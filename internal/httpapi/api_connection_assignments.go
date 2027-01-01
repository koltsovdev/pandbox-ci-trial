package httpapi

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/koltsovdev/pandbox/internal/apiconnections"
	"github.com/koltsovdev/pandbox/internal/environment"
)

const assignmentAttempts = 5

type profileAssignmentError struct {
	name      string
	cause     error
	committed bool
}

func (e *profileAssignmentError) Error() string {
	if !e.committed {
		if errors.Is(e.cause, apiconnections.ErrInvalid) {
			return fmt.Sprintf("Profile %q allows at most eight API connections. Nothing was saved; review its assignments.", e.name)
		}
		return fmt.Sprintf("Assignments for profile %q could not be checked. Nothing was saved; try again.", e.name)
	}
	if errors.Is(e.cause, apiconnections.ErrInvalid) {
		return fmt.Sprintf("Profile %q allows at most eight API connections. Reload and review its assignments.", e.name)
	}
	return fmt.Sprintf("Assignments for profile %q could not be saved. Some settings may have been saved; reload and review them before retrying.", e.name)
}
func (e *profileAssignmentError) Unwrap() error { return e.cause }

type connectionAssignment struct {
	profile  environment.Profile
	selected bool
	live     map[string]bool
}

func assignmentIDs(profile environment.Profile, id string, selected bool, live map[string]bool) ([]string, error) {
	ids, err := filterLiveAssignments(profile.APIConnectionIDs, live)
	if err != nil {
		return nil, err
	}
	if !selected {
		ids = slices.DeleteFunc(ids, func(value string) bool { return value == id })
	}
	if selected && !slices.Contains(ids, id) {
		ids = append(ids, id)
	}
	if len(ids) > apiconnections.MaxConnections {
		return nil, apiconnections.ErrInvalid
	}
	return ids, nil
}

// applyAssignments asks mayWrite before every write, a repeated one included.
func (a apiConnectionAPI) applyAssignments(ctx context.Context, owner, id string, plan []connectionAssignment, mayWrite func(context.Context) error) error {
	if len(plan) == 0 {
		return nil
	}
	defer func() {
		if a.invalidate != nil {
			a.invalidate(owner)
		}
	}()
	for _, item := range plan {
		if err := a.applyAssignment(ctx, owner, id, item, mayWrite); err != nil {
			return &profileAssignmentError{name: item.profile.Name, cause: err, committed: true}
		}
	}
	return nil
}
func (a apiConnectionAPI) applyAssignment(ctx context.Context, owner, id string, item connectionAssignment, mayWrite func(context.Context) error) error {
	profile := item.profile
	for range assignmentAttempts {
		ids, err := assignmentIDs(profile, id, item.selected, item.live)
		if err != nil {
			return err
		}
		if slices.Equal(ids, profile.APIConnectionIDs) {
			return nil
		}
		if err := mayWrite(ctx); err != nil {
			return err
		}
		updated, err := a.profiles.UpdateProfileAPIConnectionsCAS(ctx, owner, profile.ID, profile.APIConnectionsRevision, ids)
		if err == nil {
			a.service.RecordAssignment(updated.ID, updated.APIConnectionsRevision)
			return nil
		}
		if !errors.Is(err, environment.ErrProfileConflict) {
			return err
		}
		profile, err = a.profiles.EnvironmentProfile(ctx, owner, profile.ID)
		if err != nil {
			return err
		}
		if err := a.observeConcurrentConnections(ctx, profile, item.live); err != nil {
			return err
		}
	}
	return environment.ErrProfileConflict
}
