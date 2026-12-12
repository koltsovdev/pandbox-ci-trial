package provisioning

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/credentials"
	"github.com/koltsovdev/pandbox/internal/gitlab"
	appRuntime "github.com/koltsovdev/pandbox/internal/runtime"
	"github.com/koltsovdev/pandbox/internal/session"
)

type workspaceTokenSource struct{}

func (workspaceTokenSource) GitLabToken(context.Context, string) (string, error) { return "token", nil }

func TestWorkspaceMaterializesOnlySelectedCredentialsAndClonesWithoutShell(t *testing.T) {
	runtime := &workspaceRuntime{}
	credentials := &workspaceCredentials{values: map[string][]byte{
		"gitlab/default": []byte("gl-token"),
		"codex/default":  []byte(`{"tokens":{"access_token":"secret"}}`),
	}}
	workspace := Workspace{
		GitLab:      projectResolver{project: gitlab.Project{ID: 42, DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/group/repo.git"}},
		Credentials: credentials,
		Runtime:     runtime,
	}
	record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", RepositoryID: "42", Capabilities: []string{"gitlab"}}
	if err := workspace.Prepare(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	if got := credentials.requested; !reflect.DeepEqual(got, []string{"gitlab/default"}) {
		t.Fatalf("requested credentials = %v", got)
	}
	if len(runtime.files) != 2 || runtime.files[0].name != "/home/sandbox/.netrc" || runtime.files[0].mode != 0o600 || runtime.files[1].name != "/home/sandbox/.gitconfig" {
		t.Fatalf("materialized files = %+v", runtime.files)
	}
	assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
	// Without --single-branch the clone fetches every branch.
	want := []string{"git", "clone", "--branch", "main", "--", "https://gitlab.example/group/repo.git", "/workspace/repo"}
	if got := runtime.runs[1].Argv; !reflect.DeepEqual(got, want) {
		t.Fatalf("clone argv = %q, want %q", got, want)
	}
}

func TestBuildPreparationPlanMapsPermanentGitLabResponseToLifecycleOutcome(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	defer server.Close()
	previous := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	provider, err := gitlab.NewClient(server.URL, workspaceTokenSource{})
	if err != nil {
		t.Fatal(err)
	}
	record := session.Record{ID: "project-plan", OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab"}}
	for _, checkout := range []*session.Checkout{nil, {Mode: session.CheckoutNone}} {
		record.Checkout = checkout
		_, err = (Workspace{GitLab: provider}).BuildPreparationPlan(t.Context(), record)
		if !errors.Is(err, session.ErrPermanentProvisioning) {
			t.Fatalf("inaccessible repository (checkout=%v): %v", checkout, err)
		}
	}
}

func TestBuildPreparationPlanCarriesGitLabRetryAfterToProvisioning(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "47")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	previous := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	provider, err := gitlab.NewClient(server.URL, workspaceTokenSource{})
	if err != nil {
		t.Fatal(err)
	}
	record := session.Record{ID: "project-plan", OwnerID: "owner", RepositoryID: "42", Capabilities: []string{"gitlab"}}
	_, err = (Workspace{GitLab: provider}).BuildPreparationPlan(t.Context(), record)
	var fault *appRuntime.ProvisioningFault
	if !errors.As(err, &fault) || !errors.Is(err, gitlab.ErrRateLimited) ||
		fault.Reason != appRuntime.GitLabRateLimitedReason || fault.RetryAfter < 46*time.Second || fault.RetryAfter > 47*time.Second {
		t.Fatalf("rate limit = %v, fault %+v", err, fault)
	}
}

func TestWorkspacePreparesEmptySandboxWithoutIntegrations(t *testing.T) {
	runtime := &workspaceRuntime{}
	workspace := Workspace{Runtime: runtime}
	if err := workspace.Prepare(context.Background(), session.Record{ID: "session", OwnerID: "owner", ContainerID: "container"}); err != nil {
		t.Fatal(err)
	}
	// Only the Git identity: an empty sandbox can still commit.
	if len(runtime.files) != 1 || runtime.files[0].name != "/home/sandbox/.gitconfig" || len(runtime.runs) != 0 || len(runtime.identityChecks) != 2 {
		t.Fatalf("empty sandbox provisioning used integrations: files=%+v runs=%+v", runtime.files, runtime.runs)
	}
}

func TestWorkspaceMaterializesCodexWithoutGitLabOrRepository(t *testing.T) {
	runtime := &workspaceRuntime{}
	credentials := &workspaceCredentials{values: map[string][]byte{}}
	workspace := Workspace{Credentials: credentials, Runtime: runtime}
	if err := workspace.Prepare(context.Background(), session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Capabilities: []string{"codex"}, Tools: []session.Tool{{Name: "codex", Version: "0.153.1"}}}); err != nil {
		t.Fatal(err)
	}
	if len(credentials.requested) != 0 || len(runtime.files) != 2 || !hasWrittenFile(runtime.files, "/home/sandbox/.codex/config.toml") || len(runtime.runs) != 0 {
		t.Fatalf("Codex-only provisioning: requested=%v files=%+v runs=%+v", credentials.requested, runtime.files, runtime.runs)
	}
	if config := string(fileContent(runtime.files, "/home/sandbox/.codex/config.toml")); !strings.Contains(config, `approval_policy = "on-request"`) || !strings.Contains(config, `sandbox_mode = "workspace-write"`) || !strings.Contains(config, "check_for_update_on_startup = false") || strings.Contains(config, "hide_full_access_warning") {
		t.Fatalf("default Codex config = %q", config)
	}
	assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
}

func TestWorkspaceConfiguresAgentFullAccessWithoutApprovalPrompts(t *testing.T) {
	runtime := &workspaceRuntime{}
	credentials := &workspaceCredentials{values: map[string][]byte{"codex/default": []byte(`{"auth":"ok"}`)}}
	workspace := Workspace{Credentials: credentials, Runtime: runtime}
	record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Capabilities: []string{"codex"}, Tools: []session.Tool{{Name: "codex", Version: "0.153.1", FullAccess: true}}}
	if err := workspace.Prepare(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	config := string(fileContent(runtime.files, "/home/sandbox/.codex/config.toml"))
	if !strings.Contains(config, `sandbox_mode = "danger-full-access"`) || !strings.Contains(config, `approval_policy = "never"`) || !strings.Contains(config, "hide_full_access_warning = true") {
		t.Fatalf("full-access Codex config = %q", config)
	}
	assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
}

func TestWorkspaceMaterializesGitLabForConfiguredHostWithoutRepository(t *testing.T) {
	runtime := &workspaceRuntime{}
	credentials := &workspaceCredentials{values: map[string][]byte{"gitlab/default": []byte("token")}}
	workspace := Workspace{GitLab: projectResolver{}, Credentials: credentials, Runtime: runtime}
	if err := workspace.Prepare(context.Background(), session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Capabilities: []string{"gitlab"}}); err != nil {
		t.Fatal(err)
	}
	if len(runtime.files) != 2 || string(runtime.files[0].content) != "machine gitlab.example\nlogin oauth2\npassword token\n" || len(runtime.runs) != 0 {
		t.Fatalf("GitLab-only provisioning: files=%+v runs=%+v", runtime.files, runtime.runs)
	}
	assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
}

func TestWorkspaceConfiguresSelectedGitLabCLI(t *testing.T) {
	runtime := &workspaceRuntime{}
	credentials := &workspaceCredentials{values: map[string][]byte{"gitlab/default": []byte("token")}}
	workspace := Workspace{GitLab: projectResolver{}, Credentials: credentials, Runtime: runtime}
	record := session.Record{
		ID:           "session",
		OwnerID:      "owner",
		ContainerID:  "container",
		Capabilities: []string{"gitlab"},
		Tools:        []session.Tool{{Name: "gitlab-cli", Version: "1.116.0"}},
	}
	if err := workspace.Prepare(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	config := string(fileContent(runtime.files, "/home/sandbox/.config/glab-cli/config.yml"))
	if len(runtime.files) != 3 || !strings.Contains(config, `"gitlab.example"`) || !strings.Contains(config, `token: "token"`) || !hasWrittenFile(runtime.files, "/home/sandbox/.netrc") {
		t.Fatalf("GitLab CLI files=%+v config=%q", runtime.files, config)
	}
	assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
}

func TestWorkspaceCodexCredentialIsSelectedAndRetryDoesNotCloneAgain(t *testing.T) {
	runtime := &workspaceRuntime{alreadyCloned: true}
	credentials := &workspaceCredentials{values: map[string][]byte{"gitlab/default": []byte("token"), "codex/default": []byte(`{"auth":"ok"}`)}}
	workspace := Workspace{GitLab: projectResolver{project: gitlab.Project{ID: 1, DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/repo.git"}}, Credentials: credentials, Runtime: runtime}
	if err := workspace.Prepare(context.Background(), session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", RepositoryID: "1", Capabilities: []string{"gitlab", "codex"}, Tools: []session.Tool{{Name: "codex", Version: "0.153.1"}}}); err != nil {
		t.Fatal(err)
	}
	if len(runtime.files) != 3 || !hasWrittenFile(runtime.files, "/home/sandbox/.codex/config.toml") || !hasWrittenFile(runtime.files, "/home/sandbox/.netrc") {
		t.Fatalf("materialized files = %+v", runtime.files)
	}
	if len(runtime.runs) != 1 {
		t.Fatalf("runs = %d, want only idempotency check", len(runtime.runs))
	}
	assertWorkspaceIdentities(t, runtime.sandboxes, "container", "session")
}

func fileContent(files []writtenFile, name string) []byte {
	for _, file := range files {
		if file.name == name {
			return file.content
		}
	}
	return nil
}

func hasWrittenFile(files []writtenFile, name string) bool {
	for _, file := range files {
		if file.name == name {
			return true
		}
	}
	return false
}

func TestWorkspaceRejectsInvalidCredentialBeforeRuntimeUse(t *testing.T) {
	runtime := &workspaceRuntime{}
	workspace := Workspace{GitLab: projectResolver{project: gitlab.Project{ID: 1, DefaultBranch: "main", HTTPURLToRepo: "https://gitlab.example/repo.git"}}, Credentials: &workspaceCredentials{values: map[string][]byte{"gitlab/default": []byte("secret\nheader")}}, Runtime: runtime}
	if err := workspace.Prepare(context.Background(), session.Record{OwnerID: "owner", ContainerID: "container", RepositoryID: "1", Capabilities: []string{"gitlab"}}); err == nil {
		t.Fatal("Prepare succeeded")
	}
	if len(runtime.files) != 0 || len(runtime.runs) != 0 {
		t.Fatal("runtime was used for an invalid credential")
	}
}

type projectResolver struct{ project gitlab.Project }

func (p projectResolver) Project(context.Context, string, int64) (gitlab.Project, error) {
	return p.project, nil
}

func (p projectResolver) CredentialHost() string {
	return "gitlab.example"
}

type workspaceCredentials struct {
	values    map[string][]byte
	requested []string
}

func (c *workspaceCredentials) Get(_ context.Context, _, kind, name string) ([]byte, error) {
	c.requested = append(c.requested, kind+"/"+name)
	value, ok := c.values[kind+"/"+name]
	if !ok {
		return nil, errors.New("missing")
	}
	return append([]byte(nil), value...), nil
}

type writtenFile struct {
	name    string
	content []byte
	mode    int64
}
type workspaceRuntime struct {
	files     []writtenFile
	sandboxes []appRuntime.Sandbox
	// runs are the repository commands; identityChecks are the git var
	// commands that prove Git sees the commit identity.
	runs           []appRuntime.RunRequest
	identityChecks []appRuntime.RunRequest
	filesAtCheck   int
	identityExit   int
	identityErr    error
	alreadyCloned  bool
}

func TestMaterializeWorkspaceUsesBoundToolConfigurationDirectories(t *testing.T) {
	runtime := &workspaceRuntime{}
	workspace := Workspace{Runtime: runtime, Credentials: &workspaceCredentials{values: map[string][]byte{"codex/default": []byte(`{"auth":"test"}`)}}}
	profile := appRuntime.ProcessProfile{
		Version: 1, ID: "sandbox-user-v1", Digest: strings.Repeat("a", 64), User: "sandbox", UID: 1000, GID: 1000,
		Groups: []uint32{}, Home: "/home/sandbox", Shell: "/bin/bash", Path: "/opt/pandbox/tools/bin:/usr/bin:/bin", Locale: "C.UTF-8",
		ConfigHome: "/home/sandbox/.config-alt", CodexHome: "/home/sandbox/.codex-alt",
	}
	record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Capabilities: []string{"codex"}, Tools: []session.Tool{{Name: "codex", Version: "0.153.1"}}, RuntimeProfile: &profile, RuntimeIncarnation: "incarnation"}
	plan := session.PreparationPlan{TargetProfileID: profile.ID, TargetProfileDigest: profile.Digest, TargetIncarnation: record.RuntimeIncarnation}
	if _, err := workspace.MaterializeWorkspace(context.Background(), record, plan); err != nil {
		t.Fatal(err)
	}
	if fileContent(runtime.files, "/home/sandbox/.codex-alt/config.toml") == nil || fileContent(runtime.files, "/home/sandbox/.codex-alt/auth.json") != nil {
		t.Fatalf("Codex configuration did not preserve the access-only projection boundary: %+v", runtime.files)
	}
}

func (*workspaceRuntime) ResolveImage(_ context.Context, image string) (string, error) {
	return image, nil
}

func (*workspaceRuntime) Create(context.Context, appRuntime.SandboxSpec) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*workspaceRuntime) Inspect(context.Context, string) (appRuntime.Sandbox, error) {
	return appRuntime.Sandbox{}, nil
}
func (*workspaceRuntime) Delete(context.Context, appRuntime.Sandbox) error          { return nil }
func (*workspaceRuntime) ListManaged(context.Context) ([]appRuntime.Sandbox, error) { return nil, nil }
func (r *workspaceRuntime) PutFile(_ context.Context, sandbox appRuntime.Sandbox, name string, content []byte, mode int64) error {
	if sandbox.ContainerID == "" || sandbox.SessionID == "" || sandbox.Role != appRuntime.RoleWorkspace {
		return errors.New("complete workspace identity is required")
	}
	r.sandboxes = append(r.sandboxes, sandbox)
	r.files = append(r.files, writtenFile{name: name, content: append([]byte(nil), content...), mode: mode})
	return nil
}
func (r *workspaceRuntime) Run(_ context.Context, request appRuntime.RunRequest) (appRuntime.RunResult, error) {
	if len(request.Argv) == 3 && request.Argv[0] == "git" && request.Argv[1] == "var" {
		if len(r.identityChecks) == 0 {
			r.filesAtCheck = len(r.files)
		}
		r.identityChecks = append(r.identityChecks, request)
		if r.identityErr != nil || r.identityExit != 0 {
			return appRuntime.RunResult{ExitCode: r.identityExit}, r.identityErr
		}
		return appRuntime.RunResult{Stdout: []byte("Pandbox Agent <agent@pandbox.invalid> 1796679411 +0000\n")}, nil
	}
	r.runs = append(r.runs, request)
	if strings.Contains(strings.Join(request.Argv, " "), "rev-parse --is-inside-work-tree") {
		if r.alreadyCloned {
			return appRuntime.RunResult{ExitCode: 0, Stdout: []byte("true\n")}, nil
		}
		return appRuntime.RunResult{ExitCode: 128}, nil
	}
	return appRuntime.RunResult{ExitCode: 0}, nil
}
func (*workspaceRuntime) RunStream(context.Context, appRuntime.RunRequest, io.Writer, io.Writer) (appRuntime.RunResult, error) {
	return appRuntime.RunResult{}, nil
}
func (*workspaceRuntime) Check(context.Context) error { return nil }
func assertWorkspaceIdentities(t *testing.T, sandboxes []appRuntime.Sandbox, containerID, sessionID string) {
	t.Helper()
	if len(sandboxes) == 0 {
		t.Fatal("no workspace identity was passed to PutFile")
	}
	for _, sandbox := range sandboxes {
		if sandbox.ContainerID != containerID || sandbox.SessionID != sessionID || sandbox.Role != appRuntime.RoleWorkspace {
			t.Fatalf("PutFile sandbox identity = %+v", sandbox)
		}
	}
}

func TestDefaultToolsWithoutRepositoryDoNotRequireGitLabAuthorization(t *testing.T) {
	runtime := &workspaceRuntime{}
	workspace := Workspace{GitLab: projectResolver{}, Credentials: missingCredentialSource{err: credentials.ErrNotFound}, Runtime: runtime}
	record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", Capabilities: []string{"codex", "gitlab"}, Tools: []session.Tool{{Name: "codex", Version: "0.157.0"}, {Name: "gitlab-cli", Version: "1.88.0"}}}
	if err := workspace.Prepare(context.Background(), record); err != nil {
		t.Fatalf("empty Default workspace: %v", err)
	}
	if len(runtime.files) != 2 || !hasWrittenFile(runtime.files, "/home/sandbox/.codex/config.toml") || len(runtime.runs) != 0 {
		t.Fatalf("unauthorized workspace wrote credentials or cloned: files=%+v runs=%+v", runtime.files, runtime.runs)
	}
	for _, test := range []struct {
		name, repository string
		err              error
	}{
		{"repository requires credential", "42", credentials.ErrNotFound},
		{"credential store unavailable", "", errors.New("credential store unavailable")},
	} {
		t.Run(test.name, func(t *testing.T) {
			guardRuntime := &workspaceRuntime{}
			guarded := Workspace{GitLab: projectResolver{project: gitlab.Project{ID: 42, HTTPURLToRepo: "https://gitlab.example/repo.git"}}, Credentials: missingCredentialSource{err: test.err}, Runtime: guardRuntime}
			request := record
			request.RepositoryID = test.repository
			if err := guarded.Prepare(context.Background(), request); err == nil {
				t.Fatal("required/unavailable credential was ignored")
			}
			if len(guardRuntime.files) != 0 || len(guardRuntime.runs) != 0 || len(guardRuntime.identityChecks) != 0 {
				t.Fatal("failed authorization mutated the workspace")
			}
		})
	}
}

type missingCredentialSource struct{ err error }

func (s missingCredentialSource) Get(context.Context, string, string, string) ([]byte, error) {
	return nil, s.err
}

func TestRepositoryIdentityWithoutCheckoutUsesTheConfiguredSource(t *testing.T) {
	for _, tc := range []struct {
		name   string
		origin string
		remote string
		wantOK bool
	}{
		{"connected project", "https://gitlab.example:443", "https://gitlab.example/group/repo.git", true},
		{"different origin", "https://other.example", "https://gitlab.example/group/repo.git", false},
		{"different port", "https://gitlab.example:8443", "https://gitlab.example/group/repo.git", false},
		{"untrusted catalog clone URL", "https://gitlab.example", "https://other.example/group/repo.git", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := &workspaceRuntime{}
			credentials := &workspaceCredentials{values: map[string][]byte{"gitlab/default": []byte("gitlab-test-token")}}
			workspace := Workspace{
				GitLab:      projectResolver{project: gitlab.Project{ID: 42, PathWithNamespace: "group/repo", DefaultBranch: "main", HTTPURLToRepo: tc.remote}},
				Credentials: credentials, Runtime: runtime,
			}
			record := session.Record{ID: "session", OwnerID: "owner", ContainerID: "container", RepositoryID: "42", Capabilities: []string{"gitlab"}, Checkout: &session.Checkout{Mode: session.CheckoutNone}, RepositoryOrigin: tc.origin}
			plan, err := workspace.BuildPreparationPlan(t.Context(), record)
			if !tc.wantOK {
				if !errors.Is(err, session.ErrPermanentProvisioning) {
					t.Fatalf("unexpected identity outcome: %v", err)
				}
				return
			}
			if err != nil || plan.RepositoryID != "42" || plan.RepositoryPath != "group/repo" || plan.CloneURL != "" || plan.DefaultBranch != "" {
				t.Fatalf("identity only plan = %+v, %v", plan, err)
			}
			if err = workspace.Prepare(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			if len(runtime.runs) != 0 || !hasWrittenFile(runtime.files, "/home/sandbox/.netrc") {
				t.Fatal("checkout-none workspace should receive credentials without Git execution")
			}
		})
	}
}
