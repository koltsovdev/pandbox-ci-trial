package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/koltsovdev/pandbox/internal/environment"
)

// DefaultPinSources are the live boundaries a release's pins are generated
// through: the Worker's own mise and, per platform, the release providers
// that override mise's records for Codex and GitLab CLI.
type DefaultPinSources struct {
	Mise      MiseAdapter
	Providers func(platform string) []ReleaseProvider
	// Versions selects an exact listed version for a tool, as an owner's
	// exact selection would; other tools take mise's Latest.
	Versions map[string]string
}

// defaultPinCodexSource is the public Codex catalog a Worker uses.
const defaultPinCodexSource = "https://registry.npmjs.org/@openai%2Fcodex"

// PublicDefaultPinProviders are the providers a Worker on public sources uses.
func PublicDefaultPinProviders(platform string) []ReleaseProvider {
	return []ReleaseProvider{NewCodexProvider(defaultPinCodexSource), NewGitLabCLIProviderForPlatform(defaultPinGitLabSource, platform)}
}

// ResolveDefaultPins picks every Default tool's release as catalog discovery
// does and freezes it as a unit job does, on every supported platform. Each
// selection passes ValidateShippedToolInput before it is returned.
func ResolveDefaultPins(ctx context.Context, sources DefaultPinSources) ([]PinnedSelection, error) {
	registry, err := sources.Mise.Registry(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the mise registry: %w", err)
	}
	latest := map[string]ComponentRelease{}
	for _, tool := range defaultPinTools() {
		id := tool
		if id == "gitlab-cli" {
			id = "glab"
		}
		index := slices.IndexFunc(registry, func(entry MiseRegistryEntry) bool { return entry.ID == id })
		if index < 0 || registry[index].Unavailable != "" || registry[index].Backend != defaultPinBackends[tool] {
			return nil, fmt.Errorf("%s: the mise registry no longer resolves it to %s", tool, defaultPinBackends[tool])
		}
		entry := registry[index]
		snapshot, err := sources.Mise.Versions(ctx, entry)
		if err != nil {
			return nil, fmt.Errorf("%s: look up versions: %w", tool, err)
		}
		version := snapshot.Latest
		if exact, ok := sources.Versions[tool]; ok {
			if !slices.Contains(snapshot.Versions, MiseVersion{Version: exact}) {
				return nil, fmt.Errorf("%s: mise does not list version %s", tool, exact)
			}
			version = exact
		}
		latest[tool] = ComponentRelease{Version: version, Backend: entry.Backend, SourceIdentity: entry.Backend + "@" + version}
	}
	for tool := range sources.Versions {
		if _, ok := latest[tool]; !ok {
			return nil, fmt.Errorf("%s is not a Default tool", tool)
		}
	}
	var selections []PinnedSelection
	for _, platform := range slices.Sorted(maps.Keys(defaultPinPlatforms)) {
		providers := sources.Providers(platform)
		for _, tool := range defaultPinTools() {
			release := latest[tool]
			for _, provider := range providers {
				if provider.Tool() != tool {
					continue
				}
				core, _, err := provider.Discover(ctx)
				if err != nil {
					return nil, fmt.Errorf("%s on %s: discover releases: %w", tool, platform, err)
				}
				index := slices.IndexFunc(core, func(record Release) bool { return record.Version == release.Version && record.Unavailable == "" })
				if index < 0 {
					return nil, fmt.Errorf("%s on %s: the provider has no usable release %s", tool, platform, release.Version)
				}
				release.SourceIdentity, release.SourceURL, release.Integrity = core[index].SourceIdentity, core[index].SourceURL, core[index].Integrity
			}
			installer, err := WorkspaceInstallerIdentity(platform)
			if err != nil {
				return nil, err
			}
			selection := PinnedSelection{Tool: tool, Platform: platform, Backend: release.Backend, Version: release.Version,
				SourceIdentity: release.SourceIdentity, Integrity: release.Integrity, SourceURL: release.SourceURL, InstallerIdentity: installer}
			if err := selection.validateFields(); err != nil {
				return nil, err
			}
			selection.Frozen, err = sources.Mise.FreezeInput(ctx, []environment.Tool{{ID: tool, Version: release.Version, Backend: release.Backend,
				SourceIdentity: release.SourceIdentity, SourceDigest: release.Integrity}}, platform)
			if err != nil {
				return nil, fmt.Errorf("%s %s on %s: freeze: %w", tool, release.Version, platform, err)
			}
			if err := ValidateShippedToolInput(selection); err != nil {
				return nil, err
			}
			selections = append(selections, selection)
		}
	}
	return selections, nil
}

// FrozenDigest is the digest a Worker stores for this frozen input
// (tool_units.frozen_digest), so a proof can compare an installation with
// the bundle without reimplementing it.
func (s PinnedSelection) FrozenDigest() string {
	encoded, _ := json.Marshal(s.Frozen)
	return sha256Hex(encoded)
}

// DefaultPinsOutputReady accepts only a new or empty directory, so a
// generation never touches the shipped bundle.
func DefaultPinsOutputReady(directory string) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%s is not empty: write the bundle into a new or empty directory, then replace the shipped one with it", directory)
	}
	return nil
}

// WriteDefaultPins writes a complete bundle into a new or empty directory and
// reads it back through the loader: what is written is what ships. The
// maintainer replaces the shipped bundle with it only after this succeeds,
// so a failed or partial write never touches the shipped files.
func WriteDefaultPins(directory string, tools []string, selections []PinnedSelection) error {
	if err := DefaultPinsOutputReady(directory); err != nil {
		return err
	}
	index := defaultPinsIndex{Schema: DefaultPinsSchema, Selections: selections}
	encoded, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return err
	}
	files := map[string][]byte{"pins.json": append(encoded, '\n')}
	for _, selection := range selections {
		base := filepath.Join(defaultPinPlatforms[selection.Platform], selection.Tool)
		files[filepath.Join(base, "mise.lock")] = selection.Frozen.Lock
		for key, contents := range selection.Frozen.DependencyLocks {
			rest, ok := strings.CutPrefix(key, ".mise/locks/")
			if !ok || !validMiseDependencyPath(key) {
				return fmt.Errorf("%s on %s: dependency lock path %q is invalid", selection.Tool, selection.Platform, key)
			}
			files[filepath.Join(base, "dependency-locks", filepath.FromSlash(rest))] = contents
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		target := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, files[name], 0o644); err != nil {
			return err
		}
	}
	written, err := loadDefaultPins(os.DirFS(directory), tools)
	if err != nil {
		return fmt.Errorf("the written bundle does not load: %w", err)
	}
	for _, selection := range selections {
		loaded, ok := written.selections[defaultPinKey(selection.Platform, selection.Tool)]
		if !ok || loaded.FrozenDigest() != selection.FrozenDigest() || !bytes.Equal(loaded.Frozen.Config, selection.Frozen.Config) {
			return fmt.Errorf("%s on %s: the written bundle does not read back as generated", selection.Tool, selection.Platform)
		}
	}
	return nil
}
