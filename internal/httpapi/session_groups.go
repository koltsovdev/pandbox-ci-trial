package httpapi

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/koltsovdev/pandbox/internal/auth"
	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/workspace"
)

type SessionGroupsStore interface {
	LoadSessionGroups(context.Context, string) (installation.SessionGroupSettings, error)
	SaveSessionGroups(context.Context, string, int64, []installation.SessionGroup) (installation.SessionGroupSettings, error)
	GroupableSessionIDs(context.Context, string) ([]string, error)
}

// A read can hide deleted sessions without modifying the saved revision.
func liveSessionGroups(ctx context.Context, store SessionGroupsStore, owner string, groups []installation.SessionGroup) ([]installation.SessionGroup, error) {
	if !slices.ContainsFunc(groups, func(group installation.SessionGroup) bool { return len(group.SessionIDs) != 0 }) {
		return groups, nil
	}
	ids, err := store.GroupableSessionIDs(ctx, owner)
	if err != nil {
		return nil, err
	}
	live := make(map[string]bool, len(ids))
	for _, id := range ids {
		live[id] = true
	}
	filtered := slices.Clone(groups)
	for i, group := range groups {
		kept := make([]string, 0, len(group.SessionIDs))
		for _, id := range group.SessionIDs {
			if live[id] {
				kept = append(kept, id)
			}
		}
		filtered[i].SessionIDs = kept
	}
	return filtered, nil
}

func registerSessionGroups(mux routes, api authAPI, store SessionGroupsStore, streams *workspace.Manager) {
	setting := ownerSetting[installation.SessionGroupSettings]{
		path: "/v1/settings/session-groups", title: "Session groups", load: store.LoadSessionGroups,
		unavailableCode: "session_groups_unavailable",
	}
	mux.HandleFunc("GET "+setting.path, api.authorizeOwnerBrowserOrMobile(setting.title, func(w http.ResponseWriter, r *http.Request, owner string) {
		value, err := setting.load(r.Context(), owner)
		if err == nil {
			value.Groups, err = liveSessionGroups(r.Context(), store, owner, value.Groups)
		}
		setting.respond(w, r, value, err)
	}))
	save := func(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
		var input struct {
			Revision *int64                      `json:"expected_revision"`
			Groups   []installation.SessionGroup `json:"groups"`
		}
		// Allow 1000 session IDs and 50 fully escaped Unicode names.
		if !decodeJSONLimit(w, r, &input, 128<<10) {
			return
		}
		if input.Revision == nil || *input.Revision < 0 || installation.NormalizeSessionGroups(input.Groups) != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_groups", "Provide valid session groups and their expected revision.")
			return
		}
		owner := principal.Owner.ID
		groups, err := liveSessionGroups(r.Context(), store, owner, input.Groups)
		if err != nil {
			setting.respond(w, r, installation.SessionGroupSettings{}, err)
			return
		}
		if principal.Device != nil {
			if refusal := api.recheckDevice(r, principal); refusal != nil {
				refusal.write(w)
				return
			}
		}
		saved, err := store.SaveSessionGroups(r.Context(), owner, *input.Revision, groups)
		if errors.Is(err, installation.ErrSessionGroupsConflict) {
			writeAPIError(w, http.StatusConflict, "revision_conflict", "Session groups changed in another session.")
			return
		}
		if err == nil && streams != nil {
			streams.NotifySessionGroups(owner, saved.Revision)
		}
		setting.respond(w, r, saved, err)
	}
	browser := api.mutation(api.authorizeOwnerPrincipal(setting.title, save))
	mux.HandleFunc("PUT "+setting.path, principalOrMobile(browser, save))
}
