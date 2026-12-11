package provisioning

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/koltsovdev/pandbox/internal/installation"
	"github.com/koltsovdev/pandbox/internal/session"
)

type savedGitIdentity struct {
	settings installation.GitIdentitySettings
	err      error
	owners   []string
}

func (s *savedGitIdentity) LoadGitIdentity(_ context.Context, owner string) (installation.GitIdentitySettings, error) {
	s.owners = append(s.owners, owner)
	return s.settings, s.err
}

func TestEveryWorkspaceGetsTheOwnersGitIdentityInGitsGlobalConfig(t *testing.T) {
	runtime := &workspaceRuntime{}
	identities := &savedGitIdentity{settings: installation.GitIdentitySettings{Name: "Claude Code via Pandbox", Email: "bot@example.com", Revision: 2}}
	workspace := Workspace{GitLab: authorityGitLab{ca: testCertificate(t)}, Credentials: storedCredentials{"gitlab/default": "gl_token"}, GitIdentity: identities, Runtime: runtime}
	record, plan := boundRecord(session.Record{Capabilities: []string{"gitlab"}})
	materialized, err := workspace.MaterializeWorkspace(context.Background(), record, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(identities.owners, []string{"owner"}) {
		t.Fatalf("identity read for %v", identities.owners)
	}
	if materialized.GitIdentity == nil || *materialized.GitIdentity != (session.GitIdentity{Name: "Claude Code via Pandbox", Email: "bot@example.com"}) {
		t.Fatalf("returned identity = %+v", materialized.GitIdentity)
	}
	// Git's global file in HOME, written once with the GitLab trust section.
	const path = "/home/sandbox/.gitconfig"
	want := "[user]\n\tname = \"Claude Code via Pandbox\"\n\temail = \"bot@example.com\"\n" +
		"[http \"https://gitlab.example:8443/\"]\n\tsslCAInfo = \"/home/sandbox/.pandbox-git-provider-ca.pem\"\n"
	if config := string(fileContent(runtime.files, path)); config != want {
		t.Fatalf("git config = %q", config)
	}
	writes := 0
	for _, file := range runtime.files {
		if file.name == path {
			writes++
			if file.mode != 0o600 {
				t.Fatalf("git config mode = %o", file.mode)
			}
		}
		if strings.HasPrefix(file.name, "/home/sandbox/.config-bound/git/") {
			t.Fatalf("identity written below a directory images do not create: %s", file.name)
		}
	}
	if writes != 1 {
		t.Fatalf(".gitconfig written %d times", writes)
	}
	// Git is asked for both identities after every file is written.
	if len(runtime.identityChecks) != 2 || runtime.filesAtCheck != len(runtime.files) {
		t.Fatalf("identity checks = %+v after %d of %d files", runtime.identityChecks, runtime.filesAtCheck, len(runtime.files))
	}
	for index, variable := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		check := runtime.identityChecks[index]
		if !reflect.DeepEqual(check.Argv, []string{"git", "var", variable}) || check.WorkingDir != "/workspace" || len(check.Environment) != 0 {
			t.Fatalf("identity check %d = %+v", index, check)
		}
	}
}

func TestGitIdentityDefaultsAndIsQuotedForGitConfig(t *testing.T) {
	for _, test := range []struct {
		name   string
		source GitIdentitySource
		config string
	}{
		{"no setting source", nil, "[user]\n\tname = \"Pandbox Agent\"\n\temail = \"agent@pandbox.invalid\"\n"},
		{"nothing saved", &savedGitIdentity{settings: installation.GitIdentitySettings{Revision: 3}}, "[user]\n\tname = \"Pandbox Agent\"\n\temail = \"agent@pandbox.invalid\"\n"},
		{"quotes, backslash and comment characters", &savedGitIdentity{settings: installation.GitIdentitySettings{Name: `Ana "Q" \ #1; x`, Email: "ana+bot@example.com", Revision: 1}}, "[user]\n\tname = \"Ana \\\"Q\\\" \\\\ #1; x\"\n\temail = \"ana+bot@example.com\"\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &workspaceRuntime{}
			workspace := Workspace{GitIdentity: test.source, Runtime: runtime}
			record, plan := boundRecord(session.Record{})
			if _, err := workspace.MaterializeWorkspace(context.Background(), record, plan); err != nil {
				t.Fatal(err)
			}
			if config := string(fileContent(runtime.files, "/home/sandbox/.gitconfig")); config != test.config {
				t.Fatalf("git config = %q, want %q", config, test.config)
			}
		})
	}
}

func TestGitIdentityFailuresStopProvisioning(t *testing.T) {
	record, plan := boundRecord(session.Record{Capabilities: []string{"gitlab"}})
	credentials := storedCredentials{"gitlab/default": "gl_token"}
	for _, test := range []struct {
		name      string
		source    GitIdentitySource
		runtime   *workspaceRuntime
		permanent bool
		files     bool
		message   string
	}{
		{"setting unavailable is retried", &savedGitIdentity{err: errors.New("store unavailable")}, &workspaceRuntime{}, false, false, "load Git identity"},
		{"invalid saved setting", &savedGitIdentity{settings: installation.GitIdentitySettings{Name: "Ana", Revision: 1}}, &workspaceRuntime{}, true, false, "Git identity in Account settings is invalid"},
		{"Git cannot see the identity", nil, &workspaceRuntime{identityExit: 128}, true, true, "git var GIT_AUTHOR_IDENT exited with code 128"},
		{"check transport failure is retried", nil, &workspaceRuntime{identityErr: errors.New("runtime agent unavailable")}, false, true, "verify Git identity"},
	} {
		t.Run(test.name, func(t *testing.T) {
			workspace := Workspace{GitLab: projectResolver{}, Credentials: credentials, GitIdentity: test.source, Runtime: test.runtime}
			_, err := workspace.MaterializeWorkspace(context.Background(), record, plan)
			if err == nil || errors.Is(err, session.ErrPermanentProvisioning) != test.permanent || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("err = %v", err)
			}
			if (len(test.runtime.files) != 0) != test.files {
				t.Fatalf("files = %+v", test.runtime.files)
			}
		})
	}
}

type gitHubAccountResolver struct {
	gitHubResolver
	login string
	err   error
}

// TokenLogin answers only for the token being written, never a reloaded one.
func (r gitHubAccountResolver) TokenLogin(_ context.Context, token string) (string, error) {
	if token != "ghp_token" {
		return "", errors.New("unexpected token")
	}
	return r.login, r.err
}

func TestGHHostsNamesTheTokenAccountWhenGitHubAnswers(t *testing.T) {
	const prefix = "\"github.com\":\n"
	const rest = "    oauth_token: \"ghp_token\"\n    git_protocol: https\n"
	for _, test := range []struct {
		name     string
		resolver GitHubResolver
		hosts    string
	}{
		{"login", gitHubAccountResolver{login: "octo-cat"}, prefix + "    user: \"octo-cat\"\n" + rest},
		{"lookup failed", gitHubAccountResolver{err: errors.New("GitHub unavailable")}, prefix + rest},
		{"not an account name", gitHubAccountResolver{login: "octo\n    oauth_token: x"}, prefix + rest},
		{"resolver without logins", gitHubResolver{}, prefix + rest},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := &workspaceRuntime{}
			workspace := Workspace{GitHub: test.resolver, Credentials: storedCredentials{"github/default": "ghp_token"}, Runtime: runtime}
			record, plan := boundRecord(session.Record{Capabilities: []string{"github"}, Tools: []session.Tool{{Name: "github-cli"}}})
			if _, err := workspace.MaterializeWorkspace(context.Background(), record, plan); err != nil {
				t.Fatal(err)
			}
			if hosts := string(fileContent(runtime.files, "/home/sandbox/.config-bound/gh/hosts.yml")); hosts != test.hosts {
				t.Fatalf("hosts.yml = %q, want %q", hosts, test.hosts)
			}
		})
	}
}
