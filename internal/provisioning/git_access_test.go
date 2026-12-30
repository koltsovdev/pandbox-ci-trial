package provisioning

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/github"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

// storedCredentials answers like the vault: a missing credential is ErrNotFound.
type storedCredentials map[string]string

func (c storedCredentials) Get(_ context.Context, _, kind, name string) ([]byte, error) {
	value, ok := c[kind+"/"+name]
	if !ok {
		return nil, credentials.ErrNotFound
	}
	return []byte(value), nil
}

type gitHubResolver struct {
	repository github.Repository
	err        error
}

func (r gitHubResolver) Repository(context.Context, string, int64) (github.Repository, error) {
	return r.repository, r.err
}

// authorityGitLab is a self-hosted GitLab on a non-default port with a CA.
type authorityGitLab struct {
	projectResolver
	ca []byte
}

func (authorityGitLab) HTTPSAuthority() string { return "gitlab.example:8443" }
func (g authorityGitLab) TrustedCACertificate(context.Context, string) ([]byte, error) {
	return g.ca, nil
}

var octoApp = github.Repository{ID: 7, Name: "app", FullName: "octo/app", DefaultBranch: "main", CloneURL: "https://github.com/octo/app.git"}

func boundRecord(record session.Record) (session.Record, session.PreparationPlan) {
	profile := appRuntime.ProcessProfile{ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), Home: "/home/sandbox", ConfigHome: "/home/sandbox/.config-bound"}
	record.ID, record.OwnerID, record.ContainerID, record.RuntimeProfile = "session", "owner", "container", &profile
	return record, session.PreparationPlan{TargetProfileID: profile.ID, TargetProfileDigest: profile.Digest}
}

func TestGitHubOnlyOwnerWithDefaultGlabStartsAGitHubRepository(t *testing.T) {
	runtime := &workspaceRuntime{}
	workspace := Workspace{GitLab: projectResolver{}, GitHub: gitHubResolver{repository: octoApp}, Credentials: storedCredentials{"github/default": "ghp_token"}, Runtime: runtime}
	// Default installs glab, which adds the gitlab capability; GitLab is not connected.
	record, plan := boundRecord(session.Record{RepositoryID: "github:7", Capabilities: []string{"github", "gitlab"}, Tools: []session.Tool{{Name: "gitlab-cli"}}})
	built, err := workspace.BuildPreparationPlan(context.Background(), record)
	if err != nil || built.CloneURL != octoApp.CloneURL || built.DefaultBranch != "main" || built.RepositoryPath != "octo/app" || built.CredentialProvider != "github" {
		t.Fatalf("plan = %+v, %v", built, err)
	}
	plan.CloneURL, plan.RepositoryID = built.CloneURL, built.RepositoryID
	access, err := workspace.MaterializeWorkspace(context.Background(), record, plan)
	if err != nil {
		t.Fatal(err)
	}
	if want := []session.GitAccess{{Source: "github", Host: "github.com"}}; !reflect.DeepEqual(access.GitAccess, want) {
		t.Fatalf("access = %+v", access)
	}
	if netrc := string(fileContent(runtime.files, "/home/sandbox/.netrc")); netrc != "machine github.com\nlogin x-access-token\npassword ghp_token\n" {
		t.Fatalf(".netrc = %q", netrc)
	}
	if hasWrittenFile(runtime.files, "/home/sandbox/.config-bound/glab-cli/config.yml") || hasWrittenFile(runtime.files, "/home/sandbox/.config-bound/gh/hosts.yml") {
		t.Fatalf("CLI configuration without the CLI's credential or tool: %+v", runtime.files)
	}
}

func TestBothSourcesShareOneNetrcWithConfiguredHostsAndCLIs(t *testing.T) {
	runtime := &workspaceRuntime{}
	// The clone URL host differs from the configured GitLab host on purpose.
	gitLab := projectResolver{project: gitlab.Project{ID: 5, PathWithNamespace: "group/repo", DefaultBranch: "main", HTTPURLToRepo: "https://mirror.example/group/repo.git"}}
	workspace := Workspace{GitLab: gitLab, GitHub: gitHubResolver{repository: octoApp}, Credentials: storedCredentials{"gitlab/default": "gl_token", "github/default": "github_pat_token"}, Runtime: runtime}
	record, plan := boundRecord(session.Record{RepositoryID: "5", Capabilities: []string{"gitlab", "github"}, Tools: []session.Tool{{Name: "gitlab-cli"}, {Name: "github-cli"}}})
	built, err := workspace.BuildPreparationPlan(context.Background(), record)
	if err != nil {
		t.Fatal(err)
	}
	plan.CloneURL = built.CloneURL
	access, err := workspace.MaterializeWorkspace(context.Background(), record, plan)
	if err != nil {
		t.Fatal(err)
	}
	if want := []session.GitAccess{{Source: "gitlab", Host: "gitlab.example", CLI: "glab"}, {Source: "github", Host: "github.com", CLI: "gh"}}; !reflect.DeepEqual(access.GitAccess, want) {
		t.Fatalf("access = %+v", access)
	}
	netrc := string(fileContent(runtime.files, "/home/sandbox/.netrc"))
	if netrc != "machine gitlab.example\nlogin oauth2\npassword gl_token\nmachine github.com\nlogin x-access-token\npassword github_pat_token\n" || strings.Contains(netrc, "mirror.example") {
		t.Fatalf(".netrc = %q", netrc)
	}
	netrcWrites := 0
	for _, file := range runtime.files {
		if file.name == "/home/sandbox/.netrc" {
			netrcWrites++
		}
	}
	if netrcWrites != 1 {
		t.Fatalf(".netrc written %d times", netrcWrites)
	}
	hosts := string(fileContent(runtime.files, "/home/sandbox/.config-bound/gh/hosts.yml"))
	if hosts != "\"github.com\":\n    oauth_token: \"github_pat_token\"\n    git_protocol: https\n" {
		t.Fatalf("hosts.yml = %q", hosts)
	}
	for _, file := range runtime.files {
		if (file.name == "/home/sandbox/.config-bound/gh/hosts.yml" || file.name == "/home/sandbox/.netrc") && file.mode != 0o600 {
			t.Fatalf("%s mode = %o", file.name, file.mode)
		}
		if strings.Contains(string(file.content), "gl_token") && file.name != "/home/sandbox/.netrc" && file.name != "/home/sandbox/.config-bound/glab-cli/config.yml" {
			t.Fatalf("GitLab token reached %s", file.name)
		}
		if strings.Contains(string(file.content), "github_pat_token") && file.name != "/home/sandbox/.netrc" && file.name != "/home/sandbox/.config-bound/gh/hosts.yml" {
			t.Fatalf("GitHub token reached %s", file.name)
		}
	}
	for _, run := range runtime.runs {
		if strings.Contains(strings.Join(append(run.Argv, run.Environment...), " "), "token") {
			t.Fatalf("token in argv or environment: %+v", run)
		}
	}
}

func TestGitLabCAIsScopedToTheGitLabHTTPSAuthority(t *testing.T) {
	runtime := &workspaceRuntime{}
	gitLab := authorityGitLab{ca: testCertificate(t)}
	workspace := Workspace{GitLab: gitLab, Credentials: storedCredentials{"gitlab/default": "gl_token", "github/default": "ghp_token"}, Runtime: runtime}
	record, plan := boundRecord(session.Record{Capabilities: []string{"gitlab", "github"}})
	if _, err := workspace.MaterializeWorkspace(context.Background(), record, plan); err != nil {
		t.Fatal(err)
	}
	config := string(fileContent(runtime.files, "/home/sandbox/.gitconfig"))
	if config != "[user]\n\tname = \"Pandbox Agent\"\n\temail = \"agent@pandbox.invalid\"\n[http \"https://gitlab.example:8443/\"]\n\tsslCAInfo = \"/home/sandbox/.pandbox-git-provider-ca.pem\"\n" {
		t.Fatalf(".gitconfig = %q", config)
	}
	// Without a GitLab credential, no GitLab trust or credential files exist;
	// ~/.gitconfig carries the Git identity alone.
	runtime = &workspaceRuntime{}
	workspace.Runtime, workspace.Credentials = runtime, storedCredentials{"github/default": "ghp_token"}
	if _, err := workspace.MaterializeWorkspace(context.Background(), record, plan); err != nil {
		t.Fatal(err)
	}
	if string(fileContent(runtime.files, "/home/sandbox/.gitconfig")) != "[user]\n\tname = \"Pandbox Agent\"\n\temail = \"agent@pandbox.invalid\"\n" || hasWrittenFile(runtime.files, "/home/sandbox/.pandbox-git-provider-ca.pem") || strings.Contains(string(fileContent(runtime.files, "/home/sandbox/.netrc")), "gitlab") {
		t.Fatalf("files = %+v", runtime.files)
	}
}

func TestRepositorySourceCredentialIsMandatory(t *testing.T) {
	runtime := &workspaceRuntime{}
	workspace := Workspace{GitLab: projectResolver{}, GitHub: gitHubResolver{repository: octoApp}, Credentials: storedCredentials{"gitlab/default": "gl_token"}, Runtime: runtime}
	record, plan := boundRecord(session.Record{RepositoryID: "github:7", Capabilities: []string{"gitlab", "github"}})
	plan.CloneURL = octoApp.CloneURL
	_, err := workspace.MaterializeWorkspace(context.Background(), record, plan)
	if !errors.Is(err, session.ErrPermanentProvisioning) || !strings.Contains(err.Error(), "GitHub is not connected") {
		t.Fatalf("err = %v", err)
	}
	if len(runtime.files) != 0 {
		t.Fatalf("files written before the refusal: %+v", runtime.files)
	}
	// A disconnected source is refused at planning too.
	workspace.GitHub = gitHubResolver{err: errors.Join(credentials.ErrNotFound)}
	if _, err := workspace.BuildPreparationPlan(context.Background(), record); !errors.Is(err, session.ErrPermanentProvisioning) || !strings.Contains(err.Error(), "GitHub is not connected") {
		t.Fatalf("plan err = %v", err)
	}
}

func TestGitHubRepositoryPlanRequiresItsOwnCapabilityAndGitHubCloneURL(t *testing.T) {
	workspace := Workspace{GitLab: projectResolver{}, GitHub: gitHubResolver{repository: octoApp}}
	record, _ := boundRecord(session.Record{RepositoryID: "github:7", Capabilities: []string{"gitlab"}})
	if _, err := workspace.BuildPreparationPlan(context.Background(), record); !errors.Is(err, session.ErrPermanentProvisioning) || !strings.Contains(err.Error(), "GitHub capability") {
		t.Fatalf("capability err = %v", err)
	}
	record.Capabilities = []string{"github"}
	foreign := octoApp
	foreign.CloneURL = "https://evil.example/octo/app.git"
	workspace.GitHub = gitHubResolver{repository: foreign}
	if _, err := workspace.BuildPreparationPlan(context.Background(), record); !errors.Is(err, session.ErrPermanentProvisioning) {
		t.Fatalf("foreign clone URL err = %v", err)
	}
	workspace.GitHub = gitHubResolver{err: github.ErrResourceNotFound}
	if _, err := workspace.BuildPreparationPlan(context.Background(), record); !errors.Is(err, session.ErrPermanentProvisioning) || !strings.Contains(err.Error(), "GitHub repository is unavailable") {
		t.Fatalf("missing err = %v", err)
	}
	workspace.GitHub = gitHubResolver{err: errors.New("GitHub returned status 502")}
	if _, err := workspace.BuildPreparationPlan(context.Background(), record); err == nil || errors.Is(err, session.ErrPermanentProvisioning) {
		t.Fatalf("transient err = %v", err)
	}
}

func testCertificate(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gitlab.example"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// The repository page is the clone URL's host and path without ".git", with
// or without a checkout; a clone URL that does not end in the repository
// path gives no page.
func TestBuildPreparationPlanRecordsRepositoryWebURL(t *testing.T) {
	nested := gitlab.Project{ID: 42, PathWithNamespace: "group/sub/repo", DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/gitlab/group/sub/repo.git?ref=x#y"}
	moved := gitlab.Project{ID: 42, PathWithNamespace: "group/repo", DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/other/repo.git"}
	gitLab := session.Record{OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab"}}
	withoutCheckout := gitLab
	withoutCheckout.Checkout = &session.Checkout{Mode: session.CheckoutNone}
	for _, test := range []struct {
		project gitlab.Project
		record  session.Record
		want    string
	}{
		{nested, gitLab, "https://gitlab.example/gitlab/group/sub/repo"},
		{nested, withoutCheckout, "https://gitlab.example/gitlab/group/sub/repo"},
		{moved, gitLab, ""},
		{nested, session.Record{OwnerID: "owner", RepositoryID: "github:7", Capabilities: []string{"github"}}, "https://github.com/octo/app"},
		{nested, session.Record{OwnerID: "owner"}, ""},
	} {
		workspace := Workspace{GitLab: projectResolver{project: test.project}, GitHub: gitHubResolver{repository: octoApp}}
		plan, err := workspace.BuildPreparationPlan(context.Background(), test.record)
		if err != nil || plan.RepositoryWebURL != test.want {
			t.Fatalf("%s %s: web URL = %q, %v; want %q", test.record.RepositoryID, test.project.HTTPURLToRepo, plan.RepositoryWebURL, err, test.want)
		}
	}
}
