package publicrelease

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltsovdev/pandbox/internal/installation"
)

var fixtureIdentity = installedIdentity{
	Schema: 1, InstallationID: "local-installation", Kind: "public", Version: "v1.9.0",
	ManifestSHA256: strings.Repeat("a", 64), Platform: "linux/amd64", StateDir: "/srv/pandbox-v1",
}

func publishIdentity(t *testing.T, filename string, identity installedIdentity) {
	t.Helper()
	body, err := json.Marshal(identity)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename+".new", body, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filename+".new", filename); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledIdentityValidation(t *testing.T) {
	cases := map[string]func(*installedIdentity){
		"supported":      func(*installedIdentity) {},
		"schema":         func(i *installedIdentity) { i.Schema = 2 },
		"private":        func(i *installedIdentity) { i.Kind = "private" },
		"foreign":        func(i *installedIdentity) { i.InstallationID = "another" },
		"platform":       func(i *installedIdentity) { i.Platform = "linux/arm64" },
		"manifest":       func(i *installedIdentity) { i.ManifestSHA256 = strings.Repeat("A", 64) },
		"relative":       func(i *installedIdentity) { i.StateDir = "srv/pandbox" },
		"traversal":      func(i *installedIdentity) { i.StateDir = "/srv/../pandbox" },
		"dot":            func(i *installedIdentity) { i.StateDir = "/srv/./pandbox" },
		"trailing slash": func(i *installedIdentity) { i.StateDir = "/srv/pandbox/" },
		"quote":          func(i *installedIdentity) { i.StateDir = "/srv/pand'box" },
		"shell":          func(i *installedIdentity) { i.StateDir = "/srv/$(echo bad)" },
		"prerelease":     func(i *installedIdentity) { i.Version = "v1.9.0-rc.1" },
		"build":          func(i *installedIdentity) { i.Version = "v1.9.0+build" },
		"incomplete":     func(i *installedIdentity) { i.Version = "v1.9" },
		"leading zero":   func(i *installedIdentity) { i.Version = "v01.9.0" },
		"dev":            func(i *installedIdentity) { i.Version = "dev" },
		"unknown":        func(i *installedIdentity) { i.Version = "unknown" },
	}
	filename := filepath.Join(t.TempDir(), "identity.json")
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := fixtureIdentity
			change(&fixture)
			publishIdentity(t, filename, fixture)
			got, ok := readInstalledIdentity(filename, fixtureIdentity.InstallationID, fixtureIdentity.Platform)
			if ok != (name == "supported") || (ok && got != fixture) || (!ok && got != (installedIdentity{})) {
				t.Fatalf("identity = %+v, %t", got, ok)
			}
		})
	}
	for _, invalid := range []string{"{", `{} {}`, strings.Repeat(" ", identityLimit+1)} {
		if err := os.WriteFile(filename, []byte(invalid), 0644); err != nil {
			t.Fatal(err)
		}
		if got, ok := readInstalledIdentity(filename, fixtureIdentity.InstallationID, fixtureIdentity.Platform); ok || got != (installedIdentity{}) {
			t.Fatalf("invalid file returned identity = %+v, %t", got, ok)
		}
	}
}

type memoryPreference struct {
	value installation.ReleaseUpdatePreference
}

func (s *memoryPreference) LoadReleaseUpdatePreference(context.Context, string) (installation.ReleaseUpdatePreference, error) {
	return s.value, nil
}

func (s *memoryPreference) SaveReleaseUpdatePreference(_ context.Context, _ string, revision int64, enabled bool) (installation.ReleaseUpdatePreference, error) {
	if revision != s.value.Revision {
		return installation.ReleaseUpdatePreference{}, installation.ErrReleaseUpdatePreferenceConflict
	}
	s.value = installation.ReleaseUpdatePreference{Enabled: enabled, Revision: revision + 1}
	return s.value, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOwnerSettingsReadCurrentIdentityWithoutFetching(t *testing.T) {
	store := &memoryPreference{value: installation.ReleaseUpdatePreference{Enabled: true}}
	filename := filepath.Join(t.TempDir(), "identity.json")
	checker := NewChecker("owner", store, fixtureIdentity.InstallationID, fixtureIdentity.Platform)
	reads := 0
	checker.identity = func() (installedIdentity, bool) {
		reads++
		return readInstalledIdentity(filename, fixtureIdentity.InstallationID, fixtureIdentity.Platform)
	}
	checker.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("owner request contacted GitHub")
		return nil, nil
	})
	checker.cached = cachedRelease{tag: "v1.10.0", expires: time.Now().Add(time.Hour)}
	read := func() Settings {
		t.Helper()
		before := reads
		result, err := checker.Settings(t.Context(), "owner")
		if err != nil || reads != before+1 {
			t.Fatalf("settings = %+v, reads = %d, error = %v", result, reads-before, err)
		}
		return result
	}
	if got := read(); got != (Settings{}) {
		t.Fatalf("missing identity = %+v", got)
	}
	publishIdentity(t, filename, fixtureIdentity)
	got := read()
	want := Release{
		Version: "v1.10.0", NotesURL: "https://github.com/koltsovdev/pandbox/releases/tag/v1.10.0",
		Command: "sudo --preserve-env=DOCKER_CONTEXT python3 -I '/srv/pandbox-v1/public/install.py' update --version 'v1.10.0' --state-dir '/srv/pandbox-v1'",
	}
	if !got.Supported || !got.Enabled || got.Revision != 0 || got.InstalledVersion != "v1.9.0" || got.Available == nil || *got.Available != want {
		t.Fatalf("published identity = %+v, available = %+v", got, got.Available)
	}
	if err := os.Remove(filename); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != (Settings{}) {
		t.Fatalf("withdrawn identity = %+v", got)
	}
	updated := fixtureIdentity
	updated.Version = "v1.10.0"
	publishIdentity(t, filename, updated)
	if got := read(); !got.Supported || got.InstalledVersion != "v1.10.0" || got.Available != nil {
		t.Fatalf("updated identity = %+v", got)
	}
	updated.InstallationID = "foreign"
	publishIdentity(t, filename, updated)
	if got := read(); got != (Settings{}) {
		t.Fatalf("foreign identity = %+v", got)
	}
	updated.InstallationID = fixtureIdentity.InstallationID
	updated.StateDir = "/srv/pandbox bad"
	publishIdentity(t, filename, updated)
	if got := read(); got != (Settings{}) {
		t.Fatalf("unsafe identity = %+v", got)
	}
}

func TestGitHubFailureClearsResultAndRateLimitDelaysNextCheck(t *testing.T) {
	store := &memoryPreference{value: installation.ReleaseUpdatePreference{Enabled: true}}
	checker := NewChecker("owner", store, fixtureIdentity.InstallationID, fixtureIdentity.Platform)
	supported := true
	checker.identity = func() (installedIdentity, bool) { return fixtureIdentity, supported }
	status := http.StatusOK
	header := make(http.Header)
	const release = `{"tag_name":"v1.10.0","html_url":"https://foreign.example/path","draft":false,"prerelease":false}`
	calls := 0
	checker.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.String() != latestReleaseURL || r.Body != nil || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Fatalf("unexpected outbound request: %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(release))}, nil
	})
	show := func() bool {
		t.Helper()
		got, err := checker.Settings(t.Context(), "owner")
		if err != nil {
			t.Fatal(err)
		}
		return got.Available != nil
	}
	for _, failure := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusFound} {
		status = http.StatusOK
		if got := checker.refresh(t.Context()); got < checkInterval-intervalJitter || got > checkInterval+intervalJitter || !show() {
			t.Fatalf("successful lookup returned interval %v or failed to cache release", got)
		}
		status = failure
		header.Set("Retry-After", "28800")
		header.Set("Location", "https://foreign.example/path")
		before := calls
		got := checker.refresh(t.Context())
		if got < checkInterval-intervalJitter || calls != before+1 || show() {
			t.Fatalf("status %d returned interval %v, %d calls, or a stale release", failure, got, calls-before)
		}
		if (failure == http.StatusForbidden || failure == http.StatusTooManyRequests) && got != 8*time.Hour {
			t.Fatalf("rate limited interval = %v", got)
		}
	}
	before := calls
	supported = false
	if delay := checker.refresh(t.Context()); delay != identityRetry || calls != before {
		t.Fatalf("unsupported check made %d calls and returned delay %v", calls-before, delay)
	}
	supported = true
	if got, err := checker.SetEnabled(t.Context(), "owner", 0, false); err != nil || got.Enabled || got.Available != nil {
		t.Fatalf("disable = %+v, %v", got, err)
	}
	checker.refresh(t.Context())
	if calls != before || show() {
		t.Fatal("disabled check contacted GitHub or showed a banner")
	}
}

func TestDisableCancelsInFlightCheck(t *testing.T) {
	store := &memoryPreference{value: installation.ReleaseUpdatePreference{Enabled: true}}
	checker := NewChecker("owner", store, fixtureIdentity.InstallationID, fixtureIdentity.Platform)
	checker.identity = func() (installedIdentity, bool) { return fixtureIdentity, true }
	started := make(chan struct{})
	checker.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	done := make(chan struct{})
	go func() { defer close(done); checker.refresh(t.Context()) }()
	<-started
	if _, err := checker.SetEnabled(t.Context(), "owner", 0, false); err != nil {
		t.Fatal(err)
	}
	<-done
	if checker.cached != (cachedRelease{}) {
		t.Fatal("cancelled check populated the release cache")
	}
}

func TestLatestTagValidationAndRateLimitHeaders(t *testing.T) {
	for _, invalid := range []string{
		`{"tag_name":"dev"}`, `{"tag_name":"v1.2.3-rc.1"}`, `{"tag_name":"v1.2.3+build"}`,
		`{"tag_name":"v1.2.3","draft":true}`, `{"tag_name":"v1.2.3","prerelease":true}`,
		`{"tag_name":"v1.2.3/a"}`, `{"tag_name":"v1.2.3"} false`, strings.Repeat(" ", responseLimit+1),
	} {
		if got := decodeLatest(strings.NewReader(invalid)); got != "" {
			t.Fatalf("invalid response yielded %q", got)
		}
	}
	now := time.Unix(1770000000, 0)
	headers := make(http.Header)
	headers.Set("Retry-After", now.Add(2*time.Hour).UTC().Format(http.TimeFormat))
	headers.Set("X-RateLimit-Reset", "1770010800")
	if got := rateLimitDelay(headers, now); got != 3*time.Hour {
		t.Fatalf("backoff with both headers = %v", got)
	}
	headers.Del("X-RateLimit-Reset")
	if got := rateLimitDelay(headers, now); got != 2*time.Hour {
		t.Fatalf("backoff with HTTP date = %v", got)
	}
}
