// Package defaultpinstest builds a complete Default pin bundle for tests:
// every Default tool on both supported platforms, with the source fields
// live discovery records and lock files that bind to them the way the loader
// checks. The bytes are synthetic; the shipped bundle has its own offline
// test. Test binaries that run without the source tree cannot read
// testdata, so the bundle is built in memory.
package defaultpinstest

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"testing/fstest"
)

// Selection is one shipped tool version, the same on both platforms.
type Selection struct{ Tool, Backend, Version string }

// Selections are Default's tools, sorted by id.
var Selections = []Selection{
	{Tool: "claude", Backend: "npm:@anthropic-ai/claude-code", Version: "2.0.99"},
	{Tool: "codex", Backend: "npm:@openai/codex", Version: "0.174.0"},
	{Tool: "github-cli", Backend: "aqua:cli/cli", Version: "2.106.1"},
	{Tool: "gitlab-cli", Backend: "gitlab:gitlab-org/cli", Version: "1.80.0"},
	{Tool: "python", Backend: "core:python", Version: "3.15.2"},
}

// Platforms maps each supported platform to its bundle directory.
var Platforms = map[string]string{"linux/amd64": "linux-amd64", "linux/arm64": "linux-arm64"}

// Source is what live discovery records for s on platform.
func Source(s Selection, platform string) (identity, url, integrity string) {
	arch := strings.TrimPrefix(platform, "linux/")
	switch s.Tool {
	case "codex":
		url = "https://registry.npmjs.org/@openai/codex/-/codex-" + s.Version + ".tgz"
		digest := sha512.Sum512([]byte(s.Tool + s.Version))
		return url, url, "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
	case "gitlab-cli":
		digest := sha256.Sum256([]byte(platform + s.Version))
		return "https://gitlab.com/api/v4/projects/gitlab-org%2Fcli/releases?per_page=100#v" + s.Version,
			"https://gitlab.com/gitlab-org/cli/-/releases/v" + s.Version + "/downloads/glab_" + s.Version + "_linux_" + arch + ".tar.gz",
			hex.EncodeToString(digest[:])
	}
	return s.Backend + "@" + s.Version, "", ""
}

type pin struct {
	Tool              string `json:"tool"`
	Platform          string `json:"platform"`
	Backend           string `json:"backend"`
	Version           string `json:"version"`
	SourceIdentity    string `json:"source_identity"`
	Integrity         string `json:"integrity"`
	SourceURL         string `json:"source_url"`
	InstallerIdentity string `json:"installer_identity"`
}

// Files returns the bundle. installer gives a platform's installer
// identity as the build computes it.
func Files(installer func(platform string) (string, error)) (fstest.MapFS, error) {
	files := fstest.MapFS{}
	var pins []pin
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		identity, err := installer(platform)
		if err != nil {
			return nil, err
		}
		for _, s := range Selections {
			source, url, integrity := Source(s, platform)
			pins = append(pins, pin{Tool: s.Tool, Platform: platform, Backend: s.Backend, Version: s.Version,
				SourceIdentity: source, Integrity: integrity, SourceURL: url, InstallerIdentity: identity})
			for name, contents := range LockFiles(s, platform) {
				files[path.Join(Platforms[platform], s.Tool, name)] = &fstest.MapFile{Data: contents}
			}
		}
	}
	index, err := json.MarshalIndent(struct {
		Schema     string `json:"schema"`
		Selections []pin  `json:"selections"`
	}{"pandbox.default-tool-pins.v1", pins}, "", "  ")
	if err != nil {
		return nil, err
	}
	files["pins.json"] = &fstest.MapFile{Data: index}
	return files, nil
}

// LockFiles are one selection's files, relative to its tool directory:
// mise.lock, and for an npm tool its dependency locks.
func LockFiles(s Selection, platform string) map[string][]byte {
	// mise writes a core plugin's table under its short name.
	table := fmt.Sprintf("%q", s.Backend)
	if name, core := strings.CutPrefix(s.Backend, "core:"); core {
		table = name
	}
	_, url, integrity := Source(s, platform)
	lock := "lockfile_version = 3\n\n[[tools." + table + "]]\nversion = \"" + s.Version + "\"\n"
	files := map[string][]byte{}
	name, npm := strings.CutPrefix(s.Backend, "npm:")
	if npm {
		directory := "npm-" + strings.NewReplacer("@", "", "/", "-").Replace(name) + "/" + s.Version
		manifest := fmt.Sprintf("{\n  \"name\": \"mise-npm-install\",\n  \"private\": true,\n  \"dependencies\": {\n    %q: %q\n  }\n}\n", name, s.Version)
		resolved := integrity
		if resolved == "" {
			digest := sha512.Sum512([]byte(s.Tool + s.Version))
			resolved = "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
		}
		aube := "lockfileVersion: '9.0'\n\nimporters:\n\n  .:\n    dependencies:\n      '" + name + "':\n        specifier: " + s.Version +
			"\n        version: " + s.Version + "\n\npackages:\n\n  '" + name + "@" + s.Version + "':\n    resolution: {integrity: " + resolved + "}\n"
		digest := sha256.Sum256([]byte(aube))
		lock += "aube = { path = \".mise/locks/" + directory + "\", digest = \"sha256:" + hex.EncodeToString(digest[:]) + "\" }\n"
		files["dependency-locks/"+directory+"/package.json"] = []byte(manifest)
		files["dependency-locks/"+directory+"/aube-lock.yaml"] = []byte(aube)
	}
	lock += "backend = " + fmt.Sprintf("%q", s.Backend) + "\nspecifiers = [\"" + s.Version + "\"]\n"
	if !npm {
		arch := strings.TrimPrefix(platform, "linux/")
		key := map[string]string{"amd64": "linux-x64", "arm64": "linux-arm64"}[arch]
		checksum := sha256.Sum256([]byte(s.Tool + platform + s.Version))
		switch {
		case url != "":
		case s.Tool == "python":
			triple := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[arch] + "-unknown-linux-gnu"
			url = "https://github.com/astral-sh/python-build-standalone/releases/download/20261201/cpython-" + s.Version + "+20261201-" + triple + "-install_only_stripped.tar.gz"
			integrity = hex.EncodeToString(checksum[:])
		default:
			url = "https://github.com/cli/cli/releases/download/v" + s.Version + "/gh_" + s.Version + "_linux_" + arch + ".tar.gz"
			integrity = hex.EncodeToString(checksum[:])
		}
		lock += "\n[tools." + table + ".\"platforms." + key + "\"]\nchecksum = \"sha256:" + integrity + "\"\nurl = \"" + url + "\"\n"
		if s.Tool == "github-cli" || s.Tool == "python" {
			lock += "provenance = \"github-attestations\"\n"
		}
	}
	files["mise.lock"] = []byte(lock)
	return files
}
