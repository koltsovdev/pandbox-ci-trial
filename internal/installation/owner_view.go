package installation

import (
	"errors"
	"slices"
)

var (
	ErrInvalidOwnerView  = errors.New("invalid owner view")
	ErrOwnerViewConflict = errors.New("owner view revision conflict")
)

// The browser feed sources an owner may hide, and the sidebar choices.
var (
	ownerFeedSources = []string{"primary", "peer", "input", "tools", "peers", "sandbox", "system"}
	sessionSorts     = []string{"activity", "name"}
	sessionShows     = []string{"all", "pairs", "solo"}
)

type OwnerView struct {
	HiddenFeedSources []string `json:"hidden_feed_sources" bson:"hidden_feed_sources"`
	GroupByRepository bool     `json:"group_by_repository" bson:"group_by_repository"`
	SessionSort       string   `json:"session_sort,omitempty" bson:"session_sort,omitempty"`
	SessionShow       string   `json:"session_show" bson:"session_show"`
}

type OwnerViewSettings struct {
	Revision int64      `json:"revision" bson:"revision"`
	View     *OwnerView `json:"view,omitempty" bson:"view,omitempty"`
}

func (view OwnerView) Valid() bool {
	if view.SessionSort != "" && !slices.Contains(sessionSorts, view.SessionSort) {
		return false
	}
	if !slices.Contains(sessionShows, view.SessionShow) {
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
	return true
}
