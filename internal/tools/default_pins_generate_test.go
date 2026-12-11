package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pinSourceFake answers as mise and the providers would for the fixture's
// releases, so generation can be compared with catalog discovery and with
// the fixture bytes without the network.
type pinSourceFake struct {
	fixture DefaultPins
	locks   *int
}

func (f pinSourceFake) selection(platform, tool string) PinnedSelection {
	return f.fixture.selections[defaultPinKey(platform, tool)]
}

func (f pinSourceFake) Run(_ context.Context, args []string) ([]byte, error) {
	backend := args[len(args)-1]
	version := ""
	for _, tool := range defaultPinTools() {
		if defaultPinBackends[tool] == backend {
			version = f.selection("linux/amd64", tool).Version
		}
	}
	switch args[0] {
	case "registry":
		return []byte(`[{"short":"claude","backends":["aqua:anthropics/claude-code"]},{"short":"codex","backends":["aqua:openai/codex","npm:@openai/codex"]},
			{"short":"github-cli","backends":["aqua:cli/cli"]},{"short":"glab","backends":["gitlab:gitlab-org/cli"]},{"short":"python","backends":["core:python"]}]`), nil
	case "ls-remote":
		return json.Marshal([]MiseVersion{{Version: "0.0.1"}, {Version: version}})
	case "latest":
		return []byte(version + "\n"), nil
	}
	return nil, errors.New("unexpected mise invocation")
}

func (f pinSourceFake) Lock(_ context.Context, config []byte, platform string) (MiseLockBundle, error) {
	*f.locks++
	for _, tool := range defaultPinTools() {
		if selection := f.selection(platform, tool); bytes.Equal(selection.Frozen.Config, config) {
			return MiseLockBundle{Lock: selection.Frozen.Lock, Files: selection.Frozen.DependencyLocks}, nil
		}
	}
	return MiseLockBundle{}, errors.New("no fixture lock for this config")
}

type pinProviderFake struct {
	fake     pinSourceFake
	tool     string
	platform string
}

func (p pinProviderFake) Tool() string { return p.tool }
func (p pinProviderFake) Discover(context.Context) ([]Release, string, error) {
	selection := p.fake.selection(p.platform, p.tool)
	return []Release{
		{Tool: p.tool, Version: "0.0.1", SourceIdentity: "older", SourceURL: "https://older.invalid", Integrity: "older"},
		{Tool: p.tool, Version: selection.Version, SourceIdentity: selection.SourceIdentity, SourceURL: selection.SourceURL, Integrity: selection.Integrity},
	}, selection.Version, nil
}

func (f pinSourceFake) sources() DefaultPinSources {
	return DefaultPinSources{Mise: MiseAdapter{Command: f}, Providers: func(platform string) []ReleaseProvider {
		return []ReleaseProvider{pinProviderFake{f, "codex", platform}, pinProviderFake{f, "gitlab-cli", platform}}
	}}
}

// Fed what the fixture was generated from, the generator picks exactly the
// release catalog discovery records as Latest and freezes it into exactly
// the fixture's bytes, once per tool and platform.
func TestGeneratedPinsAreTheReleasesDiscoveryRecords(t *testing.T) {
	fake := pinSourceFake{fixture: loadPinFixture(t), locks: new(int)}
	selections, err := ResolveDefaultPins(t.Context(), fake.sources())
	if err != nil {
		t.Fatal(err)
	}
	if len(selections) != 2*len(defaultPinTools()) || *fake.locks != len(selections) {
		t.Fatalf("%d selections from %d freezes", len(selections), *fake.locks)
	}
	registry, err := fake.sources().Mise.Registry(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, selection := range selections {
		want := fake.selection(selection.Platform, selection.Tool)
		got, _ := json.Marshal(selection)
		fixture, _ := json.Marshal(want)
		if !bytes.Equal(got, fixture) || selection.FrozenDigest() != want.FrozenDigest() {
			t.Fatalf("%s on %s generated %s, the fixture holds %s", selection.Tool, selection.Platform, got, fixture)
		}
		now := time.Now().UTC()
		worker := &Worker{repository: &targetChunkRepository{demandCatalogFixture: demandCatalogFixture{registry: MiseRegistryState{Entries: registry}}},
			providers: fake.sources().Providers(selection.Platform), config: WorkerConfig{Mise: &MiseAdapter{Command: fake}}, now: func() time.Time { return now }}
		chunk, err := worker.componentChunk(t.Context(), ComponentCatalog{Key: ServiceConfig{Platform: selection.Platform}.ComponentKey("tools", selection.Tool)}, now)
		if err != nil {
			t.Fatal(err)
		}
		latest := chunk.Latest
		if chunk.Continuation.PendingCore != nil {
			latest = chunk.Continuation.PendingCore.Latest
		}
		if latest == nil || latest.Release != selection.Release() {
			t.Fatalf("%s on %s: discovery records %+v, the generator %+v", selection.Tool, selection.Platform, latest, selection.Release())
		}
	}
}

// The generator's providers and the GitLab CLI source identity it records
// are the public catalog sources: a changed default endpoint would otherwise
// make shipped selections key different units from live discovery.
func TestGeneratorUsesThePublicCatalogSources(t *testing.T) {
	if sources := CatalogSourcesForEndpoints(defaultPinCodexSource, defaultPinGitLabSource); sources != nil {
		t.Fatalf("the pin sources are not the public catalog: %v", sources)
	}
}

func TestGeneratorRefusesWhatDiscoveryWouldNotRecord(t *testing.T) {
	fake := pinSourceFake{fixture: loadPinFixture(t), locks: new(int)}
	sources := fake.sources()
	sources.Versions = map[string]string{"codex": "9.9.9"}
	if _, err := ResolveDefaultPins(t.Context(), sources); err == nil || !strings.Contains(err.Error(), "mise does not list version 9.9.9") {
		t.Fatalf("unlisted exact version: %v", err)
	}
	sources.Versions = map[string]string{"go": "1.0.0"}
	if _, err := ResolveDefaultPins(t.Context(), sources); err == nil || !strings.Contains(err.Error(), "go is not a Default tool") {
		t.Fatalf("exact version of another tool: %v", err)
	}
	sources = fake.sources()
	sources.Providers = func(string) []ReleaseProvider { return nil }
	var defect *DefaultPinsError
	if _, err := ResolveDefaultPins(t.Context(), sources); !errors.As(err, &defect) || defect.Tool != "codex" || defect.Defect != DefaultPinDefectInvalid {
		t.Fatalf("Codex without its provider's integrity: %v", err)
	}
	if *fake.locks != 1 {
		t.Fatalf("%d freezes; only Claude, sorted before Codex, may freeze before the refusal", *fake.locks)
	}
}

// What is written is what ships: written from the fixture's selections into
// a new directory, the bundle is the fixture byte for byte. A directory that
// already holds anything, the shipped bundle included, is refused untouched.
func TestWrittenPinsAreTheFixture(t *testing.T) {
	pins := loadPinFixture(t)
	var selections []PinnedSelection
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		selections = append(selections, pinTools(t, pins, platform)...)
	}
	directory := filepath.Join(t.TempDir(), "defaultpins")
	if err := WriteDefaultPins(directory, defaultPinTools(), selections); err != nil {
		t.Fatal(err)
	}
	want := os.DirFS("testdata/defaultpins")
	count := 0
	err := fs.WalkDir(want, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		count++
		expected, _ := fs.ReadFile(want, name)
		written, err := os.ReadFile(filepath.Join(directory, filepath.FromSlash(name)))
		if err != nil || !bytes.Equal(written, expected) {
			t.Errorf("%s differs from the fixture: %v", name, err)
		}
		return nil
	})
	if err != nil || count == 0 {
		t.Fatalf("walk: %v (%d files)", err, count)
	}
	before, err := os.ReadFile(filepath.Join(directory, "pins.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteDefaultPins(directory, defaultPinTools(), selections[:1]); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Fatalf("existing bundle: %v", err)
	}
	if after, err := os.ReadFile(filepath.Join(directory, "pins.json")); err != nil || !bytes.Equal(after, before) {
		t.Fatal("a refused write changed the existing bundle")
	}
	empty := t.TempDir()
	if err := DefaultPinsOutputReady(empty); err != nil {
		t.Fatalf("empty directory: %v", err)
	}
}
