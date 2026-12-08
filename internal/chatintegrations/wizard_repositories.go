package chatintegrations

import (
	"context"
	"errors"

	"github.com/koltsovdev/pandbox/internal/repositories"
)

// WizardAccessReason returns the shared reason shown when a wizard access check fails.
func WizardAccessReason(err error) string {
	switch {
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
