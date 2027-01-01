package mobileview

import "github.com/koltsovdev/pandbox/internal/apiconnections"

// APIConnection is a saved API connection as a device shows and edits it. Of
// its token a device learns only whether one is saved.
type APIConnection struct {
	ID              string                         `json:"id"`
	Name            string                         `json:"name"`
	BaseURL         string                         `json:"base_url"`
	Documentation   string                         `json:"documentation"`
	State           apiconnections.ConnectionState `json:"state"`
	ReasonCode      string                         `json:"reason_code,omitempty"`
	TokenConfigured bool                           `json:"token_configured"`
	Revision        int64                          `json:"revision"`
}

func FromAPIConnection(c apiconnections.Connection) APIConnection {
	return APIConnection{ID: c.ID, Name: c.Name, BaseURL: c.BaseURL, Documentation: c.Documentation,
		State: c.State, ReasonCode: c.Problem, TokenConfigured: c.TokenConfigured, Revision: c.Revision}
}

func FromAPIConnections(connections []apiconnections.Connection) []APIConnection {
	views := make([]APIConnection, 0, len(connections))
	for _, connection := range connections {
		views = append(views, FromAPIConnection(connection))
	}
	return views
}
