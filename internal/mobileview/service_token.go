package mobileview

import (
	"time"

	"github.com/koltsovdev/pandbox/internal/auth"
)

// ServiceToken is a token of the Pandbox API as a device lists it: never the
// token, its hash or a part of either.
type ServiceToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// FromServiceTokens leaves out the revoked ones.
func FromServiceTokens(tokens []auth.ServiceToken) []ServiceToken {
	views := make([]ServiceToken, 0, len(tokens))
	for _, token := range tokens {
		if token.RevokedAt != nil {
			continue
		}
		scopes := token.Scopes
		if scopes == nil {
			scopes = []string{}
		}
		views = append(views, ServiceToken{ID: token.ID, Name: token.Name, Scopes: scopes, CreatedAt: token.CreatedAt, LastUsedAt: token.LastUsedAt})
	}
	return views
}
