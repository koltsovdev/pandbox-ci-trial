package installation

import (
	"cmp"
	"errors"
	"slices"
	"strings"

	"github.com/koltsovdev/pandbox/internal/session"
)

var (
	ErrInvalidOwnerView  = errors.New("invalid owner view")
	ErrOwnerViewConflict = errors.New("owner view revision conflict")
)

const maxCollapsedSections = 200

// The feed sources an owner may hide, and the sidebar choices.
var (
	ownerFeedSources = []string{"primary", "peer", "input", "tools", "peers", "sandbox", "system"}
	sessionSorts     = []string{"activity", "name"}
	sessionShows     = []string{"all", "pairs", "solo"}
	viewGroupModes   = []string{"repository", "groups", "none"}
	sessionOrders    = []string{"activity", "created", "name"}
)

type OwnerView struct {
	HiddenFeedSources []string `json:"hidden_feed_sources" bson:"hidden_feed_sources"`
	GroupByRepository bool     `json:"group_by_repository" bson:"group_by_repository"`
	SessionSort       string   `json:"session_sort" bson:"session_sort"`
	SessionShow       string   `json:"session_show" bson:"session_show"`
	SessionGroup      string   `json:"session_group" bson:"session_group"`
	SessionOrder      string   `json:"session_order" bson:"session_order"`
	ShowAutomatic     bool     `json:"show_automatic" bson:"show_automatic"`
	CollapsedSections []string `json:"collapsed_sections" bson:"collapsed_sections"`
}

type OwnerViewSettings struct {
	Revision int64      `json:"revision" bson:"revision"`
	View     *OwnerView `json:"view,omitempty" bson:"view,omitempty"`
}

func legacyGroup(byRepository bool) string {
	if byRepository {
		return "repository"
	}
	return "none"
}

// WithDefaults reads records written before the extended sidebar settings.
func (view OwnerView) WithDefaults() OwnerView {
	view.SessionSort = cmp.Or(view.SessionSort, "activity")
	view.SessionGroup = cmp.Or(view.SessionGroup, legacyGroup(view.GroupByRepository))
	view.SessionOrder = cmp.Or(view.SessionOrder, view.SessionSort)
	if view.CollapsedSections == nil {
		view.CollapsedSections = []string{}
	}
	return view
}

// Older clients can echo an unchanged new field while editing its legacy
// counterpart. Compare both against the same revision before saving either.
func resolveMode(current, requested, oldCurrent, oldRequested string) string {
	if requested != current {
		return requested
	}
	if oldRequested != oldCurrent {
		return oldRequested
	}
	return current
}

func (view *OwnerView) Reconcile(previous OwnerView) {
	view.SessionGroup = resolveMode(previous.SessionGroup, view.SessionGroup, legacyGroup(previous.GroupByRepository), legacyGroup(view.GroupByRepository))
	view.SessionOrder = resolveMode(previous.SessionOrder, view.SessionOrder, previous.SessionSort, view.SessionSort)
	view.GroupByRepository = view.SessionGroup == "repository"
	view.SessionSort = view.SessionOrder
	if view.SessionOrder == "created" {
		view.SessionSort = "activity"
	}
	if n := len(view.CollapsedSections); n > maxCollapsedSections {
		view.CollapsedSections = view.CollapsedSections[n-maxCollapsedSections:]
	}
}

func validSection(key string) bool {
	if len(key) > 300 {
		return false
	}
	switch key {
	case "no_repository", "repository_unavailable", "other":
		return true
	}
	kind, id, _ := strings.Cut(key, ":")
	return kind == "repository" && session.SafeRepositoryPath(id) != "" || kind == "group" && validSessionGroupID(id)
}

func (view OwnerView) Valid() bool {
	if !slices.Contains(sessionSorts, view.SessionSort) || !slices.Contains(sessionShows, view.SessionShow) ||
		!slices.Contains(viewGroupModes, view.SessionGroup) || !slices.Contains(sessionOrders, view.SessionOrder) {
		return false
	}
	if view.HiddenFeedSources == nil || len(view.HiddenFeedSources) > len(ownerFeedSources) {
		return false
	}
	seen := make(map[string]bool, len(view.HiddenFeedSources))
	for _, source := range view.HiddenFeedSources {
		if !slices.Contains(ownerFeedSources, source) || seen[source] {
			return false
		}
		seen[source] = true
	}
	for _, key := range view.CollapsedSections {
		if !validSection(key) || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}
