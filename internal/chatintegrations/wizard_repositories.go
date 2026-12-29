package chatintegrations

import (
	"context"
	"errors"
	"fmt"

	"github.com/koltsovdev/pandbox/internal/repositories"
	"github.com/koltsovdev/pandbox/internal/session"
)

// WizardAccessReason returns the shared reason shown when a wizard access check
// or a creation that did not start fails.
func WizardAccessReason(err error) string {
	var full *session.SandboxLimitError
	switch {
	case errors.As(err, &full):
		remedy := "delete a sandbox or raise the maximum in Settings → Resources"
		if full.Limit >= session.MaxSandboxLimit {
			remedy = "delete a sandbox to create another"
		}
		return fmt.Sprintf("the sandbox maximum of %d is reached; %s", full.Limit, remedy)
	case errors.Is(err, context.DeadlineExceeded):
		return "request timed out"
	case errors.Is(err, repositories.ErrNotConnected):
		return "provider is not connected"
	case errors.Is(err, repositories.ErrNotFound):
		return "repository is unavailable"
	case errors.Is(err, repositories.ErrRejected):
		return "provider refused the request"
	case errors.Is(err, repositories.ErrUnavailable):
		return "repository providers are unavailable"
	default:
		return "connection failed"
	}
}

// RepositorySourceLabel formats a repository provider name for chat wizards.
func RepositorySourceLabel(source string) string {
	switch source {
	case repositories.SourceGitLab:
		return "GitLab"
	case repositories.SourceGitHub:
		return "GitHub"
	default:
		return source
	}
}

// RepositoryLabel formats a repository and its provider for chat wizards.
func RepositoryLabel(repo repositories.Repository) string {
	return repo.PathWithNamespace + " · " + RepositorySourceLabel(repo.Source)
}
