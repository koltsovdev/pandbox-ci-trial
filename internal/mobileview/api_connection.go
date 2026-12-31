package mobileview

import "github.com/koltsovdev/pandbox/internal/apiconnections"

// APIConnection is a saved API connection as a device chooses it for an
// environment. Its address, documentation and token state stay in the browser.
type APIConnection struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func FromAPIConnections(connections []apiconnections.Connection) []APIConnection {
	views := make([]APIConnection, 0, len(connections))
	for _, connection := range connections {
		views = append(views, APIConnection{ID: connection.ID, Name: connection.Name})
	}
	return views
}
