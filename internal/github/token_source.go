package github

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type CredentialTokenSource struct{ Credentials *credentials.Service }

func (source CredentialTokenSource) GitHubToken(ctx context.Context, ownerID string) (string, error) {
	value, err := source.Credentials.Get(ctx, ownerID, "github", "default")
	return string(value), err
}
