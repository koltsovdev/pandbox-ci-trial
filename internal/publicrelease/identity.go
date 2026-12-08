package publicrelease

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path"
	"regexp"
	"strings"

	"golang.org/x/mod/semver"
)

const installedIdentityPath = "/var/lib/pandbox/public-release/identity.json"
const identityLimit = 16 << 10

var (
	stableTagPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	manifestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	statePathPattern = regexp.MustCompile(`^/[A-Za-z0-9_./-]+$`)
)

// The installer publishes this projection from the verified current receipt.
// Reopen the name on each read so a rename or withdrawal takes effect.
type installedIdentity struct {
	Schema         int    `json:"schema"`
	InstallationID string `json:"installation_id"`
	Kind           string `json:"kind"`
	Version        string `json:"version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Platform       string `json:"platform"`
	StateDir       string `json:"state_dir"`
}

func readInstalledIdentity(filename, installationID, platform string) (installedIdentity, bool) {
	info, err := os.Lstat(filename)
	if err != nil || !info.Mode().IsRegular() || info.Size() > identityLimit {
		return installedIdentity{}, false
	}
	file, err := os.Open(filename)
	if err != nil {
		return installedIdentity{}, false
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, identityLimit+1))
	if err != nil || len(body) > identityLimit {
		return installedIdentity{}, false
	}
	var identity installedIdentity
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&identity) != nil || decoder.Decode(new(any)) != io.EOF || !identity.valid(installationID, platform) {
		return installedIdentity{}, false
	}
	return identity, true
}

func (i installedIdentity) valid(installationID, platform string) bool {
	return i.Schema == 1 && i.Kind == "public" && installationID != "" && i.InstallationID == installationID &&
		(i.Platform == "linux/amd64" || i.Platform == "linux/arm64") && i.Platform == platform &&
		stableTag(i.Version) && manifestPattern.MatchString(i.ManifestSHA256) &&
		statePathPattern.MatchString(i.StateDir) && path.Clean(i.StateDir) == i.StateDir
}

func stableTag(tag string) bool {
	return len(tag) <= 64 && stableTagPattern.MatchString(tag) && semver.IsValid(tag)
}

func updateCommand(state, tag string) string {
	installer := path.Join(state, "public", "install.py")
	return "sudo --preserve-env=DOCKER_CONTEXT python3 -I " + shellArgument(installer) +
		" update --version " + shellArgument(tag) + " --state-dir " + shellArgument(state)
}

func shellArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
