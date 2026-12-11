package provisioning

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/koltsovdev/pandbox/internal/agents"
	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	"github.com/koltsovdev/pandbox/internal/repositories"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type ProjectResolver interface {
	Project(context.Context, string, int64) (gitlab.Project, error)
	CredentialHost() string
}

// GitHubResolver resolves github.com repositories by numeric ID.
type GitHubResolver interface {
	Repository(context.Context, string, int64) (github.Repository, error)
}

// TrustedCAProvider is optional and supports self-hosted Git providers. The
// certificate is public trust material, never a credential, and is scoped to
// the sandbox user's Git configuration for the GitLab HTTPS authority only.
type TrustedCAProvider interface {
	TrustedCACertificate(context.Context, string) ([]byte, error)
}

// httpsAuthority is optional: the configured GitLab host with its port.
type httpsAuthority interface {
	HTTPSAuthority() string
}

type CredentialSource interface {
	Get(context.Context, string, string, string) ([]byte, error)
}

type Workspace struct {
	GitLab      ProjectResolver
	GitHub      GitHubResolver
	Credentials CredentialSource
	GitIdentity GitIdentitySource
	Runtime     appRuntime.SandboxRuntime
}

func (w Workspace) BuildPreparationPlan(ctx context.Context, record session.Record) (session.PreparationPlan, error) {
	plan := session.PreparationPlan{Version: 1, RepositoryID: record.RepositoryID}
	if has(record.Capabilities, repositories.SourceGitLab) {
		plan.CredentialProvider, plan.CredentialName = repositories.SourceGitLab, "default"
	}
	if strings.TrimSpace(record.RepositoryID) == "" {
		return plan, nil
	}
	ref, err := repositories.ParseID(record.RepositoryID)
	if err != nil {
		return session.PreparationPlan{}, fmt.Errorf("%w: repository ID is invalid", session.ErrPermanentProvisioning)
	}
	name := repositories.SourceName(ref.Source)
	if !has(record.Capabilities, ref.Source) {
		return session.PreparationPlan{}, fmt.Errorf("%w: %s capability is required for the selected repository", session.ErrPermanentProvisioning, name)
	}
	plan.CredentialProvider, plan.CredentialName = ref.Source, "default"
	var gitLab repositories.GitLabProjects
	if w.GitLab != nil {
		gitLab = w.GitLab
	}
	var gitHub repositories.GitHubRepositories
	if w.GitHub != nil {
		gitHub = w.GitHub
	}
	if record.Checkout != nil && record.RepositoryOrigin != "" {
		expected, err := url.Parse(record.RepositoryOrigin)
		if err != nil || !sameHTTPSAuthority(expected.Host, w.repositoryAuthority(ref.Source)) {
			return session.PreparationPlan{}, fmt.Errorf("%w: repository origin does not match the configured %s source", session.ErrPermanentProvisioning, name)
		}
	}
	repository, err := repositories.Resolve(ctx, gitLab, gitHub, record.OwnerID, record.RepositoryID)
	var limited *gitlab.RateLimitError
	switch {
	case errors.Is(err, repositories.ErrNotConnected):
		return session.PreparationPlan{}, fmt.Errorf("%w: %s is not connected", session.ErrPermanentProvisioning, name)
	case errors.Is(err, repositories.ErrNotFound) || errors.Is(err, repositories.ErrRejected):
		return session.PreparationPlan{}, fmt.Errorf("%w: selected %s repository is unavailable", session.ErrPermanentProvisioning, name)
	case errors.As(err, &limited):
		return session.PreparationPlan{}, &appRuntime.ProvisioningFault{
			Outcome: appRuntime.OutcomeNotDispatched, Reason: appRuntime.GitLabRateLimitedReason,
			Cause: err, RetryAfter: limited.RetryAfter(time.Now()),
		}
	case err != nil:
		return session.PreparationPlan{}, fmt.Errorf("resolve %s repository: %w", name, err)
	}
	cloneURL, err := url.Parse(repository.CloneURL)
	if err != nil || cloneURL.Scheme != "https" || cloneURL.Hostname() == "" || cloneURL.User != nil {
		return session.PreparationPlan{}, fmt.Errorf("%w: %s clone URL is invalid", session.ErrPermanentProvisioning, name)
	}
	// The GitHub token is only for github.com; refuse any other clone origin.
	if ref.Source == repositories.SourceGitHub && cloneURL.Host != github.Host {
		return session.PreparationPlan{}, fmt.Errorf("%w: GitHub clone URL is not on github.com", session.ErrPermanentProvisioning)
	}
	plan.RepositoryPath = session.SafeRepositoryPath(repository.PathWithNamespace)
	plan.RepositoryWebURL = repositoryWebURL(cloneURL, plan.RepositoryPath)
	if record.Checkout != nil {
		if !sameHTTPSAuthority(cloneURL.Host, w.repositoryAuthority(ref.Source)) || plan.RepositoryPath == "" {
			return session.PreparationPlan{}, fmt.Errorf("%w: selected %s repository identity is invalid", session.ErrPermanentProvisioning, name)
		}
		return plan, nil
	}
	plan.CloneURL, plan.DefaultBranch = repository.CloneURL, repository.DefaultBranch
	return plan, nil
}

// repositoryWebURL is the repository's page: GitLab and GitHub serve it at
// the clone URL without ".git". It is empty unless that path ends with the
// repository path, and it keeps only the clone URL's host and path.
func repositoryWebURL(clone *url.URL, path string) string {
	page, ok := strings.CutSuffix(clone.Path, ".git")
	if !ok || path == "" || !strings.HasSuffix(page, "/"+path) {
		return ""
	}
	return (&url.URL{Scheme: "https", Host: clone.Host, Path: page}).String()
}

func sameHTTPSAuthority(left, right string) bool {
	return left != "" && right != "" && strings.EqualFold(strings.TrimSuffix(left, ":443"), strings.TrimSuffix(right, ":443"))
}

func (w Workspace) repositoryAuthority(source string) string {
	if source == repositories.SourceGitHub {
		return github.Host
	}
	if scoped, ok := w.GitLab.(httpsAuthority); ok && scoped.HTTPSAuthority() != "" {
		return scoped.HTTPSAuthority()
	}
	if w.GitLab != nil {
		return w.GitLab.CredentialHost()
	}
	return ""
}

func (w Workspace) MaterializeWorkspace(ctx context.Context, record session.Record, plan session.PreparationPlan) (session.MaterializedWorkspace, error) {
	if w.Runtime == nil {
		return session.MaterializedWorkspace{}, errors.New("workspace provisioner is not initialized")
	}
	if record.RuntimeProfile == nil {
		return session.MaterializedWorkspace{}, fmt.Errorf("%w: sandbox process profile binding is missing or inconsistent", session.ErrPermanentProvisioning)
	}
	home := strings.TrimSpace(record.RuntimeProfile.Home)
	if home == "" || record.RuntimeProfile.ID != plan.TargetProfileID || record.RuntimeProfile.Digest != plan.TargetProfileDigest {
		return session.MaterializedWorkspace{}, fmt.Errorf("%w: sandbox process profile binding is missing or inconsistent", session.ErrPermanentProvisioning)
	}
	return w.materializeSandboxUser(ctx, record, plan, home)
}

// gitCredential is one source whose credential the sandbox receives.
type gitCredential struct {
	source, host, login string
	token               []byte
}

// gitCredentials loads the credential of every Git source the sandbox has a
// capability for. Only the selected repository's source is mandatory; any
// other source (for example GitLab, implied by glab in Default, next to a
// GitHub repository) is materialized when connected and skipped otherwise.
func (w Workspace) gitCredentials(ctx context.Context, record session.Record, plan session.PreparationPlan) ([]gitCredential, error) {
	required := ""
	if strings.TrimSpace(record.RepositoryID) != "" || plan.CloneURL != "" {
		source, err := repositories.SourceOf(record.RepositoryID)
		if err != nil {
			return nil, fmt.Errorf("%w: repository ID is invalid", session.ErrPermanentProvisioning)
		}
		if !has(record.Capabilities, source) {
			return nil, fmt.Errorf("%w: %s capability is required for the selected repository", session.ErrPermanentProvisioning, repositories.SourceName(source))
		}
		required = source
	}
	var granted []gitCredential
	for _, source := range []string{repositories.SourceGitLab, repositories.SourceGitHub} {
		if !has(record.Capabilities, source) {
			continue
		}
		name := repositories.SourceName(source)
		credential := gitCredential{source: source, host: github.Host, login: "x-access-token"}
		if source == repositories.SourceGitLab {
			credential.login = "oauth2"
			credential.host = ""
			if w.GitLab != nil {
				credential.host = w.GitLab.CredentialHost()
			}
		}
		if w.Credentials == nil {
			return nil, errors.New("workspace credential source is not initialized")
		}
		value, err := w.Credentials.Get(ctx, record.OwnerID, source, "default")
		switch {
		case errors.Is(err, credentials.ErrNotFound) && source == required:
			return nil, fmt.Errorf("%w: %s is not connected", session.ErrPermanentProvisioning, name)
		case errors.Is(err, credentials.ErrNotFound):
			// Installing a CLI does not authorize its source. Without a
			// stored credential, write no files and grant nothing.
			continue
		case err != nil:
			return nil, fmt.Errorf("%s credential is unavailable", name)
		}
		if len(value) == 0 || strings.ContainsAny(string(value), "\r\n \t") {
			return nil, fmt.Errorf("%w: %s credential has invalid characters", session.ErrPermanentProvisioning, name)
		}
		if credential.host == "" {
			if source == required {
				return nil, fmt.Errorf("%w: %s is not configured", session.ErrPermanentProvisioning, name)
			}
			continue
		}
		credential.token = value
		granted = append(granted, credential)
	}
	return granted, nil
}

// materializeCredentialFiles is the only implementation of the sandbox-user
// credential layout. It returns the granted Git access and the GitLab trust
// section for ~/.gitconfig, which materializeSandboxUser writes once.
func (w Workspace) materializeCredentialFiles(ctx context.Context, record session.Record, plan session.PreparationPlan, home string) ([]session.GitAccess, string, error) {
	usesCodex := hasTool(record.Tools, agents.Codex)
	workspace := durableWorkspaceIdentity(record)
	configHome := home + "/.config"
	codexHome := home + "/.codex"
	if record.RuntimeProfile != nil {
		if record.RuntimeProfile.ConfigHome != "" {
			configHome = record.RuntimeProfile.ConfigHome
		}
		if record.RuntimeProfile.CodexHome != "" {
			codexHome = record.RuntimeProfile.CodexHome
		}
	}
	granted, err := w.gitCredentials(ctx, record, plan)
	if err != nil {
		return nil, "", err
	}
	access := make([]session.GitAccess, 0, len(granted))
	netrc, gitLabTrust := "", ""
	for _, credential := range granted {
		entry := session.GitAccess{Source: credential.source, Host: credential.host}
		switch credential.source {
		case repositories.SourceGitLab:
			if gitLabTrust, err = w.materializeGitLabTrust(ctx, record, home); err != nil {
				return nil, "", err
			}
			if hasTool(record.Tools, "gitlab-cli") {
				if err := w.Runtime.PutFile(ctx, workspace, configHome+"/glab-cli/config.yml", []byte(glabConfig(credential.host, string(credential.token))), 0o600); err != nil {
					return nil, "", fmt.Errorf("materialize GitLab CLI credential: %w", err)
				}
				entry.CLI = "glab"
			}
		case repositories.SourceGitHub:
			// gh reads hosts.yml; no GH_TOKEN enters the environment.
			if hasTool(record.Tools, "github-cli") {
				hosts := ghHosts(credential.host, string(credential.token), w.gitHubLogin(ctx, string(credential.token)))
				if err := w.Runtime.PutFile(ctx, workspace, configHome+"/gh/hosts.yml", []byte(hosts), 0o600); err != nil {
					return nil, "", fmt.Errorf("materialize GitHub CLI credential: %w", err)
				}
				entry.CLI = "gh"
			}
		}
		// Each entry uses its source's configured host, never the clone URL's
		// host, so no token is offered to another origin.
		netrc += fmt.Sprintf("machine %s\nlogin %s\npassword %s\n", credential.host, credential.login, credential.token)
		access = append(access, entry)
	}
	if usesCodex {
		if err := w.Runtime.PutFile(ctx, workspace, codexHome+"/config.toml", []byte(codexConfig(record.Tools)), 0o600); err != nil {
			return nil, "", err
		}
	}
	if hasTool(record.Tools, agents.Claude) {
		for path, config := range claudeConfig(record.Tools) {
			if err := w.Runtime.PutFile(ctx, workspace, home+path, config, 0o600); err != nil {
				return nil, "", fmt.Errorf("materialize Claude configuration: %w", err)
			}
		}
	}
	if netrc != "" {
		if err := w.Runtime.PutFile(ctx, workspace, home+"/.netrc", []byte(netrc), 0o600); err != nil {
			return nil, "", err
		}
	}
	return access, gitLabTrust, nil
}

// materializeGitLabTrust writes the optional GitLab CA and returns the Git
// configuration section that scopes it to the configured GitLab HTTPS
// authority (port included). A global sslCAInfo would replace the system
// roots for every host, including github.com.
func (w Workspace) materializeGitLabTrust(ctx context.Context, record session.Record, home string) (string, error) {
	provider, ok := w.GitLab.(TrustedCAProvider)
	if !ok {
		return "", nil
	}
	certificate, err := provider.TrustedCACertificate(ctx, record.OwnerID)
	if err != nil {
		return "", fmt.Errorf("load Git provider CA: %w", err)
	}
	if len(certificate) == 0 {
		return "", nil
	}
	if len(certificate) > 64<<10 {
		return "", fmt.Errorf("%w: Git provider CA is too large", session.ErrPermanentProvisioning)
	}
	block, remainder := pem.Decode(certificate)
	if block == nil || block.Type != "CERTIFICATE" || len(strings.TrimSpace(string(remainder))) != 0 {
		return "", fmt.Errorf("%w: Git provider CA is invalid", session.ErrPermanentProvisioning)
	}
	if _, err := x509.ParseCertificate(block.Bytes); err != nil {
		return "", fmt.Errorf("%w: Git provider CA is invalid", session.ErrPermanentProvisioning)
	}
	authority := w.repositoryAuthority(repositories.SourceGitLab)
	if authority == "" || strings.ContainsAny(authority, "\"\\\r\n/ ") {
		return "", fmt.Errorf("%w: GitLab address is invalid", session.ErrPermanentProvisioning)
	}
	caPath := home + "/.pandbox-git-provider-ca.pem"
	if err := w.Runtime.PutFile(ctx, durableWorkspaceIdentity(record), caPath, certificate, 0o600); err != nil {
		return "", fmt.Errorf("materialize Git provider CA: %w", err)
	}
	return "[http \"https://" + authority + "/\"]\n\tsslCAInfo = " + strconv.Quote(caPath) + "\n", nil
}

func (w Workspace) Prepare(ctx context.Context, record session.Record) error {
	if w.Runtime == nil {
		return errors.New("workspace provisioner is not initialized")
	}
	plan, err := w.BuildPreparationPlan(ctx, record)
	if err != nil {
		return err
	}
	home := ""
	if record.RuntimeProfile != nil {
		home = strings.TrimSpace(record.RuntimeProfile.Home)
	}
	if home == "" {
		home = "/home/sandbox"
	}
	if _, err := w.materializeSandboxUser(ctx, record, plan, home); err != nil {
		return err
	}
	if plan.CloneURL == "" {
		return nil
	}
	check, _ := w.run(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "-C", "/workspace/repo", "rev-parse", "--is-inside-work-tree"}, WorkingDir: "/workspace", Timeout: 10 * time.Second})
	if check.ExitCode == 0 && strings.TrimSpace(string(check.Stdout)) == "true" {
		return nil
	}
	result, err := w.run(ctx, record, appRuntime.RunRequest{ContainerID: record.ContainerID, Argv: []string{"git", "clone", "--branch", plan.DefaultBranch, "--", plan.CloneURL, "/workspace/repo"}, WorkingDir: "/workspace", Timeout: 2 * time.Minute})
	if err != nil {
		return fmt.Errorf("clone repository: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("clone repository exited with code %d", result.ExitCode)
	}
	return nil
}

func (w Workspace) run(ctx context.Context, record session.Record, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	agentRuntime, ok := w.Runtime.(appRuntime.AgentRuntime)
	if !ok {
		return w.Runtime.Run(ctx, request)
	}
	expected := record.RuntimeIdentity()
	bridge, err := agentRuntime.OpenAgent(ctx, expected)
	if err != nil {
		return appRuntime.RunResult{}, err
	}
	expected.RuntimeIncarnation = bridge.Identity().Incarnation
	if err := bridge.Close(); err != nil {
		return appRuntime.RunResult{}, err
	}
	return appRuntime.RunManaged(ctx, agentRuntime, expected, request)
}

func codexConfig(selected []session.Tool) string {
	approvalPolicy := "on-request"
	sandboxMode := "workspace-write"
	hideFullAccessWarning := false
	for _, tool := range selected {
		if tool.Name == agents.Codex && tool.FullAccess {
			approvalPolicy = "never"
			sandboxMode = "danger-full-access"
			hideFullAccessWarning = true
			break
		}
	}
	config := "check_for_update_on_startup = false\n" +
		"sandbox_mode = \"" + sandboxMode + "\"\n" +
		"approval_policy = \"" + approvalPolicy + "\"\n"
	if hideFullAccessWarning {
		config += "\n[notice]\nhide_full_access_warning = true\n"
	}
	return config
}

// Trust only the workspace selected for this sandbox. Tool permissions remain
// independent of first-run onboarding and follow the persisted creation choice.
func claudeConfig(selected []session.Tool) map[string][]byte {
	fullAccess := false
	for _, tool := range selected {
		if tool.Name == agents.Claude {
			fullAccess = tool.FullAccess
		}
	}
	mode := "default"
	if fullAccess {
		mode = "bypassPermissions"
	}
	state, _ := json.Marshal(map[string]any{
		"hasCompletedOnboarding": true,
		// The permission choice was already made in Pandbox's creation dialog.
		"hasSeenAutoDefaultNudge": true,
		"theme":                   "dark",
		"projects": map[string]any{"/workspace/repo": map[string]bool{
			"hasTrustDialogAccepted":        true,
			"hasCompletedProjectOnboarding": true,
		}},
	})
	settings, _ := json.Marshal(map[string]any{
		"permissions":                       map[string]string{"defaultMode": mode},
		"skipDangerousModePermissionPrompt": fullAccess,
	})
	return map[string][]byte{"/.claude.json": state, "/.claude/settings.json": settings}
}

func glabConfig(host, token string) string {
	return "hosts:\n  " + strconv.Quote(host) + ":\n" +
		"    api_host: " + strconv.Quote(host) + "\n" +
		"    api_protocol: https\n" +
		"    git_protocol: https\n" +
		"    token: " + strconv.Quote(token) + "\n" +
		"    use_keyring: false\n" +
		"check_update: false\n"
}

// ghHosts is gh's hosts.yml for one host. Without a config.yml, gh uses its
// current config schema version, so no migration rewrites this file. The
// login, when known, is the account gh auth status names.
func ghHosts(host, token, login string) string {
	hosts := strconv.Quote(host) + ":\n"
	if login != "" {
		hosts += "    user: " + strconv.Quote(login) + "\n"
	}
	return hosts +
		"    oauth_token: " + strconv.Quote(token) + "\n" +
		"    git_protocol: https\n"
}

func has(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func durableWorkspaceIdentity(record session.Record) appRuntime.Sandbox {
	return record.RuntimeIdentity()
}

func hasTool(values []session.Tool, target string) bool {
	for _, value := range values {
		if value.Name == target {
			return true
		}
	}
	return false
}

var _ CredentialSource = (*credentials.Service)(nil)
