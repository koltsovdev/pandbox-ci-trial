package tools

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"
)

// InstallerCommand is the replaceable process boundary. All arguments are
// structured; profile values never enter a shell command.
type InstallerCommand interface {
	Run(context.Context, []string) ([]byte, error)
}

type MiseAdapter struct {
	Command InstallerCommand
}

type MiseRegistryEntry struct {
	ID          string   `bson:"id" json:"short"`
	Backends    []string `bson:"backends" json:"backends"`
	Bins        []string `bson:"bins" json:"bins"`
	Description string   `bson:"description" json:"description"`
	Aliases     []string `bson:"aliases,omitempty" json:"aliases,omitempty"`
	Backend     string   `bson:"backend" json:"backend"`
	Unavailable string   `bson:"unavailable,omitempty" json:"unavailable_reason,omitempty"`
}

type MiseRegistryState struct {
	ID        string              `bson:"_id" json:"-"`
	Entries   []MiseRegistryEntry `bson:"entries" json:"entries"`
	Revision  int64               `bson:"revision" json:"revision"`
	CheckedAt time.Time           `bson:"checked_at" json:"checked_at"`
}

const MiseRegistryID = "mise-registry"

type MiseVersion struct {
	Version string `json:"version"`
}

type MiseVersionSnapshot struct {
	Latest   string
	Versions []MiseVersion
}

var miseCatalogID = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]{0,127}$`)

type miseStageRunner interface {
	RunMise(context.Context, string, string, []string) ([]byte, error)
}

func (m MiseAdapter) Registry(ctx context.Context) ([]MiseRegistryEntry, error) {
	if m.Command == nil {
		return nil, &MiseCommandError{Stage: "registry", Kind: miseFailureLaunch, Dependency: "mise", Err: errors.New("mise command is not configured")}
	}
	output, err := m.run(ctx, "registry", "", []string{"registry", "--json"})
	if err != nil {
		return nil, err
	}
	var entries []MiseRegistryEntry
	if err := json.Unmarshal(output, &entries); err != nil {
		return nil, invalidMiseResponse("registry", "", err)
	}
	foundClaude := false
	for i := range entries {
		if entries[i].ID == "claude" {
			entries[i].Backends = []string{"npm:@anthropic-ai/claude-code"}
			entries[i].Bins = []string{"claude"}
			foundClaude = true
		}
	}
	if !foundClaude {
		entries = append(entries, MiseRegistryEntry{ID: "claude", Backends: []string{"npm:@anthropic-ai/claude-code"}, Bins: []string{"claude"}})
	}
	for index := range entries {
		entry := &entries[index]
		if !miseCatalogID.MatchString(entry.ID) {
			return nil, invalidMiseResponse("registry", "", errors.New("registry identity is invalid"))
		}
		entry.Backend, entry.Unavailable = preferredMiseBackend(entry.ID, entry.Backends)
		if entry.Bins == nil {
			entry.Bins = []string{}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, nil
}

// mise hides releases younger than its minimum_release_age (24 h) from both
// ls-remote and latest. Claude Code lists every release, so the owner can pick
// a young release as an exact version; its Latest stays gated because the
// latest call keeps the default. Every other backend stays gated: the first
// stable releases of the Codex and glab lists are prebuilt automatically.
const claudeCodeBackend = "npm:@anthropic-ai/claude-code"

func miseListArgs(backend string) []string {
	args := []string{"ls-remote", "--json", "--no-versions-host"}
	if backend == claudeCodeBackend {
		args = append(args, "--minimum-release-age", "0s")
	}
	return append(args, backend)
}

func (m MiseAdapter) run(ctx context.Context, stage, backend string, args []string) ([]byte, error) {
	if runner, ok := m.Command.(miseStageRunner); ok {
		return runner.RunMise(ctx, stage, backend, args)
	}
	return m.Command.Run(ctx, args)
}

func preferredMiseBackend(id string, backends []string) (backend, reason string) {
	// Codex is published on npm. Its Aqua source needs unauthenticated GitHub
	// release discovery, which can exhaust the shared public API quota during a
	// clean installation. The npm backend uses the package registry and freezes
	// its transitive lock inputs into the workspace build.
	if id == "claude" {
		return "npm:@anthropic-ai/claude-code", ""
	}
	if id == "codex" {
		for _, candidate := range backends {
			if candidate == "npm:@openai/codex" {
				return candidate, ""
			}
		}
	}
	for _, prefix := range []string{"core:", "aqua:", "gitlab:", "github:"} {
		for _, candidate := range backends {
			if strings.HasPrefix(candidate, prefix) {
				return candidate, ""
			}
		}
	}
	return "", "backend_not_supported_on_this_platform"
}

// Versions never decides Latest by sorting strings. The explicit backend is
// passed to mise's own stable-release resolver and is retained for retries.
func (m MiseAdapter) Versions(ctx context.Context, entry MiseRegistryEntry) (MiseVersionSnapshot, error) {
	if m.Command == nil || entry.Backend == "" || !strings.Contains(entry.Backend, ":") {
		return MiseVersionSnapshot{}, &MiseCommandError{Stage: "registry", Backend: entry.Backend, Kind: miseFailureLaunch, Dependency: "mise backend configuration", Err: errors.New("explicit backend is not configured")}
	}
	output, err := m.run(ctx, "versions", entry.Backend, miseListArgs(entry.Backend))
	if err != nil {
		return MiseVersionSnapshot{}, err
	}
	var versions []MiseVersion
	if err := json.Unmarshal(output, &versions); err != nil {
		return MiseVersionSnapshot{}, invalidMiseResponse("versions", entry.Backend, discoveryError("mise.ls-remote.decode", "invalid_json", err, false))
	}
	latestOutput, err := m.run(ctx, "latest", entry.Backend, []string{"latest", entry.Backend})
	if err != nil {
		return MiseVersionSnapshot{}, err
	}
	latest := strings.TrimSpace(string(latestOutput))
	if latest == "" || strings.ContainsAny(latest, "\r\n\x00") {
		return MiseVersionSnapshot{}, invalidMiseResponse("latest", entry.Backend, discoveryError("mise.latest.decode", "invalid_latest", errors.New("latest is empty or malformed"), false))
	}
	for _, version := range versions {
		if version.Version == latest {
			return MiseVersionSnapshot{Latest: latest, Versions: versions}, nil
		}
	}
	return MiseVersionSnapshot{}, invalidMiseResponse("latest", entry.Backend, discoveryError("mise.latest.validate", "latest_mismatch", errors.New("latest is absent from listed versions"), false))
}
