package mobileview

import "github.com/koltsovdev/pandbox/internal/installation"

type OwnerViewSettings struct {
	Revision int64      `json:"revision"`
	View     *OwnerView `json:"view,omitempty"`
}

type OwnerView struct {
	HiddenFeedSources []string `json:"hidden_feed_sources"`
	GroupByRepository bool     `json:"group_by_repository"`
	SessionSort       string   `json:"session_sort"`
	SessionShow       string   `json:"session_show"`
	SessionGroup      string   `json:"session_group"`
	SessionOrder      string   `json:"session_order"`
	ShowAutomatic     bool     `json:"show_automatic"`
	CollapsedSections []string `json:"collapsed_sections"`
}

func ProjectOwnerView(settings installation.OwnerViewSettings) OwnerViewSettings {
	result := OwnerViewSettings{Revision: settings.Revision}
	if v := settings.View; v != nil {
		result.View = &OwnerView{
			HiddenFeedSources: append([]string{}, v.HiddenFeedSources...),
			GroupByRepository: v.GroupByRepository, SessionSort: v.SessionSort, SessionShow: v.SessionShow,
			SessionGroup: v.SessionGroup, SessionOrder: v.SessionOrder, ShowAutomatic: v.ShowAutomatic,
			CollapsedSections: append([]string{}, v.CollapsedSections...),
		}
	}
	return result
}
