package provisioning

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/installation"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// Both budgets fit inside the controller's 10 s materialization context: a
// check that cannot finish there is retried as a whole step.
const (
	gitIdentityCheckTimeout = 10 * time.Second
	gitHubLoginTimeout      = 3 * time.Second
)

// GitIdentitySource is the owner's Git identity setting. Without one, every
// sandbox gets the default identity.
type GitIdentitySource interface {
	LoadGitIdentity(context.Context, string) (installation.GitIdentitySettings, error)
}

// GitHubAccount is optional: the login of a GitHub token, written next to the
// token so gh names its account.
type GitHubAccount interface {
	TokenLogin(context.Context, string) (string, error)
}

// materializeSandboxUser is the one path both entry points take: the owner's
// Git identity is read before any file is written, the credential files
// follow, then ~/.gitconfig, then Git in the sandbox must see the identity.
func (w Workspace) materializeSandboxUser(ctx context.Context, record session.Record, plan session.PreparationPlan, home string) (session.MaterializedWorkspace, error) {
	identity, err := w.gitIdentity(ctx, record.OwnerID)
	if err != nil {
		return session.MaterializedWorkspace{}, err
	}
	access, gitLabTrust, err := w.materializeCredentialFiles(ctx, record, plan, home)
	if err != nil {
		return session.MaterializedWorkspace{}, err
	}
	// ~/.gitconfig is Git's global level: a repository's own user.name and
	// user.email still override it, while GIT_AUTHOR_* variables would
	// override the repository. HOME exists in every sandbox image, unlike
	// ~/.config/git, and the sandbox file writer creates no directories. The
	// identity and the optional GitLab trust share this one write.
	if err := w.Runtime.PutFile(ctx, durableWorkspaceIdentity(record), home+"/.gitconfig", []byte(gitIdentityConfig(identity)+gitLabTrust), 0o600); err != nil {
		return session.MaterializedWorkspace{}, fmt.Errorf("materialize Git configuration: %w", err)
	}
	if err := w.verifyGitIdentity(ctx, record); err != nil {
		return session.MaterializedWorkspace{}, err
	}
	return session.MaterializedWorkspace{GitAccess: access, GitIdentity: &session.GitIdentity{Name: identity.Name, Email: identity.Email}}, nil
}

// gitIdentity is the owner's effective Git identity. Every sandbox gets one,
// with or without a repository, so a commit never stops at an unknown author.
func (w Workspace) gitIdentity(ctx context.Context, owner string) (installation.GitIdentity, error) {
	if w.GitIdentity == nil {
		return installation.DefaultGitIdentity(), nil
	}
	settings, err := w.GitIdentity.LoadGitIdentity(ctx, owner)
	if err != nil {
		return installation.GitIdentity{}, fmt.Errorf("load Git identity: %w", err)
	}
	identity := settings.Effective()
	if err := installation.ValidateGitIdentity(identity); err != nil {
		return installation.GitIdentity{}, fmt.Errorf("%w: the Git identity in Account settings is invalid", session.ErrPermanentProvisioning)
	}
	return identity, nil
}

// verifyGitIdentity proves that Git in the sandbox, as the sandbox user, can
// name both the author and the committer of a commit.
func (w Workspace) verifyGitIdentity(ctx context.Context, record session.Record) error {
	for _, variable := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		result, err := w.run(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "var", variable}, WorkingDir: "/workspace", Timeout: gitIdentityCheckTimeout})
		if err != nil {
			return fmt.Errorf("verify Git identity: %w", err)
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("%w: Git in the sandbox cannot determine the commit author (git var %s exited with code %d)", session.ErrPermanentProvisioning, variable, result.ExitCode)
		}
	}
	return nil
}

// gitHubLoginPattern is GitHub's account name syntax.
var gitHubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

// gitHubLogin names the account of the GitHub token being written for gh. It
// is cosmetic: gh works without it, so a slow or failed lookup leaves it out.
func (w Workspace) gitHubLogin(ctx context.Context, token string) string {
	account, ok := w.GitHub.(GitHubAccount)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, gitHubLoginTimeout)
	defer cancel()
	login, err := account.TokenLogin(ctx, token)
	if err != nil || !gitHubLoginPattern.MatchString(login) {
		return ""
	}
	return login
}

// gitIdentityConfig is a Git configuration file with the user section. The
// values are validated single-line text; quoting keeps "#", ";" and edge
// spaces literal, and only the backslash and quote need escapes.
func gitIdentityConfig(identity installation.GitIdentity) string {
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return "[user]\n\tname = \"" + quote.Replace(identity.Name) + "\"\n\temail = \"" + quote.Replace(identity.Email) + "\"\n"
}
