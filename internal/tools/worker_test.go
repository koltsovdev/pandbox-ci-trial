package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/artifact"
	"github.com/koltsovdev/pandbox/internal/environment"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestDecodeCodexUsesOfficialLatestDistTagAndKeepsPrereleasesSearchable(t *testing.T) {
	document := `{"dist-tags":{"latest":"0.154.0"},"versions":{"0.154.0":{"dist":{"integrity":"sha512-stable","tarball":"https://registry.npmjs.org/stable.tgz"}},"0.155.0-alpha.1":{"dist":{"integrity":"sha512-alpha","tarball":"https://registry.npmjs.org/alpha.tgz"}}},"time":{"0.154.0":"2026-09-10T00:00:00Z","0.155.0-alpha.1":"2026-09-11T00:00:00Z"}}`
	releases, latest, err := decodeCodex(json.NewDecoder(strings.NewReader(document)))
	if err != nil {
		t.Fatal(err)
	}
	if latest != "0.154.0" || len(releases) != 2 {
		t.Fatalf("latest=%q releases=%+v", latest, releases)
	}
	if got := StableVersions(releases); len(got) != 1 || got[0] != "0.154.0" {
		t.Fatalf("stable versions = %v", got)
	}
}

func TestCodexProviderAcceptsRealisticPackumentLargerThanEightMiB(t *testing.T) {
	padding := strings.Repeat("x", 9<<20)
	document := fmt.Sprintf(`{"_padding":%q,"dist-tags":{"latest":"0.154.0"},"versions":{"0.154.0":{"dist":{"integrity":"sha512-stable","tarball":"https://registry.npmjs.org/stable.tgz"}}},"time":{}}`, padding)
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) { _, _ = response.Write([]byte(document)) }))
	defer server.Close()
	releases, latest, err := NewCodexProvider(server.URL).Discover(context.Background())
	if err != nil || latest != "0.154.0" || len(releases) != 1 {
		t.Fatalf("latest=%q releases=%d err=%v", latest, len(releases), err)
	}
}

func TestCodexProviderDistinguishesOversizeAndMalformedMetadata(t *testing.T) {
	provider := NewCodexProvider("unused").(*HTTPProvider)
	if _, err := readBoundedBody(bytes.NewReader(make([]byte, provider.maxBytes+1)), provider.maxBytes); !errors.Is(err, ErrMetadataTooLarge) {
		t.Fatalf("oversize error = %v", err)
	}
	if _, _, err := decodeCodex(json.NewDecoder(strings.NewReader(`{"dist-tags":`))); err == nil || errors.Is(err, ErrMetadataTooLarge) {
		t.Fatalf("malformed error = %v", err)
	}
}

func TestDecodeCodexExcludesNativePackagesButKeepsCLIPrereleases(t *testing.T) {
	document := `{"dist-tags":{"latest":"0.154.0"},"versions":{"0.154.0":{"dist":{"integrity":"a","tarball":"stable"}},"0.155.0-alpha.1":{"dist":{"integrity":"b","tarball":"alpha"}},"0.154.0-linux-x64":{"dist":{"integrity":"c","tarball":"linux"}},"0.154.0-darwin-arm64":{"dist":{"integrity":"d","tarball":"darwin"}},"0.154.0-win32-x64":{"dist":{"integrity":"e","tarball":"windows"}}},"time":{}}`
	releases, _, err := decodeCodex(json.NewDecoder(strings.NewReader(document)))
	if err != nil {
		t.Fatal(err)
	}
	if len(releases) != 2 || !containsRelease(releases, "0.155.0-alpha.1") {
		t.Fatalf("filtered releases = %+v", releases)
	}
}

func TestGitLabCatalogFollowsEveryReleasePage(t *testing.T) {
	pageRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/releases":
			pageRequests++
			page := request.URL.Query().Get("page")
			version := "1.2.0"
			if page == "1" {
				response.Header().Set("X-Next-Page", "2")
				version = "1.3.0"
			}
			_, _ = fmt.Fprintf(response, `[{"tag_name":"v%s","released_at":"2026-01-01T00:00:00Z","assets":{"links":[{"name":"checksums.txt","direct_asset_url":"/checksums"}]}}]`, version)
		case "/checksums":
			_, _ = fmt.Fprintln(response, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  glab_1.3.0_linux_amd64.tar.gz")
			_, _ = fmt.Fprintln(response, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  glab_1.2.0_linux_amd64.tar.gz")
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()

	provider := NewGitLabCLIProviderForPlatform(server.URL+"/releases?per_page=1", "linux/amd64")
	releases, latest, err := provider.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pageRequests != 2 || len(releases) != 2 || latest != "1.3.0" {
		t.Fatalf("requests=%d releases=%+v latest=%q", pageRequests, releases, latest)
	}
}

func TestGitLabCatalogDoesNotReplaceLatestWhenItsChecksumIsUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/releases":
			_, _ = fmt.Fprint(response, `[{"tag_name":"v1.117.0","released_at":"2026-09-10T00:00:00Z","assets":{"links":[{"name":"checksums.txt","url":"/new-checksum"}]}},{"tag_name":"v1.116.0","released_at":"2026-09-09T00:00:00Z","assets":{"links":[{"name":"checksums.txt","url":"/old-checksum"}]}}]`)
		case "/new-checksum":
			http.Error(response, "temporary unavailable", http.StatusServiceUnavailable)
		case "/old-checksum":
			_, _ = fmt.Fprintln(response, strings.Repeat("a", 64)+"  glab_1.116.0_linux_amd64.tar.gz")
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()
	if releases, latest, err := NewGitLabCLIProviderForPlatform(server.URL+"/releases", "linux/amd64").Discover(context.Background()); err == nil {
		t.Fatalf("incomplete latest was published: latest=%q releases=%+v", latest, releases)
	}
}

func TestWorkerLeaseAlwaysOutlivesBuildDeadline(t *testing.T) {
	worker, err := NewWorker(workerRepositoryStub{}, []ReleaseProvider{providerStub{}}, builderStub{}, WorkerConfig{Lease: time.Second, BuildTimeout: time.Minute, Service: ServiceConfig{BaseImage: "sha256:base"}})
	if err != nil {
		t.Fatal(err)
	}
	if worker.config.Lease <= worker.config.BuildTimeout {
		t.Fatalf("lease %s does not fence build timeout %s", worker.config.Lease, worker.config.BuildTimeout)
	}
}

func TestWorkerRetriesCleanupAfterArtifactBuildIsPermanentlyFailed(t *testing.T) {
	artifact := Artifact{BuildKey: strings.Repeat("a", 64), Generation: 3, Status: ArtifactFailed, CleanupPending: true}
	repository := &cleanupRepository{artifact: artifact}
	cleaner := &cleanupBuilder{failures: 1}
	worker, err := NewWorker(repository, []ReleaseProvider{providerStub{}}, cleaner, WorkerConfig{Service: ServiceConfig{BaseImage: "sha256:base"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.cleanupOne(context.Background()); err == nil {
		t.Fatal("first cleanup unexpectedly succeeded while the runtime was unavailable")
	}
	if repository.completed || !repository.deferred || repository.deferredDelay != time.Second || repository.deferredReason == "" || cleaner.calls != 1 {
		t.Fatalf("cleanup after first pass: completed=%t deferred=%t delay=%s reason=%q calls=%d", repository.completed, repository.deferred, repository.deferredDelay, repository.deferredReason, cleaner.calls)
	}
	if _, err := worker.cleanupOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !repository.completed || cleaner.calls != 2 {
		t.Fatalf("cleanup after recovery: completed=%t calls=%d", repository.completed, cleaner.calls)
	}
	if repository.artifact.Status != ArtifactFailed {
		t.Fatalf("cleanup changed permanent build result to %q", repository.artifact.Status)
	}
}

func TestArtifactCleanupBackoffIsBounded(t *testing.T) {
	tests := []struct {
		name     string
		attempts int64
		want     time.Duration
	}{
		{name: "first", attempts: 0, want: time.Second},
		{name: "second", attempts: 1, want: 2 * time.Second},
		{name: "fifth", attempts: 4, want: 16 * time.Second},
		{name: "bounded", attempts: 20, want: 30 * time.Second},
		{name: "invalid count", attempts: -1, want: time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := artifactCleanupBackoff(test.attempts); got != test.want {
				t.Fatalf("artifactCleanupBackoff(%d) = %s, want %s", test.attempts, got, test.want)
			}
		})
	}
}

func TestDecodeCodexObserverCapabilityIgnoresVersionDiagnostics(t *testing.T) {
	output := []byte("WARNING: proceeding, even though PATH aliases are unavailable\n" + codexObserverCapabilityMarker + `{"status":"verified","adapter_contract":"codex-app-server-v1","metadata_provider":"proxy-v1"}` + "\n")
	result, err := decodeCodexObserverCapability(output)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != CapabilityVerified || result.AdapterContract != CodexObserverContractV1 || result.MetadataProvider != CodexObserverProviderV1 {
		t.Fatalf("observer capability = %+v", result)
	}
	for _, malformed := range [][]byte{
		[]byte(`{"status":"verified"}`),
		[]byte(codexObserverCapabilityMarker + `{"status":"unverified"}`),
		[]byte(codexObserverCapabilityMarker + `{`),
	} {
		if _, err := decodeCodexObserverCapability(malformed); err == nil {
			t.Fatalf("malformed observer capability was accepted: %q", malformed)
		}
	}
}

func TestCapabilityProbeFailureIsInfrastructureNotCompatibility(t *testing.T) {
	for _, output := range [][]byte{
		[]byte(`{"status":"probe_error","mode":"tui"}`),
		[]byte(`{"status":"probe_error","reason_code":"observer_probe_unavailable"}`),
	} {
		if !capabilityProbeUnavailable(output) {
			t.Fatalf("probe error was not recognized: %s", output)
		}
	}
	for _, output := range [][]byte{
		[]byte(`{"status":"unsupported","mode":"tui"}`),
		[]byte(`{"status":"unsupported","reason_code":"observer_contract_mismatch"}`),
	} {
		if capabilityProbeUnavailable(output) {
			t.Fatalf("contract result was misclassified as infrastructure: %s", output)
		}
	}
	if !requiredCapabilityUnsupported([]byte(codexManagedExecCapabilityMarker + `{"status":"unsupported","reason_code":"contract_mismatch"}`)) {
		t.Fatal("required compatibility failure was not recognized")
	}
	if requiredCapabilityUnsupported([]byte(`{"status":"unsupported","reason_code":"observer_contract_mismatch"}`)) {
		t.Fatal("optional observer limitation was treated as a required incompatibility")
	}
}

func TestOwnedCommandReapsPluginAfterWrapperExits(t *testing.T) {
	directory := t.TempDir()
	escaped := filepath.Join(directory, "escaped")
	command := exec.Command("/bin/sh", "-c", `(sleep 2; touch "$PANDBOX_TEST_ESCAPED") & exit 0`)
	command.Env = append(os.Environ(), "PANDBOX_TEST_ESCAPED="+escaped)
	if _, err := runOwnedCommand(context.Background(), command); err == nil {
		t.Fatal("wrapper with inherited output pipe unexpectedly completed cleanly")
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(escaped); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plugin child survived its completed build attempt: %v", err)
	}
}

func TestToolUnitManifestSizeMatchesLauncher(t *testing.T) {
	unit := artifact.ToolUnit{AttemptID: strings.Repeat("a", 64), InstallKey: strings.Repeat("b", 64),
		Exports: artifact.ToolExports{BinDirectories: []string{"bin"}, Executables: []string{"tool"},
			Environment: map[string]string{
				"FIRST_SETTING":  strings.Repeat("&", 1024),
				"SECOND_SETTING": strings.Repeat("x", 4096),
				"THIRD_SETTING":  strings.Repeat("x", 4096),
				"LAST_SETTING":   "",
			}}}
	const launcherLimit = 16_384
	encoding, err := encodeToolUnitManifest(unit)
	if err != nil {
		t.Fatal(err)
	}
	padding := launcherLimit - len(encoding)
	unit.Exports.Environment["LAST_SETTING"] = strings.Repeat("x", padding)
	if err := unit.Exports.Validate(unit.Root()); err != nil {
		t.Fatal(err)
	}
	encoding, err = encodeToolUnitManifest(unit)
	if err != nil || len(encoding) != launcherLimit {
		t.Fatalf("exactly %d bytes must be accepted, got %d bytes: %v", launcherLimit, len(encoding), err)
	}
	unit.Exports.Environment["LAST_SETTING"] += "x"
	if err := unit.Exports.Validate(unit.Root()); err != nil {
		t.Fatal(err)
	}
	encoding, err = encodeToolUnitManifest(unit)
	var failure *ClassifiedError
	if len(encoding) != 0 || !errors.As(err, &failure) || failure.Class != FailureConfiguration || failure.Code != "unit_manifest_too_large" {
		t.Fatalf("oversized manifest must fail terminally before publication, got %d bytes: %v", len(encoding), err)
	}
}

func TestToolUnitInstallStreamsBeforeReadingTheInstaller(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const installerSize = 136_506_048
	marker := filepath.Join(t.TempDir(), "header-received")
	source := &streamedInstaller{ctx: ctx, marker: marker, remaining: installerSize}
	builder := BuildxBuilder{DockerBinary: "/bin/sh"}
	output, err := builder.installToolUnitArchive(ctx, map[string]probeArchiveFile{
		"mise":      {reader: source, size: installerSize},
		"mise.toml": probeArchiveBytes([]byte("[tools]\n")),
	}, "-ceu", `head -c 1024 >/dev/null; : > "$1"; wc -c`, "install-test", marker)
	// The first two headers went to head. The count includes the padded
	// installer, the second file's header and padded content, and the footer.
	want := ((installerSize + 511) / 512 * 512) + 2048
	if err != nil || strings.TrimSpace(string(output)) != fmt.Sprint(want) || source.remaining != 0 {
		t.Fatalf("installer tar was not streamed intact: bytes=%q want=%d remaining=%d err=%v", output, want, source.remaining, err)
	}

	source = &streamedInstaller{ctx: ctx, remaining: installerSize}
	_, err = builder.installToolUnitArchive(ctx, map[string]probeArchiveFile{
		"mise": {reader: source, size: installerSize},
	}, "-c", "exit 9")
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 9 {
		t.Fatalf("early installer exit was not preserved: %v", err)
	}
}

type streamedInstaller struct {
	ctx       context.Context
	marker    string
	remaining int
}

func (s *streamedInstaller) Read(p []byte) (int, error) {
	if s.marker != "" {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			if _, err := os.Stat(s.marker); err == nil {
				s.marker = ""
				break
			} else if !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
			select {
			case <-s.ctx.Done():
				return 0, s.ctx.Err()
			case <-ticker.C:
			}
		}
	}
	if len(p) > 32<<10 {
		return 0, errors.New("installer read exceeds the streaming buffer")
	}
	if s.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), s.remaining)
	clear(p[:n])
	s.remaining -= n
	return n, nil
}

func TestOwnedCommandCancellationReapsChildAfterWrapperExits(t *testing.T) {
	directory := t.TempDir()
	heartbeat := filepath.Join(directory, "heartbeat")
	child := filepath.Join(directory, "child.sh")
	if err := os.WriteFile(child, []byte("#!/bin/sh\ntrap '' TERM\nwhile :; do date +%s%N > \"$PANDBOX_TEST_HEARTBEAT\"; sleep .01; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/bin/sh", "-c", `"$1" >/dev/null 2>&1 & wait`, "pandbox-parent", child)
	command.Env = append(os.Environ(), "PANDBOX_TEST_HEARTBEAT="+heartbeat)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runOwnedCommand(ctx, command)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(heartbeat); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("child process did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled command error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled command did not finish")
	}
	before, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	after, err := os.ReadFile(heartbeat)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("child continued producing side effects after runOwnedCommand returned")
	}
}

func TestBuildxBuilderSmokeIdentityDiffersAcrossLeaseAttempts(t *testing.T) {
	artifact := Artifact{BuildKey: strings.Repeat("b", 64), Claimant: "worker-a", Generation: 3}
	first := buildAttemptIdentity(artifact)
	artifact.Claimant, artifact.Generation = "worker-b", 4
	second := buildAttemptIdentity(artifact)
	if first == second {
		t.Fatalf("different lease attempts share identity %q", first)
	}
}

func TestArtifactCleanupDiscoversAcceptedSmokeContainer(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "docker")
	trace := filepath.Join(directory, "trace")
	containerID := strings.Repeat("a", 64)
	artifact := Artifact{BuildKey: strings.Repeat("b", 64), Claimant: "worker-a", Generation: 7}
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$PANDBOX_TEST_TRACE"
case "$1 $2" in
  "ps -aq") printf '%s\n' "$PANDBOX_TEST_CONTAINER" ;;
  "container inspect") printf '{"io.pandbox.tool-smoke":"true","io.pandbox.tool-owner":"installation","io.pandbox.tool-build-key":"%s","io.pandbox.tool-attempt":"%s","io.pandbox.tool-claimant":"worker-a","io.pandbox.tool-generation":"7"}\n' "$PANDBOX_TEST_BUILD_KEY" "$PANDBOX_TEST_ATTEMPT" ;;
esac
`
	if err := os.WriteFile(binary, []byte(localDockerFixtureScript(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANDBOX_TEST_TRACE", trace)
	t.Setenv("PANDBOX_TEST_CONTAINER", containerID)
	t.Setenv("PANDBOX_TEST_BUILD_KEY", artifact.BuildKey)
	t.Setenv("PANDBOX_TEST_ATTEMPT", buildAttemptIdentity(artifact))
	artifact.Status = ArtifactFailed
	if err := (BuildxBuilder{DockerBinary: binary, OwnerScope: "installation"}).CleanupArtifactResources(t.Context(), artifact); err != nil {
		t.Fatal(err)
	}
	commands, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(commands), "rm -f "+containerID) {
		t.Fatalf("accepted smoke container was not recovered by exact ID:\n%s", commands)
	}
}

func TestArtifactCleanupRecoversPreviousWorkerSmokeContainer(t *testing.T) {
	directory := t.TempDir()
	binary := filepath.Join(directory, "docker")
	trace := filepath.Join(directory, "trace")
	containerID := strings.Repeat("c", 64)
	current := Artifact{BuildKey: strings.Repeat("d", 64), Claimant: "worker-b", Generation: 2}
	previous := current
	previous.Claimant, previous.Generation = "worker-a", 1
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$PANDBOX_TEST_TRACE"
case "$1 $2" in
  "ps -aq") printf '%s\n' "$PANDBOX_TEST_CONTAINER" ;;
  "container inspect") printf '{"io.pandbox.tool-smoke":"true","io.pandbox.tool-owner":"installation","io.pandbox.tool-build-key":"%s","io.pandbox.tool-attempt":"%s","io.pandbox.tool-claimant":"worker-a","io.pandbox.tool-generation":"1"}\n' "$PANDBOX_TEST_BUILD_KEY" "$PANDBOX_TEST_ATTEMPT" ;;
esac
`
	if err := os.WriteFile(binary, []byte(localDockerFixtureScript(script)), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PANDBOX_TEST_TRACE", trace)
	t.Setenv("PANDBOX_TEST_CONTAINER", containerID)
	t.Setenv("PANDBOX_TEST_BUILD_KEY", current.BuildKey)
	t.Setenv("PANDBOX_TEST_ATTEMPT", buildAttemptIdentity(previous))
	current.Status = ArtifactFailed
	if err := (BuildxBuilder{DockerBinary: binary, OwnerScope: "installation"}).CleanupArtifactResources(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	commands, err := os.ReadFile(trace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(commands), "rm -f "+containerID) {
		t.Fatalf("replacement worker did not reap the previous verified attempt:\n%s", commands)
	}
}

func TestFailureDetailsAreBoundedAndRedacted(t *testing.T) {
	if got := sanitizeFailureDetails("request failed authorization: bearer-secret"); got != "details redacted" {
		t.Fatalf("secret details=%q", got)
	}
	if got := sanitizeFailureDetails(strings.Repeat("x", 5000)); len(got) != 4096 {
		t.Fatalf("bounded details length=%d", len(got))
	}
}

func TestClassifiedFailurePreservesProcessExitCode(t *testing.T) {
	command := exec.Command("sh", "-c", "exit 23")
	err := command.Run()
	failure := classifyFailure(&ClassifiedError{
		Class: FailureBuild, Code: "buildx_failed", Stage: "build", Message: "tool build failed", Err: err,
	}, "build", Artifact{})
	if failure.ExitCode == nil || *failure.ExitCode != 23 {
		t.Fatalf("exit code = %v, want 23", failure.ExitCode)
	}
}

func TestBuildxDependencyFailureClassification(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   bool
	}{
		{name: "registry refused connection", output: "failed to push: dial tcp 192.0.2.1:5443: connect: connection refused", want: true},
		{name: "registry temporary status", output: "unexpected status from POST request: 503 Service Unavailable", want: true},
		{name: "source DNS failure", output: "failed to resolve source metadata: lookup registry.example: no such host", want: true},
		{name: "deterministic checksum failure", output: "sha256sum: WARNING: 1 computed checksum did NOT match", want: false},
		{name: "recipe syntax failure", output: "Dockerfile parse error on line 12: unknown instruction", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := buildxDependencyFailure([]byte(test.output)); got != test.want {
				t.Fatalf("buildxDependencyFailure() = %t, want %t", got, test.want)
			}
		})
	}
}

type workerRepositoryStub struct{}

func (workerRepositoryStub) PublishCoreMetadata(context.Context, string, []Release) error {
	return nil
}
func (workerRepositoryStub) ClaimArtifact(context.Context, string, time.Duration) (Artifact, bool, error) {
	return Artifact{}, false, nil
}
func (workerRepositoryStub) AdvanceArtifact(context.Context, string, string, int64, string, string) (bool, error) {
	return true, nil
}
func (workerRepositoryStub) CompleteArtifact(context.Context, string, string, int64, string, string) (bool, error) {
	return true, nil
}
func (workerRepositoryStub) FailArtifact(context.Context, string, string, int64, string) (bool, error) {
	return true, nil
}
func (workerRepositoryStub) EnsureArtifact(context.Context, Artifact, int) (Artifact, bool, error) {
	return Artifact{}, false, nil
}

type providerStub struct{}

func (providerStub) Tool() string                                        { return "codex" }
func (providerStub) Discover(context.Context) ([]Release, string, error) { return nil, "", nil }

type builderStub struct{}

func (builderStub) Build(context.Context, Artifact) (string, string, error) { return "", "", nil }

type cleanupRepository struct {
	workerRepositoryStub
	artifact       Artifact
	completed      bool
	deferred       bool
	deferredDelay  time.Duration
	deferredReason string
	blocked        int
}

func (r *cleanupRepository) DeferArtifactCleanup(_ context.Context, key string, generation, attempts int64, delay time.Duration, failure string) (bool, error) {
	if key != r.artifact.BuildKey || generation != r.artifact.Generation || attempts != r.artifact.CleanupAttempts || r.completed {
		return false, nil
	}
	r.deferred = true
	r.deferredDelay = delay
	r.deferredReason = failure
	r.artifact.CleanupAttempts++
	return true, nil
}

func (r *cleanupRepository) BlockArtifactCleanup(_ context.Context, observed Artifact, failure string) (bool, error) {
	if observed.BuildKey != r.artifact.BuildKey || observed.Generation != r.artifact.Generation || observed.CleanupAttempts != r.artifact.CleanupAttempts || !r.artifact.CleanupPending {
		return false, nil
	}
	r.blocked++
	r.artifact.CleanupPending, r.artifact.CleanupBlocked, r.artifact.CleanupFailure = false, true, failure
	r.artifact.CleanupAttempts++
	return true, nil
}

func (r *cleanupRepository) ArtifactCleanupCandidate(context.Context) (Artifact, bool, error) {
	return r.artifact, !r.completed && r.artifact.CleanupPending, nil
}

func (r *cleanupRepository) CompleteArtifactCleanup(_ context.Context, key string, generation int64) (bool, error) {
	if key != r.artifact.BuildKey || generation != r.artifact.Generation || r.artifact.Status != ArtifactFailed {
		return false, nil
	}
	r.completed = true
	r.artifact.CleanupPending = false
	return true, nil
}

type cleanupBuilder struct {
	failures int
	calls    int
}

func (b *cleanupBuilder) Build(context.Context, Artifact) (string, string, error) {
	return "", "", errors.New("build must not run while cleanup is pending")
}

func (b *cleanupBuilder) CleanupArtifactResources(context.Context, Artifact) error {
	b.calls++
	if b.failures > 0 {
		b.failures--
		return errors.New("docker unavailable")
	}
	return nil
}

type fixedMiseInput struct{}

func (fixedMiseInput) Registry(context.Context) ([]MiseRegistryEntry, error) { return nil, nil }
func (fixedMiseInput) Versions(context.Context, MiseRegistryEntry) (MiseVersionSnapshot, error) {
	return MiseVersionSnapshot{}, nil
}
func (fixedMiseInput) FreezeInput(context.Context, []environment.Tool, string) (MiseFrozenInput, error) {
	return MiseFrozenInput{Config: []byte("[tools]\n"), Lock: []byte("lock")}, nil
}
