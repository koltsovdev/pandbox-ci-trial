package gitlab

import (
	"context"

	"github.com/koltsovdev/pandbox/internal/credentials"
)

type CredentialTokenSource struct{ Credentials *credentials.Service }

func (source CredentialTokenSource) GitLabToken(ctx context.Context, ownerID string) (string, error) {
	value, err := source.Credentials.Get(ctx, ownerID, "gitlab", "default")
	return string(value), err
}
